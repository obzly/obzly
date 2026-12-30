# Disaster recovery

Scenarios, what is lost, and what to do. Backups and the restore procedure are in
[backup-restore.md](backup-restore.md).

| Failure | Data at risk | Recovery |
| --- | --- | --- |
| An `api`, `worker` or `querier` pod | none | Kubernetes replaces it. Acknowledged ingest is in the brokers; a worker's shards move to the others when its lease expires. A batch the worker had written but not yet acknowledged is delivered again; the first merge that reads both copies keeps one row per id (`obzly_compaction_repeated_rows_total` counts the repeats), so until then (at most about 30 hours) searches can show it twice. On projects that store more than about 10 GB of a signal a day, the copies can end in two cold files and both stay until retention. |
| One broker (of 3) | none | R3 streams keep a quorum. Replace the pod; its PVC catches up. Upgrade status shows replicas behind until it does. A broker that stopped uncleanly first rebuilds each stream's index from its files, minutes for a full buffer on a slow disk; its startup probe allows `broker.startupSeconds` (30 minutes) before restarting it, which would start the rebuild over. |
| Two brokers, or the broker quorum's disks | acknowledged batches not yet written to Parquet | The one loss case: JetStream is a buffer, not a store of record, and isn't backed up. Bring brokers back with their PVCs if possible; otherwise restore them empty (delete the PVCs), and api/worker recreate the streams. The loss is bounded by the worker lag at the time (Upgrade status, ingest buffer). |
| Postgres primary | writes since the last shipped WAL (RPO < 70 s at `archive_timeout = 60s`) | Fail over to a replica (RDS Multi-AZ, CNPG), or point-in-time restore, then [the restore order](backup-restore.md#restore-order). |
| Object storage objects (deleted, corrupted) | the segments affected | Restore object versions; `reconcile` reports what's missing; the integrity audit finds silent damage within a week. |
| A whole region | everything not replicated off-region | Restore Postgres from the cross-region backup copy, point at the replicated bucket, start the release in the new region with the same config, run the restore order. RPO is the backup copy's lag; brokers start empty. |
| A control plane | Sites keep serving their own users and data | Restore its Postgres first (identity root for every Site), then start it. Sites validate assertions against its JWKS; the key comes back with the database (and its `OBZLY_MASTER_KEY`, when set). |
| Master key lost (`master_keys` / `secret_keys`, or the `OBZLY_MASTER_KEY` value) | sessions, SSO secrets, MFA seeds, channel credentials | See [key material](backup-restore.md#key-material): re-entry only. |

**Putting the brokers back to an older copy of their volumes** (a snapshot, or a copy of the PVCs). This is for a
single broker, or for two or more of three: one of three catches up from the others.

1. Stop the `api` pods, so no new data comes in. Senders that retry keep it meanwhile. If the brokers are down, go on
   with step 3.
2. Wait until the ingest buffer is empty: what is still in it is lost with the old volume. Workers hold small batches
   for up to `INGEST_L0_MAX_AGE` (10 minutes by default). Upgrade status needs the `api` pods, so ask a worker. Every
   stream must show 0, twice in a row 30 seconds apart (no output is not 0):

   ```bash
   # the worker deployment is <release>-obzly-worker, or <release>-worker if the release name contains "obzly"
   kubectl -n <namespace> port-forward deploy/<worker deployment> 9464
   # in a second terminal
   curl -sS localhost:9464/metrics | grep '^obzly_jetstream_stream_messages'
   ```

   If the worker logs "failed to sample ingest stream", the numbers are old ones: wait until that stops.
3. Stop all `worker` pods normally, so they write what they hold.
4. Stop the brokers, put the copy back, and start them.
5. Start the workers, then the `api` pods.

No worker may keep running through this. It still holds confirmations for batches the broker no longer has. The broker
gives their numbers to new batches, so an old confirmation can remove a new batch from the buffer. If that worker is
then killed before it has written the new batch, the batch is lost.

## Order for a full rebuild

1. Control plane Postgres, then the control plane.
2. Each Site: Postgres (key-material check), brokers, one worker, `reconcile`, api, queriers.
3. Verify: Upgrade status on each Site and the control plane, one SSO sign-in through the control
   plane to each Site, a search and a trace view per Site.

## Practising

Run the drill in [backup-restore.md](backup-restore.md#drill) quarterly and after any change to
backups; keep its measured RPO under 5 minutes.
