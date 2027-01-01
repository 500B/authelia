// SPDX-FileCopyrightText: 2027 Authelia
//
// SPDX-License-Identifier: Apache-2.0

//go:build planverify

package storage

// This file and its siblings are the harness behind the "Evidence from the validation" section of plan.md. They are
// evidence for a design, not tests of the product: they are never built without the planverify tag and they must not
// be submitted upstream.
//
// They need a PostgreSQL server and a MySQL or MariaDB server which the harness may empty at will. Create three
// databases on each, named authelia, authelia_b and authelia_c, owned by a user named authelia with the password
// authelia, then run:
//
//	go test -tags planverify -count=1 -v -run '^TestPV' -timeout 60m ./internal/storage/
//
// The addresses default to tcp://127.0.0.1:5432 and tcp://127.0.0.1:3306 and can be set with PV_POSTGRES_ADDRESS and
// PV_MYSQL_ADDRESS. SQLite uses files in the test's temporary directory.
//
// A test fails only when something the plan relies on does not hold. The defects the plan works around are logged as
// observations and do not fail a test, so the harness keeps passing once they are fixed.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/authelia/authelia/v4/internal/configuration/schema"
)

const (
	pvKey    = "planverify-not-a-secret-planverify-not-a-secret"
	pvLatest = 41
)

var pvBackends = []string{providerSQLite, providerPostgres, providerMySQL}

// pvKnownTables is every table name the migrations have ever created: the 34 current names and the two old ones.
var pvKnownTables = map[string]bool{
	"authentication_logs": true, "banned_ip": true, "banned_user": true, "cached_data": true, "duo_devices": true,
	"encryption": true, "identity_verification": true, "migrations": true, "oauth2_access_token_session": true,
	"oauth2_authorization_code_session": true, "oauth2_blacklisted_iss_jti": true, "oauth2_blacklisted_jti": true,
	"oauth2_consent_preconfiguration": true, "oauth2_consent_session": true, "oauth2_device_code_session": true,
	"oauth2_dpop_nonce": true, "oauth2_dpop_proof": true, "oauth2_openid_connect_session": true,
	"oauth2_par_context": true, "oauth2_pkce_request_session": true, "oauth2_refresh_token_session": true,
	"oauth2_request_replay": true, "one_time_code": true, "recovery_codes": true, "recovery_codes_lock": true,
	"session": true, "totp_configurations": true, "totp_history": true, "user_external_identity_links": true,
	"user_metadata": true, "user_opaque_identifier": true, "user_preferences": true, "webauthn_credentials": true,
	"webauthn_users": true, "u2f_devices": true, "webauthn_devices": true,
}

// pvHead is the part of the load order which is not alphabetical: the tables other tables reference.
var pvHead = []string{"user_opaque_identifier", "oauth2_consent_preconfiguration", "oauth2_consent_session"}

// pvKinds is the type name to kind table of the plan.
var pvKinds = map[string]map[string]string{
	providerSQLite:   {"INTEGER": "int", "BOOLEAN": "bool", "VARCHAR": "text", "CHAR": "text", "TEXT": "text", "BLOB": "bytes", "DATETIME": "time", "TIMESTAMP": "time"},
	providerPostgres: {"INT4": "int", "INT8": "int", "BOOL": "bool", "VARCHAR": "text", "BPCHAR": "text", "TEXT": "text", "BYTEA": "bytes", "TIMESTAMPTZ": "time"},
	providerMySQL:    {"INT": "int", "UNSIGNED BIGINT": "int", "TINYINT": "bool", "VARCHAR": "text", "CHAR": "text", "TEXT": "text", "BLOB": "bytes", "TIMESTAMP": "time"},
}

var pvSeq int

