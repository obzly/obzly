# Broker memory: Raft logs and a broker that crash-loops on start

Each broker keeps a Raft log per stream (under `$SYS/_js_/S-*` on its volume) with the batches
committed since that stream's last snapshot. NATS trims it every couple of minutes while the broker
runs, so it normally stays at a few megabytes.

When a broker starts it replays its Raft logs, and NATS (v2.15.3) queues the whole replay in memory at
once. A log that grew large, for example after brokers restarted uncleanly while the ingest buffer
held a big backlog, can then need more memory than the broker has. The broker is OOM-killed before
the replay ends, the log is never trimmed, and every restart replays it again: the broker
crash-loops. In the homelab a 2 GB log of the logs stream did this to a broker with a 2 GiB limit;
with 4 GiB the replay peaked at 3.5 GiB, finished, and the log shrank to 300 KB.

## Signs

- A broker pod restarts again and again with `OOMKilled`, each time a minute or two after it starts.
  Its log shows the streams restored, then nothing before the kill.
- Its startup log has a warning "A stream's Raft log is large for this broker's memory", with the
  log's `size` and a `recommendedLimit`.
- `obzly_broker_raft_log_bytes{stream=...}` is a large share of `obzly_broker_memory_limit_bytes` on
  that broker. The shipped rules alert at 30% (`ObzlyBrokerRaftLogLarge`).
- With one broker down the streams keep working on the other two (R3), but a second broker restart
  would stop ingest.

## Recover a crash-looping broker

1. Raise the broker memory limit to the `recommendedLimit` from the warning, or at least twice the
   log plus 512 MiB:
   - Helm: `broker.resources.limits.memory` (4Gi by default since v1.2.6), then `helm upgrade`.
   - Raw manifests: `resources.limits.memory` of the broker StatefulSet
     (`deploy/kubernetes/eks/ha/broker.yaml`).

   Brokers restart one at a time. The node needs that much free memory for the broker.
2. Wait until all three brokers are ready and `/healthz` on each (port 8222) answers `ok`. The broker
   that was stuck finishes its replay and catches up; a broker that has to copy a whole stream from
   the others can briefly use as much memory as the replay did.
3. Check `obzly_broker_raft_log_bytes`: once the replay has finished and the next snapshot has run, the
   stream's log is back to megabytes.
4. Lower the limit again if you need the memory back. The default 4Gi leaves room for a 2 GB log.

Don't delete a broker's Raft log files or its volume to get it running: with the other brokers also
behind, that can lose batches that were acknowledged to senders.
