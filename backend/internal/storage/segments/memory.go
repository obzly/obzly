package segments

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// cgroupLimitFiles: cgroup v2, then v1. A v1 "no limit" is a huge number.
var cgroupLimitFiles = []string{"/sys/fs/cgroup/memory.max", "/sys/fs/cgroup/memory/memory.limit_in_bytes"}

// cgroupUsage is where a cgroup version keeps what a container uses, and the
// parts of it that the kernel takes back when the limit is reached.
type cgroupUsage struct {
	used, stat  string
	reclaimable []*regexp.Regexp
}

// cgroupUsageFiles: cgroup v2, then v1.
var cgroupUsageFiles = []cgroupUsage{
	{
		used: "/sys/fs/cgroup/memory.current", stat: "/sys/fs/cgroup/memory.stat",
		reclaimable: []*regexp.Regexp{
			regexp.MustCompile(`(?m)^inactive_file (\d+)$`), regexp.MustCompile(`(?m)^active_file (\d+)$`),
			regexp.MustCompile(`(?m)^slab_reclaimable (\d+)$`),
		},
	},
	{
		used: "/sys/fs/cgroup/memory/memory.usage_in_bytes", stat: "/sys/fs/cgroup/memory/memory.stat",
		reclaimable: []*regexp.Regexp{
			regexp.MustCompile(`(?m)^total_inactive_file (\d+)$`), regexp.MustCompile(`(?m)^total_active_file (\d+)$`),
		},
	},
}

// memInfoFile has the machine's memory: in a container, the node's.
var memInfoFile = "/proc/meminfo"

// processStatusFile has this process's memory, by kind.
var processStatusFile = "/proc/self/status"

// maxMachineReserve caps the quarter of a machine's memory left to the system
// and other pods when ContainerMemoryLimit falls back to it.
const maxMachineReserve = 4 << 30

// unlimitedCgroupBytes: v1 reports no limit as about 2^63.
const unlimitedCgroupBytes = 1 << 60

// HandleMemoryLimit is fraction of this container's memory limit as a DuckDB
// memory_limit ("820MB"), or "" without a limit. DuckDB defaults every handle
// to 80% of the limit and a process has several, which got a worker
// OOM-killed; a cap makes big queries spill instead.
func HandleMemoryLimit(fraction float64) string {
	limit := ContainerMemoryLimit()
	if limit <= 0 {
		return ""
	}
	return fmt.Sprintf("%dMB", int64(float64(limit)*fraction)>>20)
}

// Caps for the handles that used to run with DuckDB's default memory_limit
// (80% of the container each, while a worker holds a dozen handles).
const (
	// WriterMemoryLimit caps the one database every writer shares: a flush
	// loads one L0 batch (INGEST_L0_TARGET_BYTES, 64 MB) or one direct-write
	// buffer (128 MB) into a table and copies it to Parquet, a few signals at
	// once; past the cap the tables spill instead of failing the flush.
	WriterMemoryLimit = "384MB"
	writerThreads     = 2
	TailMergerThreads = 2
	// ShortLivedMemoryLimit: one-off reads of a single segment (reconcile's
	// row counts and stats), spilling past it.
	ShortLivedMemoryLimit = "256MB"
	shortLivedThreads     = 2
	// metadataMemoryLimit: handles that only read Parquet footers or write
	// an empty file (footer lookups, audit row counts, schema anchors).
	metadataMemoryLimit = "32MB"
	metadataThreads     = 1
	// metadataMaxSpill is far above any footer.
	metadataMaxSpill int64 = 1_000_000_000
)

// TailMergerMemoryLimit caps the tail merger, which copies a project's
// pending delta files (up to 256 MB of batches) into one file: an eighth of
// the container, 256 MB to 1 GB. A fixed 256 MB ran out of memory ~80 times
// a day on a busy Site's API pods (4 GiB), leaving the newest rows unread.
func TailMergerMemoryLimit() string {
	return ContainerShare(ContainerMemoryLimit(), 1.0/8, 256_000_000, 1_000_000_000)
}

// writerHandle is the database every Writer in the process shares.
var writerHandle = &sharedHandle{kind: "writer", limit: WriterMemoryLimit, threads: writerThreads,
	idleAfter: idleHandleClose}

// idleHandleClose: how long the writer and token filter databases stay
// open with nothing to do.
const idleHandleClose = 5 * time.Minute

// DefaultMaxSpillSize caps one handle's spill files until SetMaxSpillSize
// (QUERIER_SPILL_MAX_SIZE's default). DuckDB's own default is 90% of the
// free disk, which the segments and JetStream share.
const DefaultMaxSpillSize = "8GB"

// spillDirPrefix names a handle's own spill directory under a spill root.
const spillDirPrefix = "h-"