func pvEnv(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

// pvDatabase returns the database to use for a role: a file for SQLite and a database name for the servers.
func pvDatabase(t *testing.T, backend, role string) string {
	t.Helper()

	if backend == providerSQLite {
		pvSeq++

		return fmt.Sprintf("%s/%s-%d.sqlite3", t.TempDir(), role, pvSeq)
	}

	switch role {
	case "source":
		return "authelia"
	case "target":
		return "authelia_b"
	default:
		return "authelia_c"
	}
}

func pvOpen(t *testing.T, backend, database string) *SQLProvider {
	t.Helper()

	config := &schema.Configuration{Storage: schema.Storage{EncryptionKey: pvKey}}

	switch backend {
	case providerSQLite:
		config.Storage.Local = &schema.StorageLocal{Path: database}

		provider, err := NewSQLiteProvider(config)
		require.NoError(t, err)

		return &provider.SQLProvider
	case providerPostgres:
		address, err := schema.NewAddress(pvEnv("PV_POSTGRES_ADDRESS", "tcp://127.0.0.1:5432"))
		require.NoError(t, err)

		config.Storage.PostgreSQL = &schema.StoragePostgreSQL{
			StorageSQL: schema.StorageSQL{Address: &schema.AddressTCP{Address: *address}, Database: database, Username: "authelia", Password: "authelia", Timeout: 5 * time.Second},
			Schema:     "public",
		}

		provider, err := NewPostgreSQLProvider(config, nil)
		require.NoError(t, err)

		return &provider.SQLProvider
	default:
		address, err := schema.NewAddress(pvEnv("PV_MYSQL_ADDRESS", "tcp://127.0.0.1:3306"))
		require.NoError(t, err)

		config.Storage.MySQL = &schema.StorageMySQL{
			StorageSQL: schema.StorageSQL{Address: &schema.AddressTCP{Address: *address}, Database: database, Username: "authelia", Password: "authelia", Timeout: 5 * time.Second},
		}

		provider, err := NewMySQLProvider(config, nil)
		require.NoError(t, err)

		return &provider.SQLProvider
	}
}

func pvRaw(p *SQLProvider) *sql.DB {
	return p.db.(*SQLXWrapDB).DB.DB
}

// pvFresh opens a provider on an empty database.
func pvFresh(t *testing.T, backend, database string) *SQLProvider {
	t.Helper()

	p := pvOpen(t, backend, database)

	ctx := context.Background()

	switch backend {
	case providerPostgres:
		_, err := pvRaw(p).ExecContext(ctx, "DROP SCHEMA IF EXISTS public CASCADE; CREATE SCHEMA public;")
		require.NoError(t, err)
	case providerMySQL:
		tables, err := p.SchemaTables(ctx)
		require.NoError(t, err)

		if len(tables) != 0 {
			_, err = pvRaw(p).ExecContext(ctx, "SET FOREIGN_KEY_CHECKS=0; DROP TABLE IF EXISTS `"+strings.Join(tables, "`, `")+"`; SET FOREIGN_KEY_CHECKS=1;")
			require.NoError(t, err)
		}
	}

	return p
}

func pvQuote(backend, identifier string) string {
	if backend == providerMySQL {
		return "`" + identifier + "`"
	}

	return `"` + identifier + `"`
}

type pvQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// pvStrings runs a query and returns every value as text, with NULL as the empty string.
func pvStrings(t *testing.T, q pvQuerier, query string, args ...any) (out [][]string) {
	t.Helper()

	rows, err := q.QueryContext(context.Background(), query, args...)
	require.NoError(t, err, query)

	defer rows.Close()

	columns, err := rows.Columns()
	require.NoError(t, err)

	for rows.Next() {
		values := make([]sql.NullString, len(columns))
		pointers := make([]any, len(columns))

		for i := range values {
			pointers[i] = &values[i]
		}

		require.NoError(t, rows.Scan(pointers...))

		row := make([]string, len(columns))

		for i, value := range values {
			row[i] = value.String
		}

		out = append(out, row)
	}

	require.NoError(t, rows.Err())

	return out
}

// pvTables returns the tables of the database which Authelia created, and separately any other table found.
func pvTables(t *testing.T, p *SQLProvider) (known, other []string) {
	t.Helper()

	tables, err := p.SchemaTables(context.Background())
	require.NoError(t, err)

	sort.Strings(tables)

	for _, table := range tables {
		switch {
		case pvKnownTables[table]:
			known = append(known, table)
		case table != "sqlite_sequence":
			other = append(other, table)
		}
	}

	return known, other
}

// pvOrder is the load order of the plan: the referenced tables first, then the rest by name.
func pvOrder(tables []string) (out []string) {
	set := map[string]bool{}

	for _, table := range tables {
		set[table] = true
	}

	for _, table := range pvHead {
		if set[table] {
			out = append(out, table)

			delete(set, table)
		}
	}

	var rest []string

	for table := range set {
		rest = append(rest, table)
	}

	sort.Strings(rest)

	return append(out, rest...)
}

type pvColumn struct {
	Name      string
	Type      string
	Kind      string
	Declared  string
	Generated bool
	NotNull   bool
	Length    string
	Precision string
}

type pvForeignKey struct {
	Table, Column, ParentTable, ParentColumn string
}

type pvSchema struct {
	Tables      map[string][]pvColumn
	Other       []string
	ForeignKeys []pvForeignKey
	PrimaryKeys map[string][]string
}

var pvLength = regexp.MustCompile(`\((\d+)\)`)

// pvCatalog reads what the catalog says about the columns of a table, keyed by column name.
func pvCatalog(t *testing.T, backend string, q pvQuerier, table string) (columns map[string]pvColumn, primary []string) {
	t.Helper()

	columns = map[string]pvColumn{}

	pvSeq++

	switch backend {
	case providerSQLite:
		// cid, name, type, notnull, dflt_value, pk, hidden.
		for _, r := range pvStrings(t, q, fmt.Sprintf("PRAGMA table_xinfo(%s) /* %d */", pvQuote(backend, table), pvSeq)) {
			column := pvColumn{Name: r[1], Declared: r[2], Generated: r[6] == "2" || r[6] == "3", NotNull: r[3] != "0" || r[5] != "0"}

			if match := pvLength.FindStringSubmatch(r[2]); match != nil {
				column.Length = match[1]
			}

			columns[r[1]] = column

			if r[5] != "0" {
				primary = append(primary, r[1])
			}
		}
	case providerPostgres:
		for _, r := range pvStrings(t, q, fmt.Sprintf(`SELECT column_name, is_generated, data_type, is_nullable, COALESCE(character_maximum_length::text, ''), COALESCE(datetime_precision::text, '') FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1 /* %d */`, pvSeq), table) {
			columns[r[0]] = pvColumn{Name: r[0], Declared: r[2], Generated: r[1] != "NEVER", NotNull: r[3] == "NO", Length: r[4], Precision: r[5]}
		}

		for _, r := range pvStrings(t, q, fmt.Sprintf(`SELECT a.attname FROM pg_index i JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey) WHERE i.indrelid = ('public.' || quote_ident($1))::regclass AND i.indisprimary /* %d */`, pvSeq), table) {
			primary = append(primary, r[0])
		}
	case providerMySQL:
		for _, r := range pvStrings(t, q, fmt.Sprintf(`SELECT column_name, extra, column_type, is_nullable, COALESCE(CAST(character_maximum_length AS CHAR), ''), COALESCE(CAST(datetime_precision AS CHAR), ''), column_key FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? /* %d */`, pvSeq), table) {
			columns[r[0]] = pvColumn{Name: r[0], Declared: r[2], Generated: strings.Contains(strings.ToUpper(r[1]), "GENERATED"), NotNull: r[3] == "NO", Length: r[4], Precision: r[5]}

			if r[6] == "PRI" {
				primary = append(primary, r[0])
			}
		}
	}

	return columns, primary
}

// pvColumns returns the columns of a table in the order the database reports them, with the type name the driver
// reports and the kind the plan maps it to. Every lookup runs on the given connection.
func pvColumns(t *testing.T, backend string, q pvQuerier, table string) (columns []pvColumn, primary []string) {
	t.Helper()

	catalog, primary := pvCatalog(t, backend, q, table)

	pvSeq++

	rows, err := q.QueryContext(context.Background(), fmt.Sprintf("SELECT * FROM %s LIMIT 0 /* %d */", pvQuote(backend, table), pvSeq))
	require.NoError(t, err, table)

	types, err := rows.ColumnTypes()
	require.NoError(t, err)
	require.NoError(t, rows.Close())

	for _, columnType := range types {
		column := catalog[columnType.Name()]
		column.Name = columnType.Name()
		column.Type = strings.ToUpper(columnType.DatabaseTypeName())

		if i := strings.Index(column.Type, "("); backend == providerSQLite && i >= 0 {
			column.Type = column.Type[:i]
		}

		column.Kind = pvKinds[backend][column.Type]

		columns = append(columns, column)
	}

	return columns, primary
}

func pvForeignKeys(t *testing.T, backend string, p *SQLProvider, tables []string) (keys []pvForeignKey) {
	t.Helper()

	raw := pvRaw(p)

	pvSeq++

	switch backend {
	case providerSQLite:
		for _, table := range tables {
			// id, seq, table, from, to, on_update, on_delete, match.
			for _, r := range pvStrings(t, raw, fmt.Sprintf("PRAGMA foreign_key_list(%s) /* %d */", pvQuote(backend, table), pvSeq)) {
				keys = append(keys, pvForeignKey{table, r[3], r[2], r[4]})
			}
		}
	case providerPostgres:
		for _, r := range pvStrings(t, raw, fmt.Sprintf(`SELECT cl.relname, a.attname, cf.relname, af.attname FROM pg_constraint c JOIN pg_class cl ON cl.oid = c.conrelid JOIN pg_class cf ON cf.oid = c.confrelid JOIN pg_namespace n ON n.oid = cl.relnamespace JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = c.conkey[1] JOIN pg_attribute af ON af.attrelid = c.confrelid AND af.attnum = c.confkey[1] WHERE c.contype = 'f' AND n.nspname = 'public' /* %d */`, pvSeq)) {
			keys = append(keys, pvForeignKey{r[0], r[1], r[2], r[3]})
		}
	case providerMySQL:
		for _, r := range pvStrings(t, raw, fmt.Sprintf(`SELECT table_name, column_name, referenced_table_name, referenced_column_name FROM information_schema.key_column_usage WHERE table_schema = DATABASE() AND referenced_table_name IS NOT NULL /* %d */`, pvSeq)) {
			keys = append(keys, pvForeignKey{r[0], r[1], r[2], r[3]})
		}
	}

	sort.Slice(keys, func(i, j int) bool {
		return keys[i].Table+"."+keys[i].Column < keys[j].Table+"."+keys[j].Column
	})

	return keys
}

func pvIntrospect(t *testing.T, backend string, p *SQLProvider) (s pvSchema) {
	t.Helper()

	s = pvSchema{Tables: map[string][]pvColumn{}, PrimaryKeys: map[string][]string{}}

	var known []string

	known, s.Other = pvTables(t, p)

	for _, table := range known {
		s.Tables[table], s.PrimaryKeys[table] = pvColumns(t, backend, pvRaw(p), table)
	}

	s.ForeignKeys = pvForeignKeys(t, backend, p, known)

	return s
}

func pvNames(columns []pvColumn, generated bool) (names []string) {
	for _, column := range columns {
		if column.Generated == generated {
			names = append(names, column.Name)
		}
	}

	return names
}

// TestPVSchemaFacts migrates each backend one version at a time and checks every figure the plan gives for the schema.
func TestPVSchemaFacts(t *testing.T) {
	ctx := context.Background()

	all := map[string][]pvSchema{}

	for _, backend := range pvBackends {
		p := pvFresh(t, backend, pvDatabase(t, backend, "source"))

		for version := 1; version <= pvLatest; version++ {
			require.NoError(t, p.SchemaMigrate(ctx, true, version), "%s to version %d", backend, version)

			all[backend] = append(all[backend], pvIntrospect(t, backend, p))
		}

		var n int

		for _, table := range []string{"encryption", "migrations"} {
			require.NoError(t, pvRaw(p).QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n))
			require.NotZero(t, n, table)
		}

		for table := range all[backend][pvLatest-1].Tables {
			if table != "encryption" && table != "migrations" {
				require.NoError(t, pvRaw(p).QueryRowContext(ctx, "SELECT COUNT(*) FROM "+pvQuote(backend, table)).Scan(&n))
				require.Zero(t, n, "%s: the migrations wrote rows to %s", backend, table)
			}
		}

		require.NoError(t, p.Close())
	}

	t.Run("EveryVersion", func(t *testing.T) {
		names, bkp := map[string]bool{}, map[string][]int{}

		for _, backend := range pvBackends {
			for i, s := range all[backend] {
				version := i + 1

				position := map[string]int{}

				tables := make([]string, 0, len(s.Tables))

				for table := range s.Tables {
					tables = append(tables, table)
					names[table] = true
				}

				for i, table := range pvOrder(tables) {
					position[table] = i
				}

				for _, other := range s.Other {
					require.True(t, strings.HasPrefix(strings.ToLower(other), "_bkp_"), "%s v%d: unexpected table %s", backend, version, other)

					bkp[backend+" "+other] = append(bkp[backend+" "+other], version)
				}

				for table, columns := range s.Tables {
					for _, column := range columns {
						if !column.Generated {
							require.NotEmpty(t, column.Kind, "%s v%d: %s.%s has the unmapped type %s", backend, version, table, column.Name, column.Type)
						}
					}

					require.Equal(t, pvNames(all[providerSQLite][i].Tables[table], false), pvSorted(pvNames(columns, false), pvNames(all[providerSQLite][i].Tables[table], false)), "%s v%d: the column names of %s differ from SQLite", backend, version, table)
				}

				for _, key := range s.ForeignKeys {
					require.Less(t, position[key.ParentTable], position[key.Table], "%s v%d: %s is loaded before %s which it references", backend, version, key.Table, key.ParentTable)
				}

				require.Len(t, s.ForeignKeys, len(all[providerSQLite][i].ForeignKeys), "%s v%d: number of foreign keys", backend, version)
			}
		}

		require.Len(t, names, 36, "table names ever created")

		for name := range names {
			require.True(t, pvKnownTables[name], name)
		}

		for name, versions := range bkp {
			t.Logf("observed: %s exists at versions %d to %d", name, versions[0], versions[len(versions)-1])
		}
	})

	t.Run("LatestVersion", func(t *testing.T) {
		latest := map[string]pvSchema{}

		for _, backend := range pvBackends {
			latest[backend] = all[backend][pvLatest-1]

			s := latest[backend]

			ordinary, generated, timestamps, whole := 0, []string{}, 0, 0
			types := map[string]int{}

			for table, columns := range s.Tables {
				for _, column := range columns {
					if column.Generated {
						generated = append(generated, table+"."+column.Name)

						continue
					}

					ordinary++
					types[column.Type]++

					if column.Kind == "time" {
						timestamps++

						if column.Precision == "0" {
							whole++
						}
					}
				}

				if _, ok := s.PrimaryKeys[table]; !ok || len(s.PrimaryKeys[table]) == 0 {
					t.Logf("observed: %s has no primary key on %s", table, backend)
				}
			}

			require.Len(t, s.Tables, 34, backend)
			require.Equal(t, 320, ordinary, backend)
			require.Len(t, s.ForeignKeys, 15, backend)
			require.Equal(t, 52, timestamps, backend)

			if backend == providerMySQL {
				require.Equal(t, []string{"user_external_identity_links.issuer_digest"}, generated)
				require.Equal(t, 51, whole, "MySQL timestamp columns which keep whole seconds")
			} else {
				require.Empty(t, generated, backend)
			}

			var without []string

			for table, columns := range s.Tables {
				if !pvContains(pvNames(columns, false), "id") {
					without = append(without, table)
				}
			}

			require.Equal(t, []string{"recovery_codes_lock"}, without, backend)

			for _, key := range s.ForeignKeys {
				require.Contains(t, pvHead, key.ParentTable, "%s: %s.%s", backend, key.Table, key.Column)
			}

			t.Logf("%s: 34 tables, %d columns, %d foreign keys, driver type names %v", backend, ordinary, len(s.ForeignKeys), types)
		}

		var order, nullability, length []string

		for table, columns := range latest[providerSQLite].Tables {
			if !pvSame(pvNames(columns, false), pvNames(latest[providerPostgres].Tables[table], false), pvNames(latest[providerMySQL].Tables[table], false)) {
				order = append(order, table)
			}

			for _, column := range columns {
				postgres, mysql := pvFind(latest[providerPostgres].Tables[table], column.Name), pvFind(latest[providerMySQL].Tables[table], column.Name)

				require.Equal(t, column.Kind, postgres.Kind, "%s.%s", table, column.Name)
				require.Equal(t, column.Kind, mysql.Kind, "%s.%s", table, column.Name)

				if column.NotNull != postgres.NotNull || column.NotNull != mysql.NotNull {
					nullability = append(nullability, fmt.Sprintf("%s.%s (NOT NULL on sqlite=%v postgres=%v mysql=%v)", table, column.Name, column.NotNull, postgres.NotNull, mysql.NotNull))
				}

				if postgres.Length != "" && mysql.Length != "" && postgres.Length != mysql.Length {
					length = append(length, fmt.Sprintf("%s.%s (postgres=%s mysql=%s sqlite=%s)", table, column.Name, postgres.Length, mysql.Length, column.Declared))
				}
			}
		}

		sort.Strings(order)
		sort.Strings(nullability)

		require.Equal(t, []string{"oauth2_blacklisted_jti", "oauth2_consent_session", "oauth2_par_context"}, order, "tables whose column order differs between backends")

		for _, line := range nullability {
			t.Logf("observed: nullability differs for %s", line)
		}

		for _, line := range length {
			t.Logf("observed: length differs for %s", line)
		}

		capped := map[string]int{}

		for _, columns := range latest[providerMySQL].Tables {
			for _, column := range columns {
				if column.Type == "TEXT" || column.Type == "BLOB" {
					capped[column.Declared]++
				}
			}
		}

		t.Logf("observed: MySQL size classes of the TEXT and BLOB columns %v", capped)
	})
}

