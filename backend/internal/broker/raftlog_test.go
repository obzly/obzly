package broker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_RaftLogSizes_StoreWithStreamConsumerAndMetaGroups_SumsEachGroupsLogBlocks(t *testing.T) {
	store := t.TempDir()
	root := filepath.Join(store, "jetstream", "$SYS", "_js_")
	writeBlock(t, filepath.Join(root, "S-R3F-logs", "msgs", "1.blk"), 3000)
	writeBlock(t, filepath.Join(root, "S-R3F-logs", "msgs", "2.blk"), 2000)
	writeBlock(t, filepath.Join(root, "S-R3F-logs", "peers.idx"), 999)
	writeBlock(t, filepath.Join(root, "C-R3F-shard1", "msgs", "1.blk"), 100)
	writeBlock(t, filepath.Join(root, metaRaftGroup, "msgs", "1.blk"), 50)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "S-R3F-empty"), 0o755))

	sizes, err := RaftLogSizes(store)

	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"S-R3F-logs": 5000, "C-R3F-shard1": 100, metaRaftGroup: 50, "S-R3F-empty": 0},
		sizes, "only the log blocks count, not the group's index files")
}

func Test_RaftLogSizes_NewStore_ReturnsNone(t *testing.T) {
	sizes, err := RaftLogSizes(t.TempDir())

	require.NoError(t, err)
	assert.Empty(t, sizes)
}

func Test_LargestStreamRaftLog_ConsumerAndMetaLogsBigger_PicksTheLargestStreamLog(t *testing.T) {
	group, size := LargestStreamRaftLog(map[string]int64{
		"S-R3F-logs": 2_000_000_000, "S-R3F-spans": 3_000_000, "C-R3F-shard1": 5_000_000_000, metaRaftGroup: 9e9,
	})

	assert.Equal(t, "S-R3F-logs", group)
	assert.Equal(t, int64(2_000_000_000), size)
}

// The homelab's crash loop: a 2 GB log of the logs stream on a 2 GiB broker.
func Test_RaftLogRisky_TwoGBLogOnATwoGiBBroker_IsRiskyAndFourGiBIsNotEnoughToSkipTheWarning(t *testing.T) {
	const gib = int64(1 << 30)
	assert.True(t, RaftLogRisky(2_000_000_000, 2*gib))
	assert.True(t, RaftLogRisky(2_000_000_000, 4*gib), "the replay peaked at 3.5 GiB: still close")
	assert.False(t, RaftLogRisky(300_000, 2*gib), "a compacted log")
	assert.False(t, RaftLogRisky(2_000_000_000, 0), "no container limit to compare with")
}

func Test_RecommendedBrokerMemory_TwoGBLog_RecommendsAWholeGiBAboveTwiceTheLog(t *testing.T) {
	assert.Equal(t, int64(5<<30), RecommendedBrokerMemory(2_000_000_000))
	assert.Equal(t, int64(1<<30), RecommendedBrokerMemory(1_000_000))
}

func Test_StreamRaftGroups_NoServer_NamesOnlyTheMetaLayer(t *testing.T) {
	assert.Equal(t, map[string]string{metaRaftGroup: "jetstream-meta"}, StreamRaftGroups(nil))
}

func writeBlock(t *testing.T, path string, size int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, make([]byte, size), 0o600))
}
