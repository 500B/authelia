// SPDX-FileCopyrightText: 2027 Authelia
//
// SPDX-License-Identifier: Apache-2.0

//go:build planverify

package storage

// The copy rules of the plan, written again from its text and independently of the prototype it describes, and the
// runs which move a populated database between backends. See zz_planverify_test.go for how to run them.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/authelia/authelia/v4/internal/model"
)

type pvDump struct {
	Backend string
	Version int
	Order   []string
	Columns map[string][]pvColumn
	Rows    map[string][][]any
	Bytes   int
}

// pvCanonical turns what a driver returned into the value the kind of the column calls for.
func pvCanonical(backend string, column pvColumn, value any) (any, error) {
	if value == nil {
		return nil, nil
	}

	switch column.Kind {
	case "int":
		switch v := value.(type) {
		case int64:
			return v, nil
		case uint64:
			return int64(v), nil
		case []byte:
			return strconv.ParseInt(string(v), 10, 64)
		}
	case "bool":
		switch v := value.(type) {
		case bool:
			return v, nil
		case int64:
			return v != 0, nil
		case []byte:
			return string(v) != "0", nil
		}
	case "text":
		var text string

		switch v := value.(type) {
		case string:
			text = v
		case []byte:
			text = string(v)
		default:
			return nil, fmt.Errorf("text column returned %T", value)
		}

		// PostgreSQL pads CHAR(n) values to their length.
		if backend == providerPostgres && column.Type == "BPCHAR" {
			text = strings.TrimRight(text, " ")
		}

		return text, nil
	case "bytes":
		switch v := value.(type) {
		case []byte:
			return append([]byte{}, v...), nil
		case string:
			return []byte(v), nil
		}
	case "time":
		if v, ok := value.(time.Time); ok {
			return v.UTC(), nil
		}
	}

	return nil, fmt.Errorf("%s column returned %T", column.Kind, value)
}

// pvRoundTrip encodes a row as the JSON array of the plan and decodes it again.
func pvRoundTrip(columns []pvColumn, row []any) (out []any, size int, err error) {
	encoded := make([]any, len(row))

	for i, value := range row {
		switch v := value.(type) {
		case nil, int64, bool:
			encoded[i] = v
		case string:
			if utf8.ValidString(v) {
				encoded[i] = v
			} else {
				encoded[i] = map[string]string{"base64": base64.StdEncoding.EncodeToString([]byte(v))}
			}
		case []byte:
			encoded[i] = base64.StdEncoding.EncodeToString(v)
		case time.Time:
			encoded[i] = v.Format(time.RFC3339Nano)
		default:
			return nil, 0, fmt.Errorf("cannot encode %T", value)
		}
	}

	buffer := &bytes.Buffer{}

	encoder := json.NewEncoder(buffer)
	encoder.SetEscapeHTML(false)

	if err = encoder.Encode(encoded); err != nil {
		return nil, 0, err
	}

	size = buffer.Len()

	decoder := json.NewDecoder(buffer)
	decoder.UseNumber()

	var decoded []any

	if err = decoder.Decode(&decoded); err != nil {
		return nil, 0, err
	}

	if len(decoded) != len(columns) {
		return nil, 0, fmt.Errorf("decoded %d values for %d columns", len(decoded), len(columns))
	}

	out = make([]any, len(decoded))

	for i, value := range decoded {
		if value == nil {
			continue
		}

		switch columns[i].Kind {
		case "int":
			if out[i], err = value.(json.Number).Int64(); err != nil {
				return nil, 0, err
			}
		case "bool":
			out[i] = value.(bool)
		case "text":
			switch v := value.(type) {
			case string:
				out[i] = v
			case map[string]any:
				var raw []byte

				if raw, err = base64.StdEncoding.DecodeString(v["base64"].(string)); err != nil {
					return nil, 0, err
				}

				out[i] = string(raw)
			}
		case "bytes":
			if out[i], err = base64.StdEncoding.DecodeString(value.(string)); err != nil {
				return nil, 0, err
			}
		case "time":
			var moment time.Time

			if moment, err = time.Parse(time.RFC3339Nano, value.(string)); err != nil {
				return nil, 0, err
			}

			out[i] = moment.UTC()
		}
	}

	return out, size, nil
}