var (
	memTotalPattern = regexp.MustCompile(`(?m)^MemTotal:\s+(\d+) kB$`)
	rssAnonPattern  = regexp.MustCompile(`(?m)^RssAnon:\s+(\d+) kB$`)

	sizePattern = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*([A-Za-z]*)$`)
	sizeUnits   = map[string]int64{
		"": 1, "b": 1, "byte": 1, "bytes": 1,
		"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12,
		"k": 1e3, "m": 1e6, "g": 1e9, "t": 1e12,
		"kilobyte": 1e3, "megabyte": 1e6, "gigabyte": 1e9, "terabyte": 1e12,
		"kilobytes": 1e3, "megabytes": 1e6, "gigabytes": 1e9, "terabytes": 1e12,
		"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40,
	}
)

var (
	maxSpillSize atomic.Value // string; unset: DefaultMaxSpillSize
	// cleanedSpillRoots: roots this process already swept of a previous run's
	// handle directories. The lock keeps a sweep from removing a directory
	// another handle just created.
	cleanedSpillRoots   = map[string]bool{}
	cleanedSpillRootsMu sync.Mutex
)

// SetMaxSpillSize caps every query handle's spill files ("" keeps the
// default). Call it at startup, before any handle is opened.
func SetMaxSpillSize(size string) {
	if strings.TrimSpace(size) != "" {
		maxSpillSize.Store(size)
	}
}

// ConfigureMemory caps db at limit ("" leaves DuckDB's default) and its
// spill files at the max spill size, spilling to a directory of its own
// under spillRoot (NewSpillDir). It returns that directory for the caller to
// remove once db is closed. Without a limit too: DuckDB's default directory,
// .tmp in the working directory, can't be created on a read-only root.
func ConfigureMemory(db *sql.DB, limit, spillRoot string) (string, error) {
	setting := fmt.Sprintf("SET max_temp_directory_size = '%s'", strings.ReplaceAll(maxSpill(), "'", "''"))
	if _, err := db.Exec(setting); err != nil {
		return "", fmt.Errorf("failed to cap the duckdb spill size: %w", err)
	}
	spillDir, err := NewSpillDir(spillRoot)
	if err != nil {
		return "", err
	}
	settings := []string{fmt.Sprintf("SET temp_directory = '%s'", strings.ReplaceAll(spillDir, "'", "''"))}
	if limit != "" {
		settings = append(settings, fmt.Sprintf("SET memory_limit = '%s'", strings.ReplaceAll(limit, "'", "''")))
	}
	for _, setting := range settings {
		if _, err := db.Exec(setting); err != nil {
			_ = os.RemoveAll(spillDir)
			return "", fmt.Errorf("failed to configure duckdb memory (%s): %w", setting, err)
		}
	}
	return spillDir, nil
}

func maxSpill() string {
	if size, ok := maxSpillSize.Load().(string); ok {
		return size
	}
	return DefaultMaxSpillSize
}

// maxSpillBytes is the most one handle may spill (the default for a size
// only DuckDB can read).
func maxSpillBytes() int64 {
	if bytes := MemoryLimitBytes(maxSpill()); bytes > 0 {
		return bytes
	}
	return MemoryLimitBytes(DefaultMaxSpillSize)
}

// ContainerShare is fraction of containerBytes (ContainerMemoryLimit) as a
// DuckDB memory_limit, kept within floorBytes..ceilingBytes; ceilingBytes
// without a container limit.
func ContainerShare(containerBytes int64, fraction float64, floorBytes, ceilingBytes int64) string {
	share := ceilingBytes
	if containerBytes > 0 {
		share = min(max(int64(float64(containerBytes)*fraction), floorBytes), ceilingBytes)
	}
	return fmt.Sprintf("%dMB", share/1_000_000)
}

// SetHandleLimits caps db at limit ("" leaves DuckDB's default) and threads
// (0 leaves DuckDB's default: the CPU limit, or every core without one),
// without a spill directory: for handles that never hold much.
func SetHandleLimits(db *sql.DB, limit string, threads int) error {
	var settings []string
	if limit != "" {
		settings = append(settings, fmt.Sprintf("SET memory_limit = '%s'", strings.ReplaceAll(limit, "'", "''")))
	}
	if threads > 0 {
		settings = append(settings, fmt.Sprintf("SET threads = %d", threads))
	}
	for _, setting := range settings {
		if _, err := db.Exec(setting); err != nil {
			return fmt.Errorf("failed to configure duckdb (%s): %w", setting, err)
		}
	}
	return nil
}

// MemoryLimitBytes reads a DuckDB size ("1GB", "820MB", "512MiB") the way
// DuckDB does (KB/MB/GB are powers of 1000, KiB/MiB/GiB of 1024); 0 for ""
// or anything else.
func MemoryLimitBytes(limit string) int64 {
	match := sizePattern.FindStringSubmatch(strings.TrimSpace(limit))
	if match == nil {
		return 0
	}
	value, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0
	}
	unit := strings.ToLower(match[2])
	multiplier, ok := sizeUnits[unit]
	if !ok {
		return 0
	}
	return int64(value * float64(multiplier))
}

// ContainerMemoryLimit is what this container may use in bytes, 0 without a
// cgroup memory limit. A limit over the machine's memory protects nothing: the
// machine runs out first and the pod is evicted, so then it is the machine's
// memory less a reserve.
func ContainerMemoryLimit() int64 {
	limit, machine, over := LimitOverMachine()
	if !over {
		return limit
	}
	return machine - min(machine/4, maxMachineReserve)
}

// LimitOverMachine is the container's cgroup memory limit (0: none) and the
// machine's memory (0: unknown) in bytes, and whether the limit is the larger.
func LimitOverMachine() (limit, machine int64, over bool) {
	limit, machine = cgroupMemoryLimit(), machineMemory()
	return limit, machine, machine > 0 && limit > machine
}

// NativeMemory is the memory this process holds outside Go's heap, in bytes,
// 0 when unknown (not Linux). It is several hundred MB more than DuckDB counts
// for itself: Parquet buffers and pages its allocator keeps for reuse.
func NativeMemory() int64 {
	anonymous := kibibytesIn(processStatusFile, rssAnonPattern)
	if anonymous == 0 {
		return 0
	}
	held := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(held)
	return max(anonymous-int64(held[0].Value.Uint64()-held[1].Value.Uint64()), 0)
}

// machineMemory is the machine's memory in bytes, 0 when unknown (not Linux).
func machineMemory() int64 { return kibibytesIn(memInfoFile, memTotalPattern) }

// kibibytesIn is pattern's kB figure in a /proc file in bytes, 0 without one.
func kibibytesIn(file string, pattern *regexp.Regexp) int64 {
	raw, err := os.ReadFile(file)
	if err != nil {
		return 0
	}
	match := pattern.FindSubmatch(raw)
	if match == nil {
		return 0
	}
	kib, err := strconv.ParseInt(string(match[1]), 10, 64)
	if err != nil {
		return 0
	}
	return kib << 10
}

func cgroupMemoryLimit() int64 {
	for _, path := range cgroupLimitFiles {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		value := strings.TrimSpace(string(raw))
		if value == "max" {
			return 0
		}
		limit, err := strconv.ParseInt(value, 10, 64)
		if err != nil || limit <= 0 || limit >= unlimitedCgroupBytes {
			return 0
		}
		return limit
	}
	return 0
}

// NewSpillDir creates a spill directory for one DuckDB handle under root:
// handles sharing one wrote same-named spill files and crashed (SIGSEGV/SIGBUS).
// The first call per root removes a previous run's directories, since DuckDB
// deletes spill files only on a clean Close.
func NewSpillDir(root string) (string, error) {
	root = filepath.Clean(root)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", fmt.Errorf("failed to create duckdb spill directory: %w", err)
	}
	cleanedSpillRootsMu.Lock()
	defer cleanedSpillRootsMu.Unlock()
	if !cleanedSpillRoots[root] {
		cleanedSpillRoots[root] = true
		stale, _ := filepath.Glob(filepath.Join(root, spillDirPrefix+"*"))
		for _, dir := range stale {
			_ = os.RemoveAll(dir)
		}
	}
	dir, err := os.MkdirTemp(root, spillDirPrefix)
	if err != nil {
		return "", fmt.Errorf("failed to create duckdb spill directory: %w", err)
	}
	return dir, nil
}

// containerMemoryUsed is the container's memory that the kernel can't take back
// when the limit is reached: all it uses, less the page cache and the cached
// names of files (v1 doesn't list those), which grow with every file opened.
// Active pages of files too: they were 185 MB of a 1 GiB worker's memory, and
// under 13 MB were left when it needed the rest. Without cgroup files, the
// process's own memory.
func containerMemoryUsed() int64 {
	own := kibibytesIn(processStatusFile, rssAnonPattern)
	for _, files := range cgroupUsageFiles {
		raw, err := os.ReadFile(files.used)
		if err != nil {
			continue
		}
		used, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(files.stat)
		if err != nil {
			continue
		}
		for _, pattern := range files.reclaimable {
			if match := pattern.FindSubmatch(stat); match != nil {
				bytes, _ := strconv.ParseInt(string(match[1]), 10, 64)
				used -= bytes
			}
		}
		return max(used, own)
	}
	return own
}
