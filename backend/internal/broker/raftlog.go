package broker

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/nats-io/nats-server/v2/server"
)

// A stream's Raft log (its group's files under $SYS/_js_) holds the batches
// committed since the group's last snapshot. A broker replays all of it on
// start, and NATS queues that whole replay in memory at once (nats-server
// v2.15.3 server/raft.go: the pause at 32 MB covers only the first pass). In
// the homelab, a 2 GB log of the logs stream crash-looped a broker with a
// 2 GiB limit: each start was OOM-killed about 80 s in, before the replay
// finished, so the log was never compacted; with 4 GiB it peaked at 3.5 GiB,
// finished, and the log shrank to 300 KB.
const (
	// raftLogWarnShare: warn when a stream's Raft log is over this share of
	// the container's memory limit.
	raftLogWarnShare = 0.35
	// metaRaftGroup is the JetStream meta layer's Raft group directory.
	metaRaftGroup = "_meta_"
)

// RaftLogSizes returns the bytes of each Raft group's log under storeDir
// (the server's StoreDir), by group directory: S-* streams, C-* consumers
// and _meta_. A store that doesn't exist yet has none.
func RaftLogSizes(storeDir string) (map[string]int64, error) {
	root := filepath.Join(storeDir, "jetstream", "$SYS", "_js_")
	groups, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]int64{}, nil
	}
	if err != nil {
		return nil, err
	}
	sizes := make(map[string]int64, len(groups))
	for _, group := range groups {
		if !group.IsDir() {
			continue
		}
		var total int64
		walkErr := filepath.WalkDir(filepath.Join(root, group.Name(), "msgs"), func(_ string, entry fs.DirEntry,
			err error,
		) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if entry.IsDir() {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			total += info.Size()
			return nil
		})
		if walkErr != nil {
			return nil, walkErr
		}
		sizes[group.Name()] = total
	}
	return sizes, nil
}

// LargestStreamRaftLog is the biggest stream Raft log among sizes (group
// and bytes; "" and 0 without any).
func LargestStreamRaftLog(sizes map[string]int64) (string, int64) {
	var group string
	var largest int64
	for name, size := range sizes {
		if strings.HasPrefix(name, "S-") && (size > largest || (size == largest && name < group)) {
			group, largest = name, size
		}
	}
	return group, largest
}

// RaftLogRisky reports whether a stream Raft log of size bytes may OOM-kill
// a broker with containerBytes of memory while it replays it on start
// (false without a container limit).
func RaftLogRisky(size, containerBytes int64) bool {
	return containerBytes > 0 && float64(size) > float64(containerBytes)*raftLogWarnShare
}

// RecommendedBrokerMemory is a memory limit that fits replaying a stream
// Raft log of size bytes: twice the log (the replay queue plus the stream's
// own caches) and 512 MiB for the server, rounded up to a whole GiB.
func RecommendedBrokerMemory(size int64) int64 {
	const gib = 1 << 30
	need := 2*size + 512<<20
	return (need + gib - 1) / gib * gib
}

// StreamRaftGroups maps the Raft group of each stream this server has to its
// stream name, so a group's log can be reported by stream.
func StreamRaftGroups(srv *server.Server) map[string]string {
	groups := map[string]string{metaRaftGroup: "jetstream-meta"}
	if srv == nil {
		return groups
	}
	info, err := srv.Jsz(&server.JSzOptions{Accounts: true, Streams: true, RaftGroups: true})
	if err != nil || info == nil {
		return groups
	}
	for _, account := range info.AccountDetails {
		if account == nil {
			continue
		}
		for _, stream := range account.Streams {
			if stream.RaftGroup != "" {
				groups[stream.RaftGroup] = stream.Name
			}
		}
	}
	return groups
}