// pvExport follows the backup procedure of the plan, with the rows round tripped through JSON in memory.
func pvExport(t *testing.T, backend string, p *SQLProvider) (dump pvDump) {
	t.Helper()

	ctx := context.Background()

	version, err := p.SchemaVersion(ctx)
	require.NoError(t, err)

	dump = pvDump{Backend: backend, Version: version, Columns: map[string][]pvColumn{}, Rows: map[string][][]any{}}

	known, _ := pvTables(t, p)

	dump.Order = pvOrder(known)

	tx, err := pvRaw(p).BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	require.NoError(t, err)

	defer tx.Rollback() //nolint:errcheck

	for _, table := range dump.Order {
		all, _ := pvColumns(t, backend, tx, table)

		var (
			columns []pvColumn
			names   []string
		)

		order := ""

		for _, column := range all {
			if column.Generated {
				continue
			}

			require.NotEmpty(t, column.Kind, "%s.%s has the unmapped type %s", table, column.Name, column.Type)

			columns = append(columns, column)
			names = append(names, pvQuote(backend, column.Name))

			if column.Name == "id" {
				order = pvQuote(backend, "id")
			}
		}

		if order == "" {
			order = pvQuote(backend, "username")
		}

		dump.Columns[table] = columns

		rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s ORDER BY %s", strings.Join(names, ", "), pvQuote(backend, table), order))
		require.NoError(t, err, table)

		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))

			for i := range values {
				pointers[i] = &values[i]
			}

			require.NoError(t, rows.Scan(pointers...))

			row := make([]any, len(columns))

			for i, value := range values {
				row[i], err = pvCanonical(backend, columns[i], value)
				require.NoError(t, err, "%s.%s", table, columns[i].Name)
			}

			decoded, size, err := pvRoundTrip(columns, row)
			require.NoError(t, err, table)

			dump.Bytes += size
			dump.Rows[table] = append(dump.Rows[table], decoded)
		}

		require.NoError(t, rows.Err())
		require.NoError(t, rows.Close())
	}

	return dump
}

