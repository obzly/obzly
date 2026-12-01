# Master key: keeping it outside the database, and rotating it

The master key encrypts the secrets Obzly stores (SSO client secrets, MFA seeds, notification
channel and SMTP credentials, synthetic destination ingest keys and check secrets, the control
plane's signing and cloud federation private keys, the shared-config key) and signs sessions, MFA
challenge tokens and SSO/OAuth sign-in states.

## Where it lives

- **By default, in the database** (`master_keys`; installs from before v1.2.5 also keep the
  original in `secret_keys`). Anyone with a copy of the database - a backup, a replica, a
  snapshot - then has the key beside everything it protects, and can sign sessions for any user.
  Startup logs "The master key is stored in the database".
- **In `OBZLY_MASTER_KEY` or `OBZLY_MASTER_KEY_FILE`** ([configuration](../configuration.md#master-key)):
  the database only holds the key's id, never the key. Keep the key in your secret manager and
  back it up **separately from the database backups**, for as long as you keep those backups:
  without it they can't be read.

Every stored value and every session names the key it was made with (a key id: a fingerprint,
never the key). One key is **active** and makes everything new; older keys only decrypt and verify
until they are **retired**, so sessions signed before a rotation keep working until they expire
(30 days). Each replica re-reads the keys every 15 seconds, and at once when it meets a key id it
doesn't know yet, so replicas pick up a rotation without a restart.

All of it is done with one command, run in any one pod or container of the release (the database
must already be migrated to v1.2.5, which the server does at startup):

```bash
kubectl -n obzly exec deploy/obzly-worker -- ./main rotate-master-secret --status   # Helm
docker compose exec obzly ./main rotate-master-secret --status                     # Compose
```

`--status` lists the keys (id, active or not, where each comes from, whether this process has
it) and how many stored values use each; it changes nothing.

## Move the key out of the database

1. Generate a key and put it in your secret manager: `openssl rand -base64 48` (at least 32
   characters).
2. Give it to every obzly replica and roll them out: Helm `secrets.extra.OBZLY_MASTER_KEY`, or a
   key in `secrets.existingSecret`; Compose `environment:` or a file named by
   `OBZLY_MASTER_KEY_FILE`. Setting it switches nothing yet; startup logs "A key in
   OBZLY_MASTER_KEY is not in use yet".
3. Run `./main rotate-master-secret`. It makes that key active, waits 35 seconds (`--settle`) so
   every replica uses it, then re-encrypts every stored secret under it. It prints how many values
   moved; exit code 2 means some were left (run it again, `--status` shows where).
4. After 30 days, when no session signed with the old key is left, run
   `./main rotate-master-secret --retire`. It deletes the old key from the database (and the old
   `secret_keys` row), refusing while any stored value still uses it. From then on a database copy
   holds no key.

## Rotate

- **Key in the environment:** put the new key first and keep the current one after it:
  `OBZLY_MASTER_KEY=<new>,<current>` (or one per line in the file). Roll out every replica, run
  `./main rotate-master-secret`, and after 30 days `--retire`; then drop the old key from the
  variable. Keep a copy of it while backups made before the rotation are kept.
- **Key in the database:** run `./main rotate-master-secret`; it generates the new key. Then
  `--retire` after 30 days.

An interrupted rotation (pod killed, database failover) is finished by running the same command
again: while stored values still use an older key it completes that rotation instead of adding
another key. Each value is replaced only if it hasn't changed since it was read, so saves made
during the rotation are never lost.

## After a suspected leak of the database or the key

1. Rotate as above (to a new environment key if you can), then retire at once with
   `./main rotate-master-secret --retire --force`. Every session signed with an older key ends:
   everyone signs in again.
2. Re-encryption protects what is stored from now on; whoever had the old key and a copy of the
   database could already read the secrets in it. Change them where they come from: SSO client
   secrets at the identity provider, webhook URLs and routing keys, the SMTP password, cloud
   connection and destination ingest keys; have users re-enroll MFA
   (`./main --email <user> --reset-mfa`).

## Replicas, upgrades and rollback

- A replica that doesn't have the active environment key refuses to start ("The active master key
  is supplied through the environment but this replica doesn't have it"). Give the key to every
  replica before rotating to it.
- Upgrading to v1.2.5 needs nothing: the existing key is imported as the original key and keeps
  writing the old formats, so replicas still on the previous release read everything during the
  rollout. Only a rotation changes formats.
- Rolling back to a release before v1.2.5 works until the first rotation. After a rotation the old
  release can't read values or sessions made with the new key; after `--retire` of the original
  key it would start with a new key and read nothing stored. Restore the pre-upgrade backup
  instead.
- Restores: see [backup-restore.md](backup-restore.md#key-material). A backup is only readable with
  the keys it was made under.
