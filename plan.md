<!--
SPDX-FileCopyrightText: 2026 Authelia

SPDX-License-Identifier: Apache-2.0
-->

# Plan: storage backup and restore commands

Plan for [authelia/authelia#13272](https://github.com/authelia/authelia/issues/13272), "Add backup and restore
commands". Written against commit `584f014`, where the latest storage schema version is 41, and revised after a second,
independent validation at `7ef4579`, which differs from it only in dependency versions.

## Summary

Add three commands under `authelia storage`:

```text
authelia storage backup [--file <path>] [--exclude <group>,...]
authelia storage backup verify <file>
authelia storage restore <file> [--exclude <group>,...]
```

- **backup** writes every row of every Authelia table to one file. Authelia does this itself through its existing
  database connection, so no `pg_dump`, `mysqldump` or `sqlite3` is needed.
- **restore** loads that file into an empty database. A backup taken at the latest schema version restores into any
  supported backend, so one taken from SQLite restores into PostgreSQL or MySQL and the reverse. That is the backend
  migration path the issue asks for. An older backup restores into the backend it came from.
- **backup verify** checks a file is complete, unmodified, and readable with the configured encryption key, without
  touching a database.

Two choices carry most of the design:

1. **Rows are copied exactly as stored.** Columns Authelia encrypts stay encrypted in the backup. Restoring needs the
   same `storage.encryption_key`, and the backup never contains a secret in the clear that the database does not.
2. **Restore reuses the migrations.** It creates the schema at the version the backup was taken at, loads the rows, then
   runs the normal upgrade. An old backup restores into a newer Authelia without any per-version restore code.

A prototype of the core copy logic passed for all nine source and target combinations of SQLite, PostgreSQL and MariaDB.
See [Evidence](#evidence-from-the-prototype). It also found a backend difference that would have broken a naive
implementation.

A second run, written independently of the prototype, reproduced that result and went further. It found four places
where the first version of this plan would not have worked, and this version corrects them. See
[Evidence from the validation](#evidence-from-the-validation).

The issue is labeled `status/needs-design`, so the first deliverable is an architecture decision record, and
[Open questions](#open-questions-for-the-maintainers) lists what it has to settle. No issue comments were visible when
this was written or when it was revised, so no maintainer direction is assumed.

## What the issue asks for

| Ask in the issue                                            | Where this plan covers it                              |
| :---------------------------------------------------------- | :----------------------------------------------------- |
| Back up the entire stored state and restore it from scratch | Phases 1 and 2                                         |
| No external tools                                           | The engine uses the existing connection and Go stdlib  |
| A migration path between SQLite, PostgreSQL and MySQL       | The same commands run with different `storage` config  |
| Automatic database backups before migrations                | Phase 4, on the same engine                            |
| `storage export --output-file` and `storage import`         | Renamed, see [Commands](#commands) and open question 1 |

## Current state

- The only exports are three per-table commands that write YAML, TOML or JSON: TOTP configurations, WebAuthn
  credentials, and user opaque identifiers (`internal/commands/storage.go:623`, `:730`, `:873`; run functions in
  `internal/commands/storage_run.go:1163-1294`, `:1659-1788`, `:1984-2088`).
- They decrypt on export, so the TOTP export holds shared secrets in the clear. Their imports add rows through the
  normal save methods, which assign new row identifiers.
- The schema has 34 tables. 31 of them have no export at all, including the `encryption` table that holds the HMAC keys
  every signature in the database depends on.
- The storage layer already has the pieces a restore needs: `SchemaTables`, `SchemaVersion` and `SchemaMigrate` to any
  target version (`internal/storage/sql_provider_schema.go:52`, `:87`, `:186`), and an encryption key check
  (`internal/storage/sql_provider_encryption.go:161`).
- Authelia upgrades the schema automatically at startup (`internal/storage/sql_provider.go:639`) with no backup step.

## Design

### Commands

All three commands are added to `newStorageCmd` (`internal/commands/storage.go:16`), so they inherit its configuration
loading and its flags: `--config`, `--encryption-key`, `--sqlite.path`, `--postgres.*` and `--mysql.*`.

- `storage backup` writes the file. `--file`/`-f` sets the path, as the existing exports do, and replaces the issue's
  `--output-file`. The default name is `authelia.backup.<UTC timestamp>.zip`. It refuses to overwrite an existing file.
- `storage backup verify <file>` reads the file and reports what it holds. It exits non-zero if anything fails to
  verify.
- `storage restore <file>` requires the target database to be empty. It never drops or overwrites existing data.

Rules that differ from the other storage commands:

- `backup` must **not** call `CheckSchema` (`internal/commands/context.go:144`), which demands the latest schema. It
  accepts any schema version from 1 up to the latest this binary knows, so a database can be backed up before it is
  upgraded. It still requires a valid encryption key.
- `restore` needs no "type DESTROY to continue" prompt because it only ever writes to an empty database.
- Cross-backend migration is `backup` with the old configuration, then `restore` with the new one. The backup has to be
  at the latest schema version, so a database is upgraded before it is moved. The reason is under
  [Rules for moving between backends](#rules-for-moving-between-backends).

Why `backup` and `restore` rather than the `export` and `import` named in the issue body: the existing `import`
commands add records to a live database, while this one rebuilds a whole database and insists it is empty. Different
names keep that difference visible. The issue title already uses them.

### File format

A zip archive, written and read with `archive/zip` from the standard library:

```text
tables/<table>.jsonl      one file per table, one JSON array per row
manifest.json             written last, read first
manifest.json.hmac        keyed checksum of manifest.json
```

`manifest.json` describes everything needed to restore without consulting the source database. A backup taken from
SQLite also carries `orphans`, the number of rows in each table that break a foreign key. See
[Rules for moving between backends](#rules-for-moving-between-backends).

```json
{
  "format": 1,
  "created_at": "2026-12-26T09:00:00Z",
  "authelia_version": "v4.40.0",
  "storage": { "backend": "postgres", "schema_version": 41 },
  "excluded": ["logs"],
  "tables": [
    {
      "name": "user_opaque_identifier",
      "file": "tables/user_opaque_identifier.jsonl",
      "columns": [
        { "name": "id", "kind": "int" },
        { "name": "service", "kind": "text" },
        { "name": "sector_id", "kind": "text" },
        { "name": "username", "kind": "text" },
        { "name": "identifier", "kind": "text" }
      ],
      "rows": 12,
      "sha256": "<hex digest of the uncompressed .jsonl>"
    }
  ]
}
```

Each row is a JSON array in the manifest's column order. Every column has one of five kinds:

| Kind    | JSON encoding                            |
| :------ | :--------------------------------------- |
| `int`   | number, decoded as a 64-bit integer      |
| `bool`  | `true` or `false`                        |
| `text`  | string                                   |
| `bytes` | string holding standard base64           |
| `time`  | string holding an RFC 3339 UTC timestamp |

`null` is JSON `null` for every kind. A `text` value that is not valid UTF-8 is written as `{"base64": "..."}` instead
of a string, because `encoding/json` would otherwise replace the bad bytes silently. SQLite does not enforce UTF-8, so
this can occur.

Why this format:

- **Streaming.** A zip entry can be written without knowing its size first, so a table of any size is written in one
  pass with bounded memory. A tar archive cannot do this.
- **Self-checking.** The zip index sits at the end of the file, so a truncated backup fails to open at all. On top of
  that the manifest carries a row count and SHA-256 for each table.
- **Inspectable.** `unzip -p backup.zip manifest.json` works anywhere, and each table is plain JSON lines.
- **No new dependency.**

Reading must use a streaming `json.Decoder` with `UseNumber`, never `bufio.Scanner`: `cached_data.value` can be several
megabytes, far past the scanner's default line limit.

### What a backup contains

Every table Authelia created, at whatever schema version the database is at. At version 41 that is:

- **Keys and history:** `encryption`, `migrations`
- **User state:** `user_preferences`, `user_metadata`, `user_opaque_identifier`, `user_external_identity_links`,
  `duo_devices`, `totp_configurations`, `webauthn_users`, `webauthn_credentials`, `recovery_codes`,
  `recovery_codes_lock`
- **Regulation:** `banned_user`, `banned_ip`, and `authentication_logs` (group `logs`)
- **Verification:** `identity_verification`, `one_time_code`, `totp_history`
- **OpenID Connect:** `oauth2_consent_preconfiguration`, `oauth2_consent_session`, `oauth2_access_token_session`,
  `oauth2_authorization_code_session`, `oauth2_device_code_session`, `oauth2_openid_connect_session`,
  `oauth2_pkce_request_session`, `oauth2_refresh_token_session`, `oauth2_par_context`
- **Replay protection:** `oauth2_blacklisted_jti`, `oauth2_blacklisted_iss_jti`, `oauth2_request_replay`,
  `oauth2_dpop_nonce`, `oauth2_dpop_proof`
- **Sessions:** `session` (group `sessions`)
- **Cache:** `cached_data` (group `cache`)

How the contents are chosen:

- `--exclude` takes group names, not table names, so it stays stable as the schema changes. Only the three groups above
  exist. Each is a table with no foreign keys whose absence leaves a working database: logs can be very large, sessions
  only cost users a sign in, and the cache is downloaded again.
- Which tables to read is decided by listing the tables that exist and keeping those on a fixed list of every table name
  Authelia migrations have ever created: the 34 current names plus `u2f_devices` and `webauthn_devices` from older
  schemas. Anything else found in the database is skipped with a warning. That covers a database shared with another
  application, SQLite's own `sqlite_sequence`, and `_bkp_*` tables. Those are left by an interrupted migration or, at
  versions 2 to 6 on PostgreSQL and MySQL, by the version 2 migration itself. They hold copies that nothing reads.
- Row identifiers are kept. `oauth2_consent_session.preconfiguration` references `oauth2_consent_preconfiguration.id`,
  so they have to be.

Not in the backup, because it is not in the SQL storage: the configuration files and secrets, the users file or LDAP
directory, and sessions when `session.storage` is `cache`. The documentation must say so plainly.

### Encryption and integrity

- **Encrypted columns are copied as ciphertext.** This works across backends because the additional authenticated data
  binds each value to its table, column and a natural key such as the username or signature, never to a numeric id or a
  backend (`internal/storage/encryption_aad.go:74`). The prototype and the validation both confirmed encrypted values
  still decrypt after moving between all three backends.
- **The `encryption` table comes along**, so the HMAC keys stored in it keep working. One-time codes, TOTP history,
  recovery codes, external identity links and session identifiers all depend on them.
- **Session data is the one column the storage key does not cover.** The `data` column of the `session` table is sealed
  with a key derived from `session.secret`, not from the storage encryption key (`internal/session/provider.go:25`), and
  is bound to the cookie domain. It is copied as stored like everything else. Restored sessions work only while
  `session.secret` and the domain are unchanged. Otherwise they are dead rows and users sign in again. `change-key` does
  not touch this column and the encryption check does not cover it.
- **Restoring with a different key** is not a special case: restore with the old key using `--encryption-key`, then run
  the existing `authelia storage encryption change-key`.
- **The manifest is authenticated.** `manifest.json.hmac` is an HMAC-SHA256 of the manifest bytes, keyed by
  `utils.DeriveCryptographicKey` over the raw encryption key with a new info string, `authelia:kdf:storage:backup:v1`.
  This follows the pattern of `hkdfKeyInfo` (`internal/storage/const.go:144`). Because the manifest holds a SHA-256 for
  every table, this covers the whole archive.

  The reason to bother: most columns are not encrypted, and some of them matter. Someone able to edit a backup could
  remap `user_opaque_identifier` rows to change who an OpenID Connect subject is, delete bans, or add a consent
  pre-configuration. The check also turns "wrong encryption key" into one clear error before anything is written.

- **The file is not encrypted as a whole.** Usernames, IP addresses, email addresses and authentication logs are
  readable in it, exactly as they are in the database. It is created with mode `0600`, and the documentation tells
  operators to protect it as they protect the database.

### Backup procedure

1. Check the schema version is between 1 and the latest known, and the encryption key is valid.
2. Open one transaction for the whole read so the backup is a single consistent snapshot. On PostgreSQL and MySQL use
   `sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}`, which does not block a running Authelia.
3. List the tables, filter them as described above, and order them so referenced tables come first:
   `user_opaque_identifier`, `oauth2_consent_preconfiguration`, `oauth2_consent_session`, then the rest by name.
4. For each table, look up its columns, leave out generated ones, and select the rest by name ordered by `id`.
   `recovery_codes_lock` is the one table without an `id` and is ordered by `username`. Do not take the ordering column
   from the catalog: on PostgreSQL `totp_configurations` has no primary key.
5. Take each column's kind from `sql.ColumnType.DatabaseTypeName()`, never from the Go type of the scanned value. An
   unrecognized type name is an error, so a future migration cannot silently produce a bad backup.
6. Stream rows into the zip entry while counting them and hashing the uncompressed bytes.
7. On SQLite, run `PRAGMA foreign_key_check` in the same transaction. Warn when it reports rows, naming the tables, and
   record the count for each table in the manifest as `orphans`. Such a backup restores into SQLite but not into
   PostgreSQL or MySQL.
8. Write the manifest and its HMAC, then close. Write to a temporary file in the destination directory and rename it
   into place, so a partial file never appears under the final name.

On SQLite the transaction holds the write lock for as long as the backup runs. The driver ignores transaction options
and the provider's DSN sets `_txlock=immediate` (`internal/storage/const.go:107`). A running Authelia can still read,
but it does not simply wait to write: each write waits for the driver's five second busy timeout and then fails with
`database is locked`, so sign-ins made during a longer backup fail. That is milliseconds for a typical database and
roughly ten seconds per million log rows. Document it and suggest `--exclude logs` or a quiet period.

### Restore procedure

Steps 1 to 4 change nothing, so a restore that cannot succeed fails before it touches the database.

1. Open the archive, read `manifest.json` and its HMAC, and verify the HMAC with the configured key before parsing
   anything.
2. Validate the manifest: `format` is 1, the schema version is between 1 and the latest this binary knows, every table
   is on the known list, every table and column name matches `^[a-z][a-z0-9_]*$`, and every entry is exactly
   `tables/<table>.jsonl`. Names from the archive are placed into SQL text, so this is a security control, not tidiness.
   Two more checks apply when the target is a different backend from the one in the manifest: the schema version has to
   be the latest this binary knows, and PostgreSQL and MySQL, which enforce foreign keys, refuse a backup whose manifest
   lists `orphans`. Both are explained under [Rules for moving between backends](#rules-for-moving-between-backends).
3. Read every table entry once to confirm its row count, its SHA-256, and that every row decodes with the right number
   of values. Nothing is ever extracted to disk.
4. Check the target is empty: it holds no table on the known list and no table whose name starts with `_bkp_`, compared
   without regard to case. `SchemaVersion` returning 0 is not that check. Unless the tables it finds are those of a
   pre-1 database, it returns 0 for anything without a `migrations` table
   (`internal/storage/sql_provider_schema.go:87`), and every migration creates its tables with `IF NOT EXISTS`. With one
   Authelia table left in a database, SQLite and MySQL built the whole schema around it and kept its rows.
5. Create the schema at the backup's version with `SchemaMigrate(ctx, true, manifest.schema_version)`.
6. In one transaction:
   1. Delete the rows step 5 wrote to `encryption` and `migrations`. The backup's rows replace them. No other table
      holds rows at this point: the migrations seed nothing else.
   2. For each table in manifest order, check every archive column exists in the target, then insert the rows **by
      column name** in batches. Generated columns in the target are left for the database to compute.
   3. On PostgreSQL, move each `id` sequence past the restored rows with `setval(pg_get_serial_sequence(...))`. SQLite
      and MySQL advance on their own, which the prototype confirmed. On every backend the next id follows the highest
      restored one, not the source's own position, so an id freed by deleting the newest rows before the backup can be
      issued again. Nothing in the schema depends on that: the only column that refers to a numeric id is
      `oauth2_consent_session.preconfiguration`, and Authelia never deletes a pre-configuration.
   4. Commit.
7. If the backup's schema version is older than the latest, run `SchemaMigrate(ctx, true, SchemaLatest)`. This also
   converts values from the pre-25 encryption scheme, because the existing migrations already do.
8. Run the verbose encryption check (`SchemaEncryptionCheckKey(ctx, true)`) and print a per-table row count.

`backup verify` is steps 1 to 3 on their own, without the two checks in step 2 that need a target.

Failure handling:

- A failure in step 6 rolls the transaction back, then drops the tables step 5 created so the command can simply be run
  again: every table on the known list and every `_bkp_` table, in the reverse of the load order so no foreign key is in
  the way. Step 4 established that none of them existed beforehand, so this removes nothing the restore did not create.
  If that clean-up fails, say so and say what state the database is in.
- The same clean-up runs when step 5 fails part way. That can leave tables behind on MySQL, where schema changes are not
  transactional.
- Do **not** clean up with a down migration to version 0, which is what the first version of this plan did. The
  existing down migrations cannot reach 0 on MySQL or MariaDB from schema version 12 or later, which is every database
  since 4.38.0, nor on PostgreSQL from versions 2 to 6. On MySQL the attempt leaves the database worse off than before
  it. See [Existing defects](#existing-defects-found-by-the-validation).
- A failure in step 7 leaves a consistent database at the backup's schema version with all rows loaded. Report it as a
  failed upgrade, which is what it is, and point to `authelia storage migrate up`.

### Rules for moving between backends

The table and the first four rules below were observed on real databases during the prototype and again during the
validation. The fifth and sixth rules come from the validation. The last one mixes documented behavior of the backends
with differences the validation found by comparing their catalogs.

| Kind    | SQLite                          | PostgreSQL                  | MySQL and MariaDB         |
| :------ | :------------------------------ | :-------------------------- | :------------------------ |
| `int`   | `INTEGER`                       | `INT4`, `INT8`              | `INT`, `UNSIGNED BIGINT`  |
| `bool`  | `BOOLEAN`                       | `BOOL`                      | `TINYINT`                 |
| `text`  | `VARCHAR(n)`, `CHAR(n)`, `TEXT` | `VARCHAR`, `BPCHAR`, `TEXT` | `VARCHAR`, `CHAR`, `TEXT` |
| `bytes` | `BLOB`                          | `BYTEA`                     | `BLOB`                    |
| `time`  | `DATETIME`, `TIMESTAMP`         | `TIMESTAMPTZ`               | `TIMESTAMP`               |

These are the names each driver reports, and between them they cover all 320 columns. They also cover every column at
every earlier schema version, back to 1. SQLite includes the declared length, which is stripped before matching.

- **Generated columns are never exported or inserted.** MySQL has one that the other backends lack:
  `user_external_identity_links.issuer_digest` (`internal/storage/migrations/mysql/V0034.ExternalIdentity.up.sql:8`).
  Find them with `PRAGMA table_xinfo` on SQLite, `is_generated` in `information_schema.columns` on PostgreSQL, and
  `extra` in `information_schema.columns` on MySQL.
- **Match columns by name, never by position.** Three tables have their columns in a different order on at least one
  backend: `oauth2_par_context`, `oauth2_consent_session` and `oauth2_blacklisted_jti`.
- **Trim trailing spaces from PostgreSQL `BPCHAR` values on export.** PostgreSQL pads `CHAR(n)` values to their full
  length when it returns them. SQLite stores exactly what it is given, so a padded value restored there would no longer
  match the unpadded value Authelia looks up.
- **Timestamps keep the precision of the coarsest backend involved.** SQLite stores nanoseconds and PostgreSQL
  microseconds. MySQL stores whole seconds in 51 of its 52 timestamp columns, because the schema declares them as plain
  `TIMESTAMP`. A MySQL deployment already has that precision in normal use. MariaDB drops the fraction and MySQL is
  documented to round it, so tests compare times to within a second and not for equality.
- **Only a backup at the latest schema version moves between backends.** Restore refuses a backup from a different
  backend unless its schema version is the latest this binary knows. The tables and columns have had the same names on
  all three backends at every version, but not the same constraints: a fix often reached one backend in a later
  migration. Restore creates the target at the backup's version, so an old backup would be loaded under constraints its
  own backend never had. Two cases from released versions failed in the validation:
  - `oauth2_device_code_session.challenge_id` and `subject` were nullable on SQLite from version 18. On PostgreSQL both
    were `NOT NULL`, and on MySQL `subject` was, until version 23. Versions 20 to 22 shipped in 4.39.0 to 4.39.11, and
    a device code session starts with both empty.
  - `cached_data.value` was a 64 KiB `BLOB` on MySQL until version 21.

  An older database is moved by upgrading it first. An old backup is moved by restoring it into the backend it came
  from and backing that up again.

- **SQLite does not enforce foreign keys, so its rows can be orphans.** The provider's DSN never turns enforcement on
  (`internal/storage/const.go:107`), so nothing is refused and nothing cascades. `authelia storage clean oauth2` deletes
  stale consent sessions and relies on the cascade to remove the sessions issued under them
  (`internal/storage/sql_provider.go:2914`). On SQLite those rows stay, and PostgreSQL and MySQL refuse them. This is
  why backup step 7 counts them and restore step 2 refuses them before anything is changed. The rows are debris that the
  other backends would already have deleted, so the remedy is to remove them from the SQLite database and back it up
  again. How that is done is open question 10.
- **Some data fits one backend and not another**, and the restore then fails cleanly with the table and row named:
  - Usernames differing only by case, under MySQL's case-insensitive collation.
  - Values longer than a `VARCHAR(n)` that SQLite never enforced.
  - A WebAuthn credential description over 30 characters going into MySQL. Authelia accepts 64
    (`internal/handlers/webauthn.go:18`) and so do the PostgreSQL and SQLite columns, but the MySQL column is
    `VARCHAR(30)`.
  - A value over 64 KiB going into one of MySQL's 63 `TEXT` and 13 `BLOB` columns, or over 16 MiB going into
    `cached_data.value`. PostgreSQL and SQLite have no such limits.
  - A `NULL` in one of the four columns that are nullable on one backend and not on another:
    `webauthn_credentials.attachment`, `oauth2_par_context.audience`, `oauth2_par_context.resource` and
    `cached_data.value`. Authelia wrote none in the validation.
  - Timestamps outside MySQL's 1970 to 2038 range, and text PostgreSQL rejects.

## Evidence from the prototype

A throwaway test in `internal/storage` implemented steps 2 to 6 of the backup and steps 4 to 7 of the restore, round
tripping the data through JSON in memory. It ran against SQLite (`mattn/go-sqlite3` 1.14.53), PostgreSQL 16.16 and
MariaDB 10.11.14. It has been deleted and is not part of this change.

What it established:

- **Schema.** With the real migrations applied to each backend, version 41 has 34 tables and 320 ordinary columns with
  identical names on all three, plus the one MySQL generated column. There are 15 foreign keys, all in the chain given
  in the backup procedure. Only `recovery_codes_lock` has no `id` column.
- **All nine combinations work.** A database seeded through the provider's own save methods was backed up from each
  backend and restored into each backend. The source and target then compared equal row for row at the coarser
  timestamp precision.
- **The restored database behaves correctly**, checked through the provider and not just by comparing rows:
  `StartupCheck` passes, the verbose encryption check passes, TOTP secrets, WebAuthn keys, OAuth 2.0 session data and
  encrypted cache values decrypt, a recovery code is still found by its plaintext, an external identity link still
  verifies, a session is still found by its signature, and new rows insert without identifier collisions.
- **Old backups restore.** A database migrated down to version 24 or 33, backed up, restored into a different backend
  and upgraded to 41 then passed `StartupCheck` and the verbose encryption check, and its TOTP, WebAuthn and OAuth 2.0
  data decrypted. This held for all six cross-backend pairs. Version 24 predates the current encryption scheme, so it
  exercised the conversion in the existing migrations.
- **Time zones.** The nine combinations also passed with the application in `America/New_York` and both servers in UTC.
- **Speed**, for 100,000 `authentication_logs` rows on one four-core machine over loopback:

  | Backend    | Backup        | Restore, one `INSERT` per row |
  | :--------- | :------------ | :---------------------------- |
  | SQLite     | 100,000 row/s | 56,000 row/s                  |
  | PostgreSQL | 124,000 row/s | 12,000 row/s                  |
  | MariaDB    | 130,000 row/s | 7,000 row/s                   |

  That is about 150 bytes per row before compression. A million log rows would restore into MariaDB in a little over two
  minutes even without batching.

What it did not cover: the zip container and HMAC, batched inserts, Oracle MySQL as opposed to MariaDB, and anything
larger than 100,000 rows. Those are covered by the test plan below.

## Evidence from the validation

The plan was checked a second time on 1 January 2027, at `7ef4579`, against the same versions of SQLite, PostgreSQL and
MariaDB. Every file and line reference in it was checked against the code, and the copy logic was written again from
the rules above, without the prototype. Unlike the prototype, that harness is kept. It is
`internal/storage/zz_planverify_*_test.go` on this branch, behind the `planverify` build tag so that nothing builds it
by default, and the comment at the top of the first file says how to run it. It is evidence for this plan and is not to
be submitted upstream.

What it confirmed:

- **Every schema figure in this plan.** The 34 tables, 320 columns and identical names, the generated column, the three
  tables with a different column order, the 15 foreign keys, the 52 timestamp columns, and the type names in the table
  above. The migrations have created exactly the 36 table names on the known list, and the fixed table order satisfies
  every foreign key at every schema version from 1 to 41.
- **All nine combinations at version 41**, with the rows equal and the same provider-level checks as the prototype. 24
  of the 34 tables held rows, among them every table with an encrypted column and every table signed with a key held in
  the `encryption` table.
- **Old backups at versions 24 and 33**, for all six cross-backend pairs.
- **The backend behaviors the rules rest on:** the padding, the PostgreSQL sequences, the whole seconds, the MySQL
  driver returning text as bytes and booleans as integers, and SQLite ignoring the transaction options.

What it added:

- **Old backups at every version.** Each of the six cross-backend pairs was run from every version from 1 to 40, which
  is 240 cases. 216 restored, upgraded and passed their checks. 12 failed while loading, for the two reasons given under
  [Rules for moving between backends](#rules-for-moving-between-backends). The last 12 could not be set up, because a
  MySQL database cannot be migrated down past version 7.
- **Removing a schema.** An empty schema created at each version was migrated down to 0. That works from every version
  on SQLite, fails from versions 2 to 6 on PostgreSQL, and fails from versions 12 to 41 on MariaDB. Dropping the tables
  in the reverse of the load order works from every version on all three, and the schema can be created again
  afterwards.
- **A failed load, from end to end.** A load made to fail on its last table was rolled back, its tables were dropped,
  and the same restore then succeeded and passed every check. This held on all three backends.
- **The empty check.** With one Authelia table left in a database and no `migrations` table, `SchemaVersion` returned 0
  on all three backends. The migrations then ran to version 41 around that table on SQLite and MariaDB and kept its row.
  PostgreSQL refused.
- **Orphaned rows.** `DeleteStaleOAuth2ConsentSessions` removed a consent session on every backend. PostgreSQL and
  MariaDB removed the five session rows issued under it and SQLite kept all five. `PRAGMA foreign_key_check` reported
  them, and loading that SQLite database into either server failed on the foreign key.
- **Constraints.** Comparing the catalogs at version 41 found the four columns that differ in nullability and the one
  that differs in length.
- **A backup on a live SQLite database.** While a transaction like the backup's was open, a write from a second process
  waited five seconds and failed with `database is locked`. A read succeeded.

What it changed in this plan:

1. Restore removes its tables by dropping them, not with a down migration.
2. A backup moves between backends only at the latest schema version.
3. The target counts as empty only when none of the known tables exists.
4. A backup of SQLite counts orphaned rows, and PostgreSQL and MySQL refuse a backup that has them.
5. Rows are ordered by `id`, not by a primary key taken from the catalog.
6. The integration tests empty a server database by dropping it, and test a failed restore on each server backend.
7. The list of data that does not fit another backend is longer, and restored sessions are documented as depending on
   `session.secret`.

What it did not cover: the zip container and HMAC, batched inserts, Oracle MySQL, and any measurement of speed. The
figures in the table above are the prototype's.

## Implementation

Four pull requests in order, plus one follow-up. Each is reviewable on its own. Project conventions that apply to all of
them:

- Commit messages are `<type>(<scope>): <summary>`, with a body for everything except `docs` commits. The rules are in
  `docs/content/contributing/guidelines/commit-message.md`.
- Every new file needs the SPDX header, or `reuse lint` fails.
- The patch coverage target in `.codecov.yml` is 90%.
- Generated files are regenerated, not edited: the storage mock and the command reference.
- Spelling is linted as US English (`.typos.toml`).
- The project's Artificial Intelligence Policy (`docs/content/policies/artificial-intelligence.md`) applies to
  everything submitted upstream:
  - A person has to review and fully understand each change before it is submitted.
  - The use of AI is disclosed in the first line of the pull request description.
  - The pull request description, the discussion, and replies to reviewers are written by a person, not by an AI tool.
  - No AI tool may be listed in a commit trailer such as `Co-authored-by`.
  - Large changes must not be produced solely by AI tools. This bears on how Phases 1 to 3 are written, and on the
    record in Phase 0, which is 400 lines drafted with one.
  - The policy covers issues as well as pull requests, so a person writes any report of the defects listed under
    [Existing defects](#existing-defects-found-by-the-validation).

### Phase 0: architecture decision record

The label requires a formal design step, and the project keeps these in
`docs/content/reference/architecture-decision-log/`.

- **Drafted** as `docs/content/reference/architecture-decision-log/4.md` with the status Proposed. It was scaffolded
  with `authelia-gen docs manage adr add` and carries the Design section above and the open questions below. It was
  revised together with this plan after the validation.
- **The copy set aside to carry over is out of date.** The branch `claude/adr-storage-backup-restore` is one commit on
  top of upstream `master` holding only the record. That commit is authored by the submitter and carries no AI trailer,
  as the Artificial Intelligence Policy requires, but it holds the record as it was before the validation. The
  submitter replaces its `4.md` with the one on this branch, again as their own commit with no AI trailer, before
  anything is carried over.
- **The record has to become the submitter's own.** It was drafted with an AI tool. The policy's rules on understanding
  every change and on large changes apply to it as much as to the code, and its Validation section makes claims the
  submitter will be asked to stand behind. Expect to rework it in your own words. The harness that produced those
  claims is on this branch so they can be run again.
- **This repository is a draft.** The pull request will be opened from a fresh fork, so that commit has to be brought
  into the new fork first, either by cherry-picking it or by copying `4.md` and raising `next_id` in
  `.adr.config.json`. If the new fork starts from a later upstream `master`, check that the next record id is still 4.
- **Still to do, by a person:** open a pull request from the new fork upstream, link it from the issue, and ask for a
  decision on each open question. Then put the pull request in the record's change log, which shows `N/A` until one
  exists. Report the existing defects separately, since the plan no longer waits on them.

**Done when** a maintainer accepts the record. Phases 1 to 3 assume the recommendations stand, so adjust them first if a
decision goes the other way.

### Phase 1: storage engine

Commit type and scope: `feat(storage)`. No user-visible change.

New files in `internal/storage`:

- `backup.go`: `BackupOptions`, `RestoreOptions`, `BackupManifest`, `BackupTable`, `BackupColumn`, the kinds, the
  known-table list, the dependency order, and the exclusion groups.
- `backup_introspect.go`: column lookup per backend, generated column detection, and the type name to kind mapping.
- `backup_archive.go`: the zip writer and reader, row encoding and decoding, hashing, the HMAC, and the input limits.
- `backup_export.go`: `(*SQLProvider).Backup`.
- `backup_import.go`: `(*SQLProvider).Restore` and `(*SQLProvider).BackupVerify`.

Changes to existing files:

- `internal/storage/provider.go`: add a `BackupProvider` interface with the three methods and embed it in `Provider`,
  next to `RegulatorProvider` and `CachedDataProvider` at line 590.
- `internal/storage/const.go`: the HKDF info string and the format version.
- `internal/storage/errors.go`: one sentinel error per refusal, so commands and tests can match on them: wrong key or
  modified file, unsupported format, schema version too new, an old backup from another backend, orphaned rows the
  target would refuse, target not empty, corrupt table.
- `internal/storage/sql_provider_queries_special.go`: the column lookup queries for each backend.
- `internal/mocks/storage.go`: regenerate with `go generate github.com/authelia/authelia/v4/internal/mocks`.

Details that are easy to get wrong:

- Batch inserts by row count **and** by size, and stay under each driver's bind parameter limit. One `cached_data` row
  can be megabytes, and MySQL rejects a statement larger than `max_allowed_packet`.
- Bound everything read from the archive: manifest size, number of entries, and bytes per row. Reject duplicate entry
  names. The manifest has to be read before its HMAC can be checked, so the limits apply from the first byte.
- Quote identifiers per backend, after the validation in restore step 2.
- Use the configured PostgreSQL schema in every lookup, as `SchemaTables` already does.
- Run every statement of the load on the transaction's own connection, the column lookups included. On SQLite any other
  connection from the pool waits five seconds for the lock the load holds and then fails. The provider's own helpers,
  such as `SchemaTables` and `SchemaVersion`, use the pool, so call them before the transaction opens.
- Name the columns in every query that runs on both sides of a schema change. Restore changes the schema twice in one
  process, and pgx fails with `cached plan must not change result type` when a cached `SELECT *` meets a table that has
  gained a column.
- Bind times as `time.Time` and never as text, so that each driver applies its own zone handling. The MySQL DSN reads
  and writes times in the local zone.
- The clean-up after a failed load drops tables and nothing else. On MySQL the migrations also create two stored
  procedures, `PROC_DROP_INDEX` and `PROC_DROP_FOREIGN_KEY`. They can stay: the migration that creates them drops them
  first.

**Done when** the unit tests in the test plan pass and `golangci-lint` is clean.

### Phase 2: commands

Commit type and scope: `feat(commands)`.

- `internal/commands/storage.go`: `newStorageBackupCmd`, `newStorageBackupVerifyCmd` and `newStorageRestoreCmd`,
  registered in `newStorageCmd`. `backup` both runs and has a subcommand, as `storage user totp export` already does.
- `internal/commands/storage_run_backup.go`: the `RunE` methods, each a thin wrapper over a
  `runStorage...(ctx, w, store, ...)` function that takes an `io.Writer`, which is how the existing commands are tested.
- `internal/commands/const.go`: the `Short`, `Long` and `Example` text and an `exclude` flag name.
- Output for each command: one line per table with its row count, then a summary line with the schema version, the
  file, and for `restore` the version it was upgraded to.
- Regenerate the command reference with `go run ./cmd/authelia-gen docs cli`. This adds
  `authelia_storage_backup.md`, `authelia_storage_backup_verify.md` and `authelia_storage_restore.md` under
  `docs/content/reference/cli/authelia/` and updates `authelia_storage.md`.

**Done when** the command tests pass and the three commands work by hand against SQLite and one server backend.

### Phase 3: documentation and integration tests

Commit types: `docs` and `test(suites)`.

- New page `docs/content/configuration/storage/backups.md`: how to back up, verify and restore, how to move between
  backends, what the file contains and what it does not, how to protect it, what a backup does to a running SQLite
  deployment, and the limits on moving between backends from the Design section.
- The page has to be direct about three things the first version of this plan got wrong or left out. A database is
  upgraded before it is moved to another backend. A SQLite database may hold orphaned rows, and the page says how to
  find and remove them. A target that is not empty is emptied by the operator, and on MySQL and MariaDB that means
  dropping and recreating the database, because `authelia storage migrate down --target 0` does not work there.
- The page also says that restored sessions depend on `session.secret`, which is not in the backup.
- The same page needs a security note on restoring an old backup, since any restore to an earlier point undoes later
  changes: revoked tokens and bans come back, consumed codes are unconsumed, deleted credentials return, and signed-out
  sessions become valid again. Recommend `--exclude sessions` or `authelia storage encryption rotate hmac session` when
  the backup is not fresh.
- Update `docs/content/configuration/second-factor/recovery-codes.md:59`, which already describes "a standard storage
  backup" without there being one, and link the new page from `configuration/storage/introduction.md` and
  `configuration/storage/migrations.md`.
- Publish a JSON Schema for the manifest beside the existing export schemas, through
  `cmd/authelia-gen/cmd_docs_jsonschema.go`.
- Integration tests, described in the test plan.

**Done when** the docs build and lint, and the suites pass in CI.

### Phase 4: automatic backup before migrations (follow-up)

A separate pull request, because it adds configuration and changes startup behavior. The engine from Phase 1 already
handles a database that is not at the latest schema, which is the only thing this needs from it.

- **Explicit form:** `authelia storage migrate up --backup <file>` backs up, then migrates.
- These backups are taken at an old schema version by definition, so they restore into the backend they came from. That
  is the only use they have: putting a database back as it was before an upgrade.
- **Automatic form:** an opt-in setting. When it is set and startup finds pending migrations on a database at version 1
  or above, back up first at `internal/storage/sql_provider.go:639`. If the backup fails, do not migrate and do not
  start: an operator who asked for a safety net should not lose it silently.
- The setting's name and shape, where files go in a container, how many to keep, and what several replicas starting at
  once should do are all decisions for the architecture decision record. A possible shape:

  ```yaml
  storage:
    backup:
      before_migration:
        directory: '/config/backups'
        retention: 3
  ```

- This touches `internal/configuration/schema/storage.go`, `internal/configuration/validator/storage.go`, the generated
  configuration keys, `config.template.yml`, the configuration JSON Schema, and the storage documentation.

## Test plan

Unit tests in `internal/storage`, using real SQLite files in `t.TempDir()` as the existing storage tests do:

- **Round trip.** Seed every table, back up, restore into a new database, compare every row, then repeat the
  provider-level checks the prototype used.
- **Older schema versions.** For each version the down migrations can reach with data in place: seed at the latest
  version, migrate down, back up, restore, upgrade, check. SQLite reaches every version. This is a restore into the
  same backend, which is all an old backup supports.
- **Schema guard.** At every version from 1 to the latest, every table is on the known list and every column type maps
  to a kind. This is the test that fails when a future migration adds a table or type the engine does not know.
- **Dependency order.** At every version, the fixed table order satisfies every foreign key the schema declares, and
  dropping the tables in the reverse order leaves nothing behind.
- **Refusals.** Wrong key, edited manifest, edited table data, truncated file, unknown format, schema version too new,
  an old backup whose manifest names another backend, a backup with orphaned rows offered to a backend that enforces
  foreign keys, and a non-empty target. Each returns its own error and leaves the target unchanged.
- **Not quite empty.** A target that holds one known table and no `migrations` table is refused, and so is one that
  holds only a `_bkp_` table.
- **Hostile archive.** Unknown or malformed table and column names, duplicate entries, and an oversized manifest or row.
- **Exclusions.** Each group on backup and on restore, and the manifest records it.
- **Failure clean-up.** A load that fails part way leaves the target empty, at every schema version, and the same
  restore then succeeds.
- **Orphaned rows.** A SQLite database whose stale consent sessions have been cleaned up reports its orphans at backup
  and records them in the manifest.
- **Encoding.** Nulls, empty strings, binary with zero bytes, invalid UTF-8, multi-megabyte values, and 64-bit ids.

Command tests in `internal/commands`, in the style of `storage_run_test.go`: flag handling, refusing to overwrite a
file, file permissions, and the printed output.

Integration tests, because unit tests cannot reach PostgreSQL or MySQL:

- In the `Postgres`, `MySQL` and `MariaDB` suites: register TOTP for a user, back up, restore into a SQLite file using a
  second configuration, and back up again from SQLite. Then empty the server database by dropping and recreating it
  through the database container, which `DockerEnvironment.Exec` allows (`internal/suites/docker.go:192`). Restore the
  SQLite backup into it, and confirm the user can still complete two-factor sign in. That covers both directions for
  each server backend, and it runs against Oracle MySQL, which neither the prototype nor the validation did.
- Do not empty the server database with `authelia storage migrate down --target 0 --destroy-data`, as the first version
  of this plan did. It fails in the `MySQL` and `MariaDB` suites.
- In the same three suites: a restore that fails part way leaves an empty database, and a second restore into it
  succeeds. The unit tests cannot show this for MySQL, which is where it went wrong. A backup taken from SQLite with a
  row the server refuses is enough to cause the failure: two usernames that differ only by case for MySQL and MariaDB,
  and a value longer than its column for PostgreSQL.
- In the `CLI` suite: add steps to the ordered `TestStorage..` sequence at `internal/suites/suite_cli_test.go:820` for
  back up, verify, and restore into a second SQLite path.

## Risks

- **A future migration adds a table, type or generated column the engine does not handle.** The schema guard test
  fails, and at run time an unknown type is an error and never a silent skip.
- **The backends differ in a way not yet found.** The suites round trip real PostgreSQL, MySQL and MariaDB. That is how
  the prototype found the generated column. The validation found five more differences at the latest version by
  comparing the catalogs, and none of them shows up in a round trip of ordinary data, so a round trip alone does not
  settle this. Nothing in CI compares the three schemas with each other.
- **An old backup is restored into a different backend.** Refused, because the older schemas did not agree between
  backends. See [Rules for moving between backends](#rules-for-moving-between-backends).
- **A SQLite database holds orphaned rows.** Counted at backup and refused by PostgreSQL and MySQL before anything is
  changed. See open question 10.
- **A restore undoes security-relevant changes made since the backup.** Documented with the remedy. See open
  question 5.
- **The file exposes personal data.** It is created with mode `0600`, the documentation covers it, and it holds nothing
  the database does not.
- **The encryption key is lost.** The backup is then unreadable by design. The documentation says so prominently.
- **A large database makes one long restore transaction.** Rows are streamed and batched, `--exclude logs` removes the
  usual bulk, and the measured rates are acceptable.
- **MySQL cannot roll back schema changes if a restore fails.** Only the data load is one transaction. The tables the
  restore created are then dropped directly. The existing down migration cannot do it. See
  [Existing defects](#existing-defects-found-by-the-validation).
- **The target only looks empty.** The check is the absence of every known table, not a schema version of 0.
- **Authelia is started against the target during a restore.** Documented. The target is empty, so nothing should be
  using it.

## Existing defects found by the validation

None of these is part of this work, and the design above no longer depends on any of them. They are listed so that a
person can report them upstream. Each was observed on a real database with the harness.

- **MySQL and MariaDB cannot migrate down past version 7 from version 12 or later.**
  `V0012.WebAuthnMultiCookieDomain.down.sql:16` recreates `webauthn_devices` with an unnamed `UNIQUE KEY (kid)`, which
  MySQL names `kid`. `V0007.ConsistencyFixes.down.sql:32` then runs `CREATE UNIQUE INDEX kid` and fails with
  `Duplicate key name 'kid'`. The cause is in the migrations, so it does not depend on the server version. Started from
  version 26 or later, the rollback that follows fails as well and leaves the database at version 25 with the encryption
  key check failing. `authelia storage migrate down --target 0` has therefore not worked on these backends since 4.38.0.
- **PostgreSQL cannot migrate down to 0 from versions 2 to 6.** The version 2 down migration fails with
  `relation "totp_configurations_username_key" already exists`. Only a database last run by 4.34.0 to 4.37.2 is at one
  of those versions.
- **SQLite does not enforce foreign keys.** The DSN sets only `_txlock` (`internal/storage/const.go:107`), so
  `PRAGMA foreign_keys` is off. `DeleteStaleOAuth2ConsentSessions` says that the session tables cascade
  (`internal/storage/sql_provider.go:2914`), which is true on PostgreSQL and MySQL only. On SQLite
  `authelia storage clean oauth2` leaves those rows behind.
- **The MySQL `webauthn_credentials.description` column is `VARCHAR(30)`**
  (`internal/storage/migrations/mysql/V0012.WebAuthnMultiCookieDomain.up.sql:10`), while Authelia accepts 64 characters
  (`internal/handlers/webauthn.go:18`) and the other two backends store them.
- **Four columns differ in nullability between backends at version 41:** `webauthn_credentials.attachment` is nullable
  on SQLite only, `oauth2_par_context.audience` on PostgreSQL only, `cached_data.value` on MySQL only, and
  `oauth2_par_context.resource` is `NOT NULL` on SQLite only. PostgreSQL's `totp_configurations` also has no primary
  key.

## Open questions for the maintainers

Each has a recommendation, and the plan above assumes it.

1. **Command names.** `backup` and `restore`, or `export` and `import` as in the issue body? Recommended: `backup` and
   `restore`, for the reason given under Commands.
2. **File format.** Recommended: the zip of JSON lines described above. The main alternative is to make the backup a
   SQLite database and treat restore as a copy between two providers. That needs no format of its own and the file is
   directly usable, but it has no built-in corruption detection, ties every backup to the SQLite driver, and needs the
   same copy logic anyway. A single YAML or JSON document, like the existing exports, cannot be streamed.
3. **Ciphertext or plaintext.** Recommended: copy encrypted columns as they are. Decrypting on backup would allow
   restoring under a different key in one step, at the cost of writing every TOTP secret to disk in the clear.
   `change-key` already covers that case.
4. **Authenticating the manifest.** Recommended: yes. It is small, and it closes the gap described under Encryption and
   integrity.
5. **Short-lived state on restore.** Recommended: restore exactly what the backup holds, sessions included, and
   document the consequences. The alternative is to leave sessions out by default so a restore always forces a new sign
   in.
6. **Migration history.** Recommended: restore the source's `migrations` rows, so the restored database is equivalent
   to the original and later upgrades append to its history. The alternative keeps only the rows the restore itself
   wrote.
7. **Encrypting the whole file.** Recommended: not in the first version. Operators can encrypt the file with their own
   tooling.
8. **The Phase 4 setting.** Name, shape, retention, and behavior with several replicas.
9. **Old backups and other backends.** Recommended: refuse to restore a backup from a different backend unless it is at
   the latest schema version, and say how to get there. The alternative is to allow it and let the load fail on the
   rows the target's old schema rejects, which is what the validation saw at versions 18 to 22.
10. **Orphaned rows in SQLite.** Recommended: count them at backup, refuse them early at restore, and fix the cause in
    the storage layer as its own change, so that `authelia storage clean oauth2` removes on SQLite what the other
    backends cascade. Until then the documentation gives the statements that remove them. The alternative is an option
    for backup to leave them out, which needs the foreign keys written into the engine.

## Out of scope

- Backing up anything outside the SQL storage: configuration, secrets, the users file, LDAP, or sessions kept in the
  cache backend.
- Restoring into a database that already has data, merging, or restoring selected tables or users.
- Emptying a non-empty target automatically. That stays a deliberate act by the operator:
  `authelia storage migrate down --target 0 --destroy-data` on SQLite and PostgreSQL, and dropping and recreating the
  database on MySQL and MariaDB, where that command does not work at present.
- Fixing the defects listed under [Existing defects](#existing-defects-found-by-the-validation). They are reported and
  fixed on their own.
- Incremental or point-in-time backups, scheduling, and off-site copies. A cron job calling `authelia storage backup`
  covers scheduling.
- Changes to the existing TOTP, WebAuthn and identifier export and import commands.