// pvLoad follows restore steps 5 and 6 of the plan. It returns an error instead of failing the test so that a caller
// can observe a load which is expected to fail.
func pvLoad(t *testing.T, backend string, p *SQLProvider, dump pvDump) (err error) {
	t.Helper()

	ctx := context.Background()

	if err = p.SchemaMigrate(ctx, true, dump.Version); err != nil {
		return fmt.Errorf("create the schema at version %d: %w", dump.Version, err)
	}

	tx, err := pvRaw(p).BeginTx(ctx, nil)
	if err != nil {
		return err
	}

	defer tx.Rollback() //nolint:errcheck

	for _, table := range []string{"encryption", "migrations"} {
		if _, err = tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
	}

	for _, table := range dump.Order {
		// Every lookup runs on the connection of the transaction. On SQLite any other connection would wait for the
		// lock this transaction holds and then fail.
		target, _ := pvColumns(t, backend, tx, table)

		names, marks := []string{}, []string{}

		for _, column := range dump.Columns[table] {
			if found := pvFind(target, column.Name); found.Name == "" || found.Generated {
				return fmt.Errorf("the target has no column %s.%s", table, column.Name)
			}

			names = append(names, pvQuote(backend, column.Name))
			marks = append(marks, "?")
		}

		query := p.db.Rebind(fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", pvQuote(backend, table), strings.Join(names, ", "), strings.Join(marks, ", ")))

		for n, row := range dump.Rows[table] {
			if _, err = tx.ExecContext(ctx, query, row...); err != nil {
				return fmt.Errorf("insert row %d of %s: %w", n, table, err)
			}
		}

		if backend == providerPostgres && pvFind(target, "id").Name != "" {
			quoted := pvQuote(backend, table)

			if _, err = tx.ExecContext(ctx, fmt.Sprintf(`SELECT setval(pg_get_serial_sequence('public.%s', 'id'), COALESCE((SELECT MAX(id) FROM %s), 1), (SELECT MAX(id) IS NOT NULL FROM %s))`, table, quoted, quoted)); err != nil {
				return fmt.Errorf("advance the sequence of %s: %w", table, err)
			}
		}
	}

	return tx.Commit()
}

// pvRestore follows restore steps 4 to 7 of the plan.
func pvRestore(t *testing.T, backend string, p *SQLProvider, dump pvDump) (err error) {
	t.Helper()

	ctx := context.Background()

	known, other := pvTables(t, p)
	if len(known) != 0 || len(other) != 0 {
		return fmt.Errorf("the target is not empty: %v %v", known, other)
	}

	if err = pvLoad(t, backend, p, dump); err != nil {
		return err
	}

	if dump.Version < pvLatest {
		if err = p.SchemaMigrate(ctx, true, SchemaLatest); err != nil {
			return fmt.Errorf("upgrade from version %d: %w", dump.Version, err)
		}
	}

	return nil
}

func pvPrecision(a, b string) time.Duration {
	switch {
	case a == providerMySQL || b == providerMySQL:
		return time.Second
	case a == providerPostgres || b == providerPostgres:
		return time.Microsecond
	default:
		return time.Nanosecond
	}
}

// pvCompare requires two dumps to hold the same rows, with times equal at the coarser precision of the two backends.
func pvCompare(t *testing.T, a, b pvDump) (rows, populated int) {
	t.Helper()

	require.Equal(t, a.Order, b.Order)

	precision := pvPrecision(a.Backend, b.Backend)

	for _, table := range a.Order {
		require.Len(t, b.Rows[table], len(a.Rows[table]), table)

		if len(a.Rows[table]) != 0 {
			populated++
		}

		index := map[string]int{}

		for i, column := range b.Columns[table] {
			index[column.Name] = i
		}

		for r, row := range a.Rows[table] {
			rows++

			for i, column := range a.Columns[table] {
				left, right := row[i], b.Rows[table][r][index[column.Name]]

				if moment, ok := left.(time.Time); ok {
					other, ok := right.(time.Time)
					require.True(t, ok, "%s.%s row %d", table, column.Name, r)

					difference := moment.Sub(other)
					if difference < 0 {
						difference = -difference
					}

					require.Less(t, difference, precision, "%s.%s row %d: %s and %s", table, column.Name, r, moment, other)

					continue
				}

				require.Equal(t, left, right, "%s.%s row %d", table, column.Name, r)
			}
		}
	}

	return rows, populated
}

const (
	pvRecoveryCode  = "ABCDE-FGHIJ-KLMNO-PQRST"
	pvChallenge     = "b6a1b0a4-0c5c-4f5e-9d5c-0e6f8f1c2a11"
	pvSubject       = "e79b6494-8852-4439-860c-159f2cba83dc"
	pvSessionIssuer = "3f0c1d7a9b2e4f60815a6c7d8e9fa0b1c2d3e4f5061728394a5b6c7d8e9f0a1b"
	pvSessionID     = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
)

var (
	pvSessionTypes = []OAuth2SessionType{OAuth2SessionTypeAccessToken, OAuth2SessionTypeAuthorizeCode, OAuth2SessionTypeOpenIDConnect, OAuth2SessionTypePKCEChallenge, OAuth2SessionTypeRefreshToken}
	pvLarge        = bytes.Repeat([]byte{0x00, 0xff, 0x10, 0x80}, 400_000)
)

// pvSeed populates a database through the save methods of the provider and returns the signature of the one-time
// code, which is the only value a later check cannot derive.
func pvSeed(t *testing.T, p *SQLProvider) (signature string) {
	t.Helper()

	ctx := context.Background()
	raw := pvRaw(p)
	now := time.Date(2026, 12, 26, 9, 0, 0, 123456789, time.UTC)
	subject, challenge := uuid.MustParse(pvSubject), uuid.MustParse(pvChallenge)
	scopes := model.StringSlicePipeDelimited{"openid"}

	require.NoError(t, p.SaveUserOpaqueIdentifier(ctx, model.UserOpaqueIdentifier{Service: "openid", Username: "john", Identifier: subject}))

	// The empty signature is padded by PostgreSQL, which is what the trimming rule exists for.
	preconfiguration, err := p.SaveOAuth2ConsentPreConfiguration(ctx, model.OAuth2ConsentPreConfig{ClientID: "test-client", Subject: subject, CreatedAt: now, Scopes: scopes, Audience: model.StringSlicePipeDelimited{}, SignatureClaims: sql.NullString{Valid: true}})
	require.NoError(t, err)

	// A second one which is deleted again, so the highest id is not the position of the sequence.
	_, err = p.SaveOAuth2ConsentPreConfiguration(ctx, model.OAuth2ConsentPreConfig{ClientID: "deleted", Subject: subject, CreatedAt: now, Scopes: scopes, Audience: model.StringSlicePipeDelimited{}})
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, "DELETE FROM oauth2_consent_preconfiguration WHERE client_id = 'deleted'")
	require.NoError(t, err)

	require.NoError(t, p.SaveOAuth2ConsentSession(ctx, &model.OAuth2ConsentSession{ChallengeID: challenge, ClientID: "test-client", Subject: uuid.NullUUID{UUID: subject, Valid: true}, RequestedAt: now, ExpiresAt: now.Add(time.Hour), RequestedScopes: scopes}))

	_, err = raw.ExecContext(ctx, p.db.Rebind("UPDATE oauth2_consent_session SET preconfiguration = ? WHERE challenge_id = ?"), preconfiguration, challenge.String())
	require.NoError(t, err)

	for i, sessionType := range pvSessionTypes {
		require.NoError(t, p.SaveOAuth2Session(ctx, sessionType, model.OAuth2Session{
			ChallengeID: uuid.NullUUID{UUID: challenge, Valid: true}, RequestID: fmt.Sprintf("req-%d", i), ClientID: "test-client",
			Signature: fmt.Sprintf("sig-%d", i), Subject: sql.NullString{Valid: true, String: subject.String()}, RequestedAt: now,
			Active: true, RequestedScopes: scopes, GrantedScopes: scopes, Session: []byte(fmt.Sprintf(`{"kind":%d}`, i)),
		}), sessionType.String())
	}

	// A device code session starts without a challenge or a subject, which is the row the older schemas disagree on.
	require.NoError(t, p.SaveOAuth2DeviceCodeSession(ctx, &model.OAuth2DeviceCodeSession{Signature: "dev-sig", RequestID: "dev-req", ClientID: "test-client", UserCodeSignature: "user-code", Active: true, RequestedScopes: scopes, GrantedScopes: scopes, Session: []byte(`{"device":"code"}`), RequestedAt: now}))
	require.NoError(t, p.SaveOAuth2PushedAuthorizationSession(ctx, model.OAuth2PushedAuthorizationSession{Signature: "par-sig", RequestID: "par-req", ClientID: "test-client", RequestedAt: now, Session: []byte(`{"par":"session"}`)}))

	require.NoError(t, p.SaveTOTPConfiguration(ctx, model.TOTPConfiguration{CreatedAt: now, Username: "john", Issuer: "Authelia", Algorithm: "SHA1", Digits: 6, Period: 30, Secret: []byte("JBSWY3DPEHPK3PXP")}))
	require.NoError(t, p.SaveTOTPHistory(ctx, "john", 59000000))
	require.NoError(t, p.SaveWebAuthnCredential(ctx, model.WebAuthnCredential{CreatedAt: now, RPID: "example.com", Username: "john", Description: "my-key", KID: model.NewBase64([]byte("kid-1")), AttestationType: "none", Attachment: "cross-platform", PublicKey: []byte("fake-public-key"), Attestation: []byte("fake-attestation")}))

	signature, err = p.SaveOneTimeCode(ctx, model.OneTimeCode{PublicID: uuid.MustParse("0d7b2a3e-6b1f-4c57-9d53-1f7d0a4b8e21"), IssuedAt: now, IssuedIP: model.NewIP(net.ParseIP("127.0.0.1")), ExpiresAt: now.Add(time.Hour), Username: "john", Intent: "reset_password", Code: []byte("123456")})
	require.NoError(t, err)

	require.NoError(t, p.SaveCachedData(ctx, model.CachedData{Name: "cache-key", Value: []byte("cache-value"), Encrypted: true}))
	require.NoError(t, p.SaveCachedData(ctx, model.CachedData{Name: "large", Value: pvLarge, Encrypted: true}))
	require.NoError(t, p.SaveRecoveryCode(ctx, &model.RecoveryCode{Username: "john", Plaintext: pvRecoveryCode, CreatedAt: now}))
	require.NoError(t, p.SaveExternalIdentityLink(ctx, model.ExternalIdentityLink{CreatedAt: now, Type: "oidc", Provider: "corp", Issuer: "https://issuer.example.com", Subject: "remote-subject", Username: "john"}))
	require.NoError(t, p.SavePreferred2FAMethod(ctx, "john", "totp"))
	require.NoError(t, p.SavePreferredDuoDevice(ctx, model.DuoDevice{Username: "john", Device: "device", Method: "push"}))
	require.NoError(t, p.CreateNewUserMetadata(ctx, "john"))

	// The session table has the only 64-bit id. Its data is sealed by the session package, so any bytes do here.
	require.NoError(t, p.SessionSave(ctx, pvSessionIssuer, pvSessionID, "6f1c0d7e-3a52-4c1b-8f0a-2b9d5e7c4a10", "john", 24*time.Hour, []byte("sealed-session-data")))

	for i := 0; i < 5; i++ {
		require.NoError(t, p.AppendAuthenticationLog(ctx, model.AuthenticationAttempt{Time: now.Add(time.Duration(i) * 1500 * time.Millisecond), Successful: i%2 == 0, Username: "john", Type: "1FA", RemoteIP: model.NewNullIP(net.ParseIP("127.0.0.1")), RequestURI: "https://example.com/?q=ünïcödé&n=" + strconv.Itoa(i), RequestMethod: "GET"}))
	}

	// An empty string next to a NULL.
	_, err = raw.ExecContext(ctx, p.db.Rebind("INSERT INTO authentication_logs (time, successful, banned, username, auth_type, remote_ip, request_uri, request_method) VALUES (?, FALSE, FALSE, 'nulls', '1FA', NULL, '', '')"), now)
	require.NoError(t, err)

	return signature
}