func pvContains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}

	return false
}

func pvSame(lists ...[]string) bool {
	for _, list := range lists[1:] {
		if strings.Join(list, ",") != strings.Join(lists[0], ",") {
			return false
		}
	}

	return true
}

// pvSorted returns names in the order of reference when both hold the same set, and names unchanged otherwise.
func pvSorted(names, reference []string) []string {
	if len(names) != len(reference) {
		return names
	}

	for _, name := range names {
		if !pvContains(reference, name) {
			return names
		}
	}

	return reference
}

func pvFind(columns []pvColumn, name string) pvColumn {
	for _, column := range columns {
		if column.Name == name {
			return column
		}
	}

	return pvColumn{}
}

// TestPVDriverBehaviors records the behaviors of the engines and drivers which the rules of the plan exist for.
func TestPVDriverBehaviors(t *testing.T) {
	ctx := context.Background()

	for _, backend := range pvBackends {
		p := pvFresh(t, backend, pvDatabase(t, backend, "source"))

		require.NoError(t, p.SchemaMigrate(ctx, true, SchemaLatest))

		raw := pvRaw(p)

		if backend == providerSQLite {
			for _, pragma := range []string{"foreign_keys", "journal_mode", "busy_timeout"} {
				t.Logf("observed: sqlite PRAGMA %s = %s", pragma, pvStrings(t, raw, "PRAGMA "+pragma)[0][0])
			}
		}

		tx, err := raw.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		require.NoError(t, err, "%s must accept the transaction options of the backup", backend)

		_, err = tx.ExecContext(ctx, "INSERT INTO user_preferences (username, second_factor_method) VALUES ('read-only', 'totp')")
		t.Logf("observed: %s write inside the read only transaction: %v", backend, err)

		_ = tx.Rollback()

		_, err = raw.ExecContext(ctx, p.db.Rebind("INSERT INTO oauth2_consent_preconfiguration (client_id, subject, created_at, scopes, audience, revoked) VALUES ('c', ?, ?, 'openid', '', FALSE)"), "00000000-0000-4000-8000-000000000000", time.Now())
		t.Logf("observed: %s insert of a row which breaks a foreign key: %v", backend, err)

		if backend != providerSQLite {
			require.Error(t, err)
		}

		_, err = raw.ExecContext(ctx, p.db.Rebind("INSERT INTO totp_history (created_at, username, step) VALUES (?, 'pad', 'abc')"), time.Now())
		require.NoError(t, err)

		var step string

		require.NoError(t, raw.QueryRowContext(ctx, "SELECT step FROM totp_history WHERE username = 'pad'").Scan(&step))
		t.Logf("observed: %s returns the CHAR(64) value 'abc' with a length of %d", backend, len(step))

		moment := time.Date(2026, 12, 26, 9, 0, 0, 987654321, time.UTC)

		_, err = raw.ExecContext(ctx, p.db.Rebind("INSERT INTO authentication_logs (time, successful, banned, username, auth_type, remote_ip, request_uri, request_method) VALUES (?, TRUE, FALSE, 'precision', '1FA', '127.0.0.1', '/', 'GET')"), moment)
		require.NoError(t, err)

		values := make([]any, 4)

		require.NoError(t, raw.QueryRowContext(ctx, "SELECT id, time, successful, username FROM authentication_logs WHERE username = 'precision'").Scan(&values[0], &values[1], &values[2], &values[3]))
		t.Logf("observed: %s scans int as %T, time as %T (%s), bool as %T, text as %T", backend, values[0], values[1], values[1].(time.Time).UTC().Format("15:04:05.000000000"), values[2], values[3])

		_, err = raw.ExecContext(ctx, "INSERT INTO user_preferences (id, username, second_factor_method) VALUES (5000, 'explicit', 'totp')")
		require.NoError(t, err)
		_, err = raw.ExecContext(ctx, "INSERT INTO user_preferences (username, second_factor_method) VALUES ('automatic', 'totp')")
		require.NoError(t, err)

		var id int64

		require.NoError(t, raw.QueryRowContext(ctx, "SELECT id FROM user_preferences WHERE username = 'automatic'").Scan(&id))
		t.Logf("observed: %s issues id %d after an explicit id of 5000", backend, id)

		require.NoError(t, p.Close())
	}
}
