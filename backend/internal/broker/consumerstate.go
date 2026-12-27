package broker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// storeMeta is the part we read of the meta.inf nats-server keeps for each
// stream, and for each Raft group's log: a stream too, labelled with what
// the group replicates.
type storeMeta struct {
	Replicas int `json:"num_replicas"`
	Labels   struct {
		Type     string `json:"type"`
		Account  string `json:"account"`
		Stream   string `json:"stream"`
		Consumer string `json:"consumer"`
	} `json:"metadata"`
}

// clearReplicatedConsumerStates removes the state files of replicated
// consumers before a clustered broker starts, returning how many.
//
// The file is a cache: the consumer's Raft snapshot and log, replayed at every
// start, hold the same state. Loading it lost data (nats-server 2.15.3 and
// 2.15.4, a rolling broker restart): the starting broker dropped messages acked
// while it was down before its consumers had joined their Raft groups, which
// settled every entry pending in the file and moved the ack floor past them.
// The leader's snapshot then looked old and was ignored, so later deliveries
// never became pending here, and once this broker led the stream it deleted
// them as acked: batches a worker still held only in memory. With no file
// there is nothing to settle and the snapshot is accepted; at worst a batch is
// delivered again.
//
// A consumer without a Raft group on this broker keeps its file, its only
// copy: an unreplicated one, or one of a stream still growing to more
// brokers, whose settings already ask for the replicas.
func clearReplicatedConsumerStates(storeDir string) (int, error) {
	root := filepath.Join(storeDir, "jetstream")
	groups, err := filepath.Glob(filepath.Join(root, "*", "_js_", "*", "meta.inf"))
	if err != nil {
		return 0, fmt.Errorf("failed to list the broker's Raft groups: %w", err)
	}
	cleared := 0
	var failures []error
	for _, path := range groups {
		group, err := readStoreMeta(path)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if group.Labels.Type != "consumer" {
			continue
		}
		streamDir := filepath.Join(root, group.Labels.Account, "streams", group.Labels.Stream)
		stream, err := readStoreMeta(filepath.Join(streamDir, "meta.inf"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if stream.Replicas < 2 {
			continue // shrunk to one broker; the group is a leftover
		}
		err = os.Remove(filepath.Join(streamDir, "obs", group.Labels.Consumer, "o.dat"))
		if err == nil {
			cleared++
		} else if !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return cleared, errors.Join(failures...)
}

func readStoreMeta(path string) (storeMeta, error) {
	var meta storeMeta
	data, err := os.ReadFile(path) //nolint:gosec // the broker's own store
	if err != nil {
		return meta, fmt.Errorf("failed to read the broker's store: %w", err)
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return meta, fmt.Errorf("failed to read %s: %w", path, err)
	}
	return meta, nil
}