// pvCheck opens the database as a new process would and checks it through the provider. The depth says how much of
// the seeded data the schema version the database came from could hold.
func pvCheck(t *testing.T, backend, database, signature string, from int) (err error) {
	t.Helper()

	ctx := context.Background()

	p := pvOpen(t, backend, database)

	defer p.Close()

	if err = p.StartupCheck(); err != nil {
		return fmt.Errorf("startup check: %w", err)
	}

	result, err := p.SchemaEncryptionCheckKey(ctx, true)
	if err != nil {
		return fmt.Errorf("encryption check: %w", err)
	}

	if !result.Success() {
		return fmt.Errorf("encryption check: %+v", result)
	}

	totp, err := p.LoadTOTPConfiguration(ctx, "john")
	if err != nil || string(totp.Secret) != "JBSWY3DPEHPK3PXP" {
		return fmt.Errorf("totp secret: %v", err)
	}

	// The down migration to versions 4 and 5 discards the OAuth 2.0 sessions itself, and version 12 is the first to
	// hold WebAuthn credentials in their present table.
	if from >= 6 {
		for i, sessionType := range pvSessionTypes {
			session, err := p.LoadOAuth2Session(ctx, sessionType, fmt.Sprintf("sig-%d", i))
			if err != nil || string(session.Session) != fmt.Sprintf(`{"kind":%d}`, i) {
				return fmt.Errorf("%s session: %v", sessionType, err)
			}
		}
	}

	if from >= 12 {
		credentials, err := p.LoadWebAuthnCredentialsByUsername(ctx, "example.com", "john")
		if err != nil || len(credentials) != 1 || string(credentials[0].PublicKey) != "fake-public-key" {
			return fmt.Errorf("webauthn credential: %v", err)
		}
	}

	if from < pvLatest {
		return nil
	}

	if par, err := p.LoadOAuth2PushedAuthorizationSession(ctx, "par-sig"); err != nil || string(par.Session) != `{"par":"session"}` {
		return fmt.Errorf("pushed authorization request: %v", err)
	}

	if device, err := p.LoadOAuth2DeviceCodeSession(ctx, "dev-sig"); err != nil || string(device.Session) != `{"device":"code"}` {
		return fmt.Errorf("device code session: %v", err)
	}

	if cached, err := p.LoadCachedData(ctx, "large"); err != nil || !bytes.Equal(cached.Value, pvLarge) {
		return fmt.Errorf("large cached value: %v", err)
	}

	if code, err := p.LoadOneTimeCodeBySignature(ctx, signature); err != nil || string(code.Code) != "123456" {
		return fmt.Errorf("one-time code: %v", err)
	}

	if code, err := p.LoadRecoveryCode(ctx, "john", pvRecoveryCode); err != nil || code == nil {
		return fmt.Errorf("recovery code by its plaintext: %v", err)
	}

	if exists, err := p.ExistsTOTPHistory(ctx, "john", 59000000); err != nil || !exists {
		return fmt.Errorf("totp history: %v", err)
	}

	if links, err := p.LoadExternalIdentityLinksByUsername(ctx, "john"); err != nil || len(links) != 1 || !links[0].SignatureValid {
		return fmt.Errorf("external identity link signature: %v", err)
	}

	if identifier, err := p.LoadUserOpaqueIdentifierBySignature(ctx, "openid", "", "john"); err != nil || identifier.Identifier.String() != pvSubject {
		return fmt.Errorf("opaque identifier: %v", err)
	}

	if record, err := p.SessionGet(ctx, pvSessionIssuer, pvSessionID); err != nil || record == nil || string(record.GetSessionData()) != "sealed-session-data" {
		return fmt.Errorf("session by its signature: %v", err)
	}

	// New rows must not collide with the restored identifiers.
	if err = p.SavePreferred2FAMethod(ctx, "alice", "totp"); err != nil {
		return fmt.Errorf("new row: %w", err)
	}

	if err = p.AppendAuthenticationLog(ctx, model.AuthenticationAttempt{Time: time.Now(), Successful: true, Username: "alice", Type: "1FA", RemoteIP: model.NewNullIP(net.ParseIP("127.0.0.1")), RequestURI: "/", RequestMethod: "GET"}); err != nil {
		return fmt.Errorf("new row: %w", err)
	}

	id, err := p.SaveOAuth2ConsentPreConfiguration(ctx, model.OAuth2ConsentPreConfig{ClientID: "after", Subject: uuid.MustParse(pvSubject), CreatedAt: time.Now(), Scopes: model.StringSlicePipeDelimited{"openid"}, Audience: model.StringSlicePipeDelimited{}})
	if err != nil {
		return fmt.Errorf("new row: %w", err)
	}

	// The source issued ids 1 and 2 and deleted 2, so it would issue 3 next.
	t.Logf("observed: %s issues consent pre-configuration id %d after the restore, where the source would issue 3", backend, id)

	return nil
}

