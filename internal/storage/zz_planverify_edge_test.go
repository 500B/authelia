// SPDX-FileCopyrightText: 2027 Authelia
//
// SPDX-License-Identifier: Apache-2.0

//go:build planverify

package storage

// The cases the plan was revised for: removing a schema, a target which only looks empty, rows which only SQLite
// accepts, and a backup taken while SQLite is in use. See zz_planverify_test.go for how to run them.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// pvRanges renders a sorted list of versions as ranges.
func pvRanges(versions []int) string {
	if len(versions) == 0 {
		return "none"
	}

	var parts []string

	start, previous := versions[0], versions[0]

	flush := func() {
		if start == previous {
			parts = append(parts, fmt.Sprint(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d to %d", start, previous))
		}
	}

	for _, version := range versions[1:] {
		if version != previous+1 {
			flush()

			start = version
		}

		previous = version
	}

	flush()

	return strings.Join(parts, ", ")
}

// pvDrop removes every table the migrations created, in the reverse of the load order so that no foreign key is in
// the way. This is the clean-up the plan proposes.
func pvDrop(t *testing.T, backend string, p *SQLProvider) (err error) {
	t.Helper()

	known, other := pvTables(t, p)

	ordered := pvOrder(known)

	tables := make([]string, 0, len(ordered)+len(other))

	for i := len(ordered) - 1; i >= 0; i-- {
		tables = append(tables, ordered[i])
	}

	for _, table := range other {
		if strings.HasPrefix(strings.ToLower(table), "_bkp_") {
			tables = append(tables, table)
		}
	}

	for _, table := range tables {
		if _, err = pvRaw(p).ExecContext(context.Background(), "DROP TABLE "+pvQuote(backend, table)); err != nil {
			return fmt.Errorf("drop %s: %w", table, err)
		}
	}

	return nil
}

// TestPVDownToZero records from which versions the existing down migrations can remove an empty schema.
func TestPVDownToZero(t *testing.T) {
	ctx := context.Background()

	for _, backend := range pvBackends {
		var works, fails []int

		left := map[int][]int{}

		for version := 1; version <= pvLatest; version++ {
			p := pvFresh(t, backend, pvDatabase(t, backend, "scratch"))

			require.NoError(t, p.SchemaMigrate(ctx, true, version))

			err := p.SchemaMigrate(ctx, false, 0)

			after, _ := p.SchemaVersion(ctx)

			if err == nil && after == 0 {
				works = append(works, version)
			} else {
				fails = append(fails, version)
				left[after] = append(left[after], version)
			}

			require.NoError(t, p.Close())
		}

		t.Logf("observed: %s removes an empty schema with a down migration to 0 from versions %s", backend, pvRanges(works))

		if len(fails) != 0 {
			t.Logf("observed: %s fails to from versions %s", backend, pvRanges(fails))

			for after, versions := range left {
				t.Logf("observed: %s is left at version %d when it started at %s", backend, after, pvRanges(versions))
			}
		}
	}
}

// TestPVPopulatedDownToZero records what a down migration to 0 does to a populated database at the latest version,
// which is how the first version of the plan emptied a server database.
func TestPVPopulatedDownToZero(t *testing.T) {
	ctx := context.Background()

	for _, backend := range pvBackends {
		database := pvDatabase(t, backend, "scratch")

		p := pvFresh(t, backend, database)

		require.NoError(t, p.StartupCheck())

		pvSeed(t, p)

		err := p.SchemaMigrate(ctx, false, 0)

		require.NoError(t, p.Close())

		p = pvOpen(t, backend, database)

		version, _ := p.SchemaVersion(ctx)
		result, cerr := p.SchemaEncryptionCheckKey(ctx, false)

		cause := "no error"
		if err != nil {
			cause = pvCause(err)
		}

		t.Logf("observed: %s populated at version %d, down to 0: %s. A new process then finds version %d, key check valid=%v", backend, pvLatest, cause, version, cerr == nil && result.Success())

		require.NoError(t, p.Close())
	}
}

// TestPVDropCleanup requires the clean-up of the plan to work at every version on every backend: create the schema,
// drop its tables, and do both again.
func TestPVDropCleanup(t *testing.T) {
	ctx := context.Background()

	for _, backend := range pvBackends {
		for version := 1; version <= pvLatest; version++ {
			p := pvFresh(t, backend, pvDatabase(t, backend, "scratch"))

			for round := 1; round <= 2; round++ {
				require.NoError(t, p.SchemaMigrate(ctx, true, version), "%s version %d round %d", backend, version, round)
				require.NoError(t, pvDrop(t, backend, p), "%s version %d round %d", backend, version, round)

				known, other := pvTables(t, p)

				require.Empty(t, known, "%s version %d round %d", backend, version, round)
				require.Empty(t, other, "%s version %d round %d", backend, version, round)
			}

			require.NoError(t, p.Close())
		}

		t.Logf("%s: create the schema, drop its tables in the reverse of the load order, and repeat: works at all %d versions", backend, pvLatest)
	}
}

// TestPVFailedLoad requires the whole failure path of the plan to work: a load which fails part way is rolled back,
// the tables are dropped, and the same restore then succeeds.
func TestPVFailedLoad(t *testing.T) {
	sp := pvFresh(t, providerSQLite, pvDatabase(t, providerSQLite, "source"))

	require.NoError(t, sp.StartupCheck())

	signature := pvSeed(t, sp)
	dump := pvExport(t, providerSQLite, sp)

	require.NoError(t, sp.Close())

	// The same dump with one row repeated in the last table loaded, which every backend refuses.
	broken := dump
	broken.Rows = map[string][][]any{}

	for table, rows := range dump.Rows {
		broken.Rows[table] = rows
	}

	last := "webauthn_credentials"

	require.NotEmpty(t, dump.Rows[last])

	broken.Rows[last] = append(append([][]any{}, dump.Rows[last]...), dump.Rows[last][0])

	for _, backend := range pvBackends {
		database := pvDatabase(t, backend, "target")

		p := pvFresh(t, backend, database)

		err := pvRestore(t, backend, p, broken)
		require.Error(t, err, backend)

		known, _ := pvTables(t, p)

		t.Logf("%s: the load failed as intended (%s), leaving %d empty tables", backend, pvCause(err), len(known))

		var n int

		require.NoError(t, pvRaw(p).QueryRowContext(context.Background(), "SELECT COUNT(*) FROM user_preferences").Scan(&n))
		require.Zero(t, n, "%s: the failed load was not rolled back", backend)

		require.NoError(t, pvDrop(t, backend, p), backend)
		require.NoError(t, pvRestore(t, backend, p, dump), "%s: the restore after the clean-up", backend)
		require.NoError(t, p.Close())
		require.NoError(t, pvCheck(t, backend, database, signature, pvLatest), backend)

		t.Logf("%s: after dropping the tables the same restore succeeded and passed every check", backend)
	}
}

// TestPVEmptyCheck records what the provider reports, and what the migrations do, when a table Authelia created is
// left in a database which has no migrations table.
func TestPVEmptyCheck(t *testing.T) {
	ctx := context.Background()

	for _, backend := range pvBackends {
		p := pvFresh(t, backend, pvDatabase(t, backend, "scratch"))

		require.NoError(t, p.SchemaMigrate(ctx, true, 1))

		raw := pvRaw(p)

		_, err := raw.ExecContext(ctx, "INSERT INTO user_preferences (username, second_factor_method) VALUES ('leftover', 'totp')")
		require.NoError(t, err)

		for _, table := range []string{"migrations", "encryption", "authentication_logs", "identity_verification", "totp_configurations", "u2f_devices", "duo_devices"} {
			_, err = raw.ExecContext(ctx, "DROP TABLE "+pvQuote(backend, table))
			require.NoError(t, err)
		}

		version, err := p.SchemaVersion(ctx)
		require.NoError(t, err)

		known, _ := pvTables(t, p)

		require.Equal(t, []string{"user_preferences"}, known, "the check of the plan sees the table")

		err = p.SchemaMigrate(ctx, true, SchemaLatest)

		outcome := "the migrations failed and changed nothing: " + pvCauseOf(err)

		if err == nil {
			var n int

			pvSeq++

			require.NoError(t, raw.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM user_preferences /* %d */", pvSeq)).Scan(&n))

			after, _ := p.SchemaVersion(ctx)

			outcome = fmt.Sprintf("the migrations ran to version %d around it and it still holds %d row", after, n)
		}

		t.Logf("observed: %s with one table left behind reports schema version %d, and %s", backend, version, outcome)

		require.NoError(t, p.Close())
	}
}

func pvCauseOf(err error) string {
	if err == nil {
		return ""
	}

	return pvCause(err)
}

// TestPVSQLiteOrphans records that the clean-up of stale consent sessions leaves the rows it expects to cascade on
// SQLite, that SQLite can report them, and that the other backends refuse them.
func TestPVSQLiteOrphans(t *testing.T) {
	ctx := context.Background()

	var dump pvDump

	for _, backend := range pvBackends {
		p := pvFresh(t, backend, pvDatabase(t, backend, "source"))

		require.NoError(t, p.StartupCheck())

		pvSeed(t, p)

		raw := pvRaw(p)

		_, err := raw.ExecContext(ctx, p.db.Rebind("UPDATE oauth2_consent_session SET responded_at = ? WHERE challenge_id = ?"), time.Date(2026, 12, 26, 9, 30, 0, 0, time.UTC), pvChallenge)
		require.NoError(t, err)

		deleted, err := p.DeleteStaleOAuth2ConsentSessions(ctx, time.Now(), time.Now(), time.Now())
		require.NoError(t, err)
		require.Equal(t, 1, deleted)

		children := 0

		for _, sessionType := range pvSessionTypes {
			var n int

			require.NoError(t, raw.QueryRowContext(ctx, p.db.Rebind("SELECT COUNT(*) FROM "+sessionType.Table()+" WHERE challenge_id = ?"), pvChallenge).Scan(&n))

			children += n
		}

		t.Logf("observed: %s deleted the stale consent session and kept %d of the 5 session rows issued under it", backend, children)

		if backend == providerSQLite {
			violations := pvStrings(t, raw, "PRAGMA foreign_key_check")

			require.Len(t, violations, children, "PRAGMA foreign_key_check must report every orphaned row")

			t.Logf("observed: sqlite PRAGMA foreign_key_check reports %d rows", len(violations))

			dump = pvExport(t, backend, p)
		}

		require.NoError(t, p.Close())
	}

	for _, backend := range pvBackends {
		p := pvFresh(t, backend, pvDatabase(t, backend, "target"))

		err := pvRestore(t, backend, p, dump)

		t.Logf("observed: the SQLite database with orphaned rows restored into %s: %s", backend, map[bool]string{true: "succeeded", false: "failed, " + pvCauseOf(err)}[err == nil])

		require.NoError(t, p.Close())
	}
}

// TestPVSQLiteBusy records what a second writer sees while a transaction like the one a backup uses is open.
func TestPVSQLiteBusy(t *testing.T) {
	ctx := context.Background()

	database := pvDatabase(t, providerSQLite, "source")

	p := pvFresh(t, providerSQLite, database)

	require.NoError(t, p.SchemaMigrate(ctx, true, SchemaLatest))

	tx, err := pvRaw(p).BeginTx(ctx, nil)
	require.NoError(t, err)

	var n int

	require.NoError(t, tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM authentication_logs").Scan(&n))

	other := pvOpen(t, providerSQLite, database)

	start := time.Now()

	err = other.SavePreferred2FAMethod(ctx, "writer", "totp")

	t.Logf("observed: a write from another process during the read transaction returned after %s with: %v", time.Since(start).Round(100*time.Millisecond), err)

	var read int

	err = pvRaw(other).QueryRowContext(ctx, "SELECT COUNT(*) FROM authentication_logs").Scan(&read)

	t.Logf("observed: a read from another process during the read transaction: %v", err)

	require.NoError(t, tx.Rollback())
	require.NoError(t, other.SavePreferred2FAMethod(ctx, "writer", "totp"), "the write succeeds once the transaction ends")
	require.NoError(t, other.Close())
	require.NoError(t, p.Close())
}