// TestPVCopyMatrix moves a populated database at the latest version between all nine pairs of backends.
func TestPVCopyMatrix(t *testing.T) {
	for _, source := range pvBackends {
		for _, target := range pvBackends {
			sourceDB, targetDB := pvDatabase(t, source, "source"), pvDatabase(t, target, "target")

			sp := pvFresh(t, source, sourceDB)

			require.NoError(t, sp.StartupCheck())

			signature := pvSeed(t, sp)
			dump := pvExport(t, source, sp)

			tp := pvFresh(t, target, targetDB)

			require.NoError(t, pvRestore(t, target, tp, dump), "%s to %s", source, target)

			rows, populated := pvCompare(t, dump, pvExport(t, target, tp))

			require.NoError(t, sp.Close())
			require.NoError(t, tp.Close())
			require.NoError(t, pvCheck(t, target, targetDB, signature, pvLatest), "%s to %s", source, target)

			t.Logf("%s to %s: %d rows in %d of %d tables equal at a precision of %s, %d bytes of JSON", source, target, rows, populated, len(dump.Order), pvPrecision(source, target), dump.Bytes)
		}
	}
}

// TestPVOldVersions seeds a database at the latest version, migrates it down to every older version, restores it into
// a different backend created at that version, upgrades it, and checks it. It requires what the plan relies on, that
// versions 24 and 33 work for every pair, and logs where other versions do not.
func TestPVOldVersions(t *testing.T) {
	ctx := context.Background()

	pairs := [][2]string{{providerSQLite, providerPostgres}, {providerSQLite, providerMySQL}, {providerPostgres, providerSQLite}, {providerPostgres, providerMySQL}, {providerMySQL, providerSQLite}, {providerMySQL, providerPostgres}}

	passed, total := 0, 0
	failures := map[string][]string{}

	for _, pair := range pairs {
		source, target := pair[0], pair[1]

		var good []int

		for version := pvLatest - 1; version >= 1; version-- {
			total++

			outcome := func() error {
				sourceDB, targetDB := pvDatabase(t, source, "source"), pvDatabase(t, target, "target")

				sp := pvFresh(t, source, sourceDB)

				defer sp.Close()

				require.NoError(t, sp.StartupCheck())

				signature := pvSeed(t, sp)

				if err := sp.SchemaMigrate(ctx, false, version); err != nil {
					return errors.New("the source could not be migrated down: " + pvCause(err))
				}

				dump := pvExport(t, source, sp)

				tp := pvFresh(t, target, targetDB)

				defer tp.Close()

				if err := pvRestore(t, target, tp, dump); err != nil {
					return errors.New("the restore failed: " + pvCause(err))
				}

				if err := pvCheck(t, target, targetDB, signature, version); err != nil {
					return errors.New("the restored database failed a check: " + pvCause(err))
				}

				return nil
			}()

			if outcome == nil {
				passed++

				good = append(good, version)

				continue
			}

			failures[outcome.Error()] = append(failures[outcome.Error()], fmt.Sprintf("%s to %s v%d", source, target, version))
		}

		sort.Ints(good)

		t.Logf("%s to %s restored and upgraded correctly from %d versions: %v", source, target, len(good), good)

		require.Contains(t, good, 24, "%s to %s", source, target)
		require.Contains(t, good, 33, "%s to %s", source, target)
	}

	t.Logf("%d of %d cases passed", passed, total)

	for cause, cases := range failures {
		t.Logf("observed: %d cases, %s: %s", len(cases), cause, strings.Join(cases, ", "))
	}
}

// pvCause shortens an error to the part which names its cause.
func pvCause(err error) string {
	cause := err.Error()

	for _, marker := range []string{"ERROR: ", "Error 1"} {
		if i := strings.LastIndex(cause, marker); i >= 0 {
			cause = cause[i:]
		}
	}

	for _, cut := range []string{" (`", " at row"} {
		if i := strings.Index(cause, cut); i >= 0 {
			cause = cause[:i]
		}
	}

	if len(cause) > 160 {
		cause = cause[:160]
	}

	return cause
}
