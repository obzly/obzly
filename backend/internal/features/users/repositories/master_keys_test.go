package users_repositories

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"

	"obzly/internal/config"
	"obzly/internal/storage"
)

type testKeyEnv struct {
	value string
	file  string
}

var testEncryptedColumns = []EncryptedColumn{
	{Table: "vault_items", Key: "id", Column: "secret_encrypted"},
	{Table: "vault_settings", Key: "id", Column: "password_encrypted"},
}

// An upgraded install keeps reading what the old code wrote, and keeps
// writing the old format, so replicas not yet upgraded read new values too.
func Test_MasterKeys_ExistingInstall_KeepsOldValuesAndSessions(t *testing.T) {
	store, db, _ := newTestKeyStore(t)
	legacy := insertLegacySecret(t, db)
	oldValue := oldEncrypt(t, legacy, "hooks.example.com/token")
	oldSession := signToken(t, []byte(legacy), "", sessionClaims())

	plaintext, err := store.decrypt(oldValue)
	require.NoError(t, err)
	assert.Equal(t, "hooks.example.com/token", plaintext)

	written, err := store.encrypt("smtp-password")
	require.NoError(t, err)
	assert.False(t, strings.HasPrefix(written, ciphertextPrefix))
	assert.Equal(t, "smtp-password", oldDecrypt(t, legacy, written), "a not-yet-upgraded replica reads it")

	kid, key, err := store.jwtSigningKey(JWTPurposeSession)
	require.NoError(t, err)
	assert.Empty(t, kid)
	assert.Equal(t, []byte(legacy), key, "sessions are signed as before")
	assert.NoError(t, verifyToken(store, JWTPurposeSession, oldSession))

	macKeys, err := store.macKeys(MACPurposeSSOState)
	require.NoError(t, err)
	oldMACKey := sha256.Sum256([]byte(legacy))
	assert.Equal(t, oldMACKey[:], macKeys[0])

	var rows []struct {
		KeyID  string
		Legacy bool
		Active bool
	}
	require.NoError(t, db.Raw("SELECT key_id, legacy, active FROM master_keys").Scan(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, masterKeyID([]byte(legacy)), rows[0].KeyID)
	assert.True(t, rows[0].Legacy)
	assert.True(t, rows[0].Active)
}

// Startup work that runs before the migration adding master_keys still
// reads and writes with the existing secret.
func Test_MasterKeys_BeforeTheMigration_UseTheExistingSecret(t *testing.T) {
	store, db, _ := newTestKeyStore(t)
	legacy := insertLegacySecret(t, db)
	require.NoError(t, db.Exec("DROP TABLE master_keys").Error)

	plaintext, err := store.decrypt(oldEncrypt(t, legacy, "client-secret"))
	require.NoError(t, err)
	assert.Equal(t, "client-secret", plaintext)
	written, err := store.encrypt("x")
	require.NoError(t, err)
	assert.Equal(t, "x", oldDecrypt(t, legacy, written))
}

func Test_MasterKeys_FreshInstall_NamesTheKeyOnValuesAndTokens(t *testing.T) {
	store, db, _ := newTestKeyStore(t)

	written, err := store.encrypt("client-secret")
	require.NoError(t, err)
	ring, err := store.current()
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(written, ciphertextPrefix+ring.active.id+":"))
	plaintext, err := store.decrypt(written)
	require.NoError(t, err)
	assert.Equal(t, "client-secret", plaintext)

	session := signWithStore(t, store, JWTPurposeSession)
	assert.Equal(t, ring.active.id, tokenKID(t, session))
	assert.NoError(t, verifyToken(store, JWTPurposeSession, session))
	assert.Error(t, verifyToken(store, JWTPurposeMFAChallenge, session), "each purpose has its own key")
	assert.Equal(t, int64(0), countRows(t, db, "secret_keys"))
}

func Test_RotateMasterKey_ReencryptsValuesAndKeepsOldSessionsValid(t *testing.T) {
	store, db, _ := newTestKeyStore(t)
	legacy := insertLegacySecret(t, db)
	values := insertVaultItems(t, store, db, "contoso-a", "contoso-b", "contoso-c")
	insertVaultSetting(t, store, db, "fabrikam-smtp")
	require.NoError(t, db.Exec("INSERT INTO vault_items (secret_encrypted) VALUES ('')").Error)
	legacySession := signWithStore(t, store, JWTPurposeSession)
	legacyChallenge := signWithStore(t, store, JWTPurposeMFAChallenge)
	stateMAC := macWith(t, store, "payload")

	report, err := store.rotate(0, io.Discard)
	require.NoError(t, err)
	assert.False(t, report.Resumed)
	assert.Equal(t, 4, report.Reencrypted)
	assert.Zero(t, report.Failed)
	assert.Zero(t, report.Remaining)
	assert.NotEqual(t, masterKeyID([]byte(legacy)), report.ActiveKeyID)
	assertVaultUnder(t, store, db, report.ActiveKeyID, values)
	assert.Equal(t, int64(1), countWhere(t, db, "vault_items", "secret_encrypted = ''"), "empty values stay empty")

	assert.NoError(t, verifyToken(store, JWTPurposeSession, legacySession), "old sessions work until expiry")
	assert.NoError(t, verifyToken(store, JWTPurposeMFAChallenge, legacyChallenge))
	assert.True(t, macVerifies(t, store, "payload", stateMAC))
	firstRotationSession := signWithStore(t, store, JWTPurposeSession)
	assert.Equal(t, report.ActiveKeyID, tokenKID(t, firstRotationSession))

	second, err := store.rotate(0, io.Discard)
	require.NoError(t, err)
	assert.NotEqual(t, report.ActiveKeyID, second.ActiveKeyID)
	assertVaultUnder(t, store, db, second.ActiveKeyID, values)
	assert.NoError(t, verifyToken(store, JWTPurposeSession, firstRotationSession))
	assert.NoError(t, verifyToken(store, JWTPurposeSession, legacySession))

	status, err := store.status()
	require.NoError(t, err)
	require.Len(t, status.Keys, 3)
	assert.True(t, status.Keys[0].Active)
	assert.Equal(t, second.ActiveKeyID, status.Keys[0].ID)
	assert.Equal(t, int64(4), status.Keys[0].StoredValues)
	assert.Zero(t, status.PendingValues)
}

// A rotation stopped after activating the key (or halfway through) is
// finished by the next run, which adds no further key.
func Test_RotateMasterKey_AfterInterruption_FinishesTheSameRotation(t *testing.T) {
	store, db, _ := newTestKeyStore(t)
	insertLegacySecret(t, db)
	values := insertVaultItems(t, store, db, "a", "b", "c", "d", "e")
	ring, err := store.reload()
	require.NoError(t, err)
	require.NoError(t, store.activateNext(ring))
	ring, err = store.reload()
	require.NoError(t, err)
	var firstID uuid.UUID
	for id := range values {
		firstID = id
		break
	}
	moved, err := encryptWith(ring.active, values[firstID])
	require.NoError(t, err)
	require.NoError(t, db.Exec("UPDATE vault_items SET secret_encrypted = ? WHERE id = ?", moved, firstID).Error)

	report, err := store.rotate(0, io.Discard)
	require.NoError(t, err)
	assert.True(t, report.Resumed)
	assert.Equal(t, ring.active.id, report.ActiveKeyID)
	assert.Equal(t, 4, report.Reencrypted)
	assert.Zero(t, report.Remaining)
	assertVaultUnder(t, store, db, report.ActiveKeyID, values)
	assert.Equal(t, int64(2), countRows(t, db, "master_keys"))

	next, err := store.rotate(0, io.Discard)
	require.NoError(t, err)
	assert.False(t, next.Resumed, "a finished rotation lets the next run add a key")
	assert.Equal(t, int64(3), countRows(t, db, "master_keys"))
}

func Test_RotateMasterKey_WithAnUndecryptableValue_ReportsItAndLeavesIt(t *testing.T) {
	store, db, _ := newTestKeyStore(t)
	insertLegacySecret(t, db)
	insertVaultItems(t, store, db, "fine")
	require.NoError(t, db.Exec("INSERT INTO vault_items (secret_encrypted) VALUES ('v2:0123456789abcdef:AAAA')").Error)

	report, err := store.rotate(0, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, 1, report.Reencrypted)
	assert.Equal(t, 1, report.Failed)
	assert.Equal(t, int64(1), report.Remaining)
	assert.Equal(t, int64(1), countWhere(t, db, "vault_items", "secret_encrypted = 'v2:0123456789abcdef:AAAA'"))
	status, err := store.status()
	require.NoError(t, err)
	assert.Equal(t, int64(1), status.UnknownValues)
}

// A data-only restore over an install that already started leaves the old
// secret beside the ring, unused: status says so.
func Test_MasterKeyStatus_WithASecretKeyRowOutsideTheRing_ReportsIt(t *testing.T) {
	store, db, _ := newTestKeyStore(t)
	_, err := store.encrypt("x")
	require.NoError(t, err)
	status, err := store.status()
	require.NoError(t, err)
	assert.Zero(t, status.UnimportedSecrets)

	insertLegacySecret(t, db)
	status, err = store.status()
	require.NoError(t, err)
	assert.Equal(t, 1, status.UnimportedSecrets)
}

// With OBZLY_MASTER_KEY on a fresh install the key never reaches the
// database, and a replica without it fails loudly instead of writing
// values others can't read.
func Test_MasterKeys_EnvironmentKey_IsNeverStored(t *testing.T) {
	store, db, env := newTestKeyStore(t)
	env.value = randomKey(t)

	written, err := store.encrypt("ingest-key")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(written, ciphertextPrefix+masterKeyID([]byte(env.value))+":"))
	assert.Equal(t, int64(0), countWhere(t, db, "master_keys", "secret IS NOT NULL"))
	assert.Equal(t, int64(1), countRows(t, db, "master_keys"))
	assert.Equal(t, int64(0), countRows(t, db, "secret_keys"))

	without := &masterKeyStore{db: store.db, env: func() (string, string) { return "", "" }, columns: store.columns}
	_, err = without.decrypt(written)
	assert.ErrorIs(t, err, ErrMasterKeyUnavailable)
	_, err = without.encrypt("x")
	assert.ErrorIs(t, err, ErrMasterKeyUnavailable)

	file := filepath.Join(t.TempDir(), "master-key")
	require.NoError(t, os.WriteFile(file, []byte("# Contoso production\n"+env.value+"\n"), 0o600))
	fromFile := &masterKeyStore{db: store.db, env: func() (string, string) { return "", file }, columns: store.columns}
	plaintext, err := fromFile.decrypt(written)
	require.NoError(t, err)
	assert.Equal(t, "ingest-key", plaintext)
}

// The way to get the key out of the database on an existing install: set
// OBZLY_MASTER_KEY, rotate to it, then retire the stored key.
func Test_RotateMasterKey_ToEnvironmentKey_ThenRetire_LeavesNoSecretInTheDatabase(t *testing.T) {
	store, db, env := newTestKeyStore(t)
	legacy := insertLegacySecret(t, db)
	values := insertVaultItems(t, store, db, "contoso-webhook")
	legacySession := signWithStore(t, store, JWTPurposeSession)

	first := randomKey(t)
	env.value = first
	store.invalidate()
	written, err := store.encrypt("x")
	require.NoError(t, err)
	assert.False(t, strings.HasPrefix(written, ciphertextPrefix), "setting the key alone switches nothing")

	report, err := store.rotate(0, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, masterKeyID([]byte(first)), report.ActiveKeyID)
	assertVaultUnder(t, store, db, report.ActiveKeyID, values)

	_, err = store.retire(false, time.Now().UTC())
	assert.ErrorIs(t, err, ErrRetireTooSoon)
	retired, err := store.retire(false, time.Now().UTC().Add(MasterKeySessionLifetime+time.Hour))
	require.NoError(t, err)
	assert.Equal(t, []string{masterKeyID([]byte(legacy))}, retired)
	assert.Equal(t, int64(0), countWhere(t, db, "master_keys", "secret IS NOT NULL"))
	assert.Equal(t, int64(0), countRows(t, db, "secret_keys"))
	assertVaultUnder(t, store, db, report.ActiveKeyID, values)
	assert.ErrorIs(t, verifyToken(store, JWTPurposeSession, legacySession), ErrUnknownMasterKey)

	_, err = store.rotate(0, io.Discard)
	assert.ErrorIs(t, err, ErrNothingToRotate)

	second := randomKey(t)
	env.value = second + "," + first
	store.invalidate()
	firstSession := signWithStore(t, store, JWTPurposeSession)
	report, err = store.rotate(0, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, masterKeyID([]byte(second)), report.ActiveKeyID)
	assertVaultUnder(t, store, db, report.ActiveKeyID, values)
	assert.NoError(t, verifyToken(store, JWTPurposeSession, firstSession))
	retired, err = store.retire(true, time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, []string{masterKeyID([]byte(first))}, retired)

	env.value = second
	store.invalidate()
	assertVaultUnder(t, store, db, report.ActiveKeyID, values)
}

func Test_RetireMasterKeys_WhileValuesUseTheOldKey_Refuses(t *testing.T) {
	store, db, _ := newTestKeyStore(t)
	insertLegacySecret(t, db)
	insertVaultItems(t, store, db, "a")
	ring, err := store.reload()
	require.NoError(t, err)
	require.NoError(t, store.activateNext(ring))

	_, err = store.retire(true, time.Now().UTC())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "still use key")
	assert.Equal(t, int64(2), countRows(t, db, "master_keys"))
	assert.Equal(t, int64(1), countRows(t, db, "secret_keys"))
}

// A replica that cached the ring before a rotation reads values and
// sessions made with the new key at once, and writes with it after its
// cache expires.
func Test_MasterKeys_OtherReplica_PicksUpTheNewKey(t *testing.T) {
	replicaA, db, _ := newTestKeyStore(t)
	insertLegacySecret(t, db)
	replicaB := &masterKeyStore{db: replicaA.db, env: replicaA.env, columns: replicaA.columns}
	_, err := replicaB.current()
	require.NoError(t, err)

	report, err := replicaA.rotate(0, io.Discard)
	require.NoError(t, err)
	session := signWithStore(t, replicaA, JWTPurposeSession)
	written, err := replicaA.encrypt("probe-token")
	require.NoError(t, err)

	ageRing(replicaB, 2*masterKeyReloadGap)
	assert.NoError(t, verifyToken(replicaB, JWTPurposeSession, session))
	plaintext, err := replicaB.decrypt(written)
	require.NoError(t, err)
	assert.Equal(t, "probe-token", plaintext)

	ageRing(replicaB, masterKeyRingTTL)
	fromB, err := replicaB.encrypt("x")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(fromB, ciphertextPrefix+report.ActiveKeyID+":"))
}

func Test_MasterKeys_UnknownKeyID_IsRefused(t *testing.T) {
	store, _, _ := newTestKeyStore(t)

	_, err := store.decrypt("v2:0123456789abcdef:AAAA")
	assert.ErrorIs(t, err, ErrUnknownMasterKey)
	forged := signToken(t, []byte("anything"), "0123456789abcdef", sessionClaims())
	assert.ErrorIs(t, verifyToken(store, JWTPurposeSession, forged), ErrUnknownMasterKey)
	legacyFormat := signToken(t, []byte("anything"), "", sessionClaims())
	assert.ErrorIs(t, verifyToken(store, JWTPurposeSession, legacyFormat), ErrUnknownMasterKey,
		"a fresh install has no legacy key")
}

func Test_EnvironmentKeys_WithShortKeyOrBothSources_AreRefused(t *testing.T) {
	store, _, env := newTestKeyStore(t)

	env.value = "too-short"
	_, err := store.environmentKeys()
	assert.ErrorContains(t, err, "at least 32 characters")

	env.value, env.file = randomKey(t), "/run/secrets/obzly-master-key"
	_, err = store.environmentKeys()
	assert.ErrorContains(t, err, "not both")

	key := randomKey(t)
	env.value, env.file = " "+key+" , "+key+",", ""
	keys, err := store.environmentKeys()
	require.NoError(t, err)
	require.Len(t, keys, 1, "duplicates and blanks are dropped")
}

// Every *_encrypted column must be re-encrypted by a rotation, or retiring
// the old key would make it unreadable.
func Test_EncryptedColumns_CoverEverySchemaColumn(t *testing.T) {
	var columns []struct {
		TableName  string
		ColumnName string
	}
	require.NoError(t, storage.GetDb().Raw(`SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name LIKE '%\_encrypted'`).Scan(&columns).Error)
	require.NotEmpty(t, columns)
	registered := map[string]bool{}
	for _, column := range encryptedColumns {
		registered[column.Table+"."+column.Column] = true
	}
	for _, column := range columns {
		assert.True(t, registered[column.TableName+"."+column.ColumnName],
			"%s.%s is not in encryptedColumns", column.TableName, column.ColumnName)
	}

	defaultMasterKeys.invalidate()
	_, err := defaultMasterKeys.countByKey()
	assert.NoError(t, err, "every registered table and column exists")
}

func newTestKeyStore(t *testing.T) (*masterKeyStore, *gorm.DB, *testKeyEnv) {
	t.Helper()
	schema := "mk_test_" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	require.NoError(t, storage.GetDb().Exec("CREATE SCHEMA "+schema).Error)
	db, err := gorm.Open(postgres.Open(config.GetEnv().DatabaseDsn+" search_path="+schema),
		&gorm.Config{Logger: gormLogger.Default.LogMode(gormLogger.Silent)})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		_ = storage.GetDb().Exec("DROP SCHEMA " + schema + " CASCADE").Error
	})

	require.NoError(t, db.Exec("CREATE TABLE secret_keys (secret TEXT PRIMARY KEY)").Error)
	for _, statement := range migrationUpStatements(t, "20261202173200_add_master_keys.sql") {
		require.NoError(t, db.Exec(statement).Error)
	}
	require.NoError(t, db.Exec(`CREATE TABLE vault_items (
		id UUID PRIMARY KEY DEFAULT gen_random_uuid(), secret_encrypted TEXT NOT NULL DEFAULT '')`).Error)
	require.NoError(t, db.Exec(`CREATE TABLE vault_settings (id BOOLEAN PRIMARY KEY, password_encrypted TEXT)`).Error)

	env := &testKeyEnv{}
	store := &masterKeyStore{db: func() *gorm.DB { return db }, env: func() (string, string) { return env.value, env.file },
		columns: testEncryptedColumns}
	return store, db, env
}

// ageRing makes the store's cached ring look loaded by ago.
func ageRing(store *masterKeyStore, by time.Duration) {
	snapshot := store.snapshot.Load()
	store.snapshot.Store(&ringSnapshot{ring: snapshot.ring, loadedAt: snapshot.loadedAt.Add(-by)})
}

func migrationUpStatements(t *testing.T, name string) []string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(config.GetEnv().BackendRootPath, "migrations", name))
	require.NoError(t, err)
	up, _, found := strings.Cut(string(content), "-- +goose Down")
	require.True(t, found)
	var statements []string
	for _, block := range strings.Split(up, "-- +goose StatementBegin") {
		statement, _, ok := strings.Cut(block, "-- +goose StatementEnd")
		if ok && strings.TrimSpace(statement) != "" {
			statements = append(statements, statement)
		}
	}
	return statements
}

func insertLegacySecret(t *testing.T, db *gorm.DB) string {
	t.Helper()
	secret := uuid.NewString() + uuid.NewString()
	require.NoError(t, db.Exec("INSERT INTO secret_keys (secret) VALUES (?)", secret).Error)
	return secret
}

func insertVaultItems(t *testing.T, store *masterKeyStore, db *gorm.DB, plaintexts ...string) map[uuid.UUID]string {
	t.Helper()
	values := map[uuid.UUID]string{}
	for _, plaintext := range plaintexts {
		encrypted, err := store.encrypt(plaintext)
		require.NoError(t, err)
		id := uuid.New()
		require.NoError(t, db.Exec("INSERT INTO vault_items (id, secret_encrypted) VALUES (?, ?)", id, encrypted).Error)
		values[id] = plaintext
	}
	return values
}

func insertVaultSetting(t *testing.T, store *masterKeyStore, db *gorm.DB, plaintext string) {
	t.Helper()
	encrypted, err := store.encrypt(plaintext)
	require.NoError(t, err)
	require.NoError(t, db.Exec("INSERT INTO vault_settings (id, password_encrypted) VALUES (TRUE, ?)", encrypted).Error)
}

func assertVaultUnder(t *testing.T, store *masterKeyStore, db *gorm.DB, keyID string, values map[uuid.UUID]string) {
	t.Helper()
	for id, want := range values {
		var stored string
		require.NoError(t, db.Raw("SELECT secret_encrypted FROM vault_items WHERE id = ?", id).Scan(&stored).Error)
		assert.True(t, strings.HasPrefix(stored, ciphertextPrefix+keyID+":"), "value of %s", id)
		plaintext, err := store.decrypt(stored)
		require.NoError(t, err)
		assert.Equal(t, want, plaintext)
	}
}

func countRows(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	return countWhere(t, db, table, "TRUE")
}

func countWhere(t *testing.T, db *gorm.DB, table, condition string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Raw("SELECT count(*) FROM "+table+" WHERE "+condition).Scan(&count).Error)
	return count
}

func sessionClaims() jwt.MapClaims {
	now := time.Now().UTC()
	return jwt.MapClaims{"sub": uuid.NewString(), "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
}

func signWithStore(t *testing.T, store *masterKeyStore, purpose string) string {
	t.Helper()
	kid, key, err := store.jwtSigningKey(purpose)
	require.NoError(t, err)
	return signToken(t, key, kid, sessionClaims())
}

func signToken(t *testing.T, key []byte, kid string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	signed, err := token.SignedString(key)
	require.NoError(t, err)
	return signed
}

func verifyToken(store *masterKeyStore, purpose, token string) error {
	_, err := jwt.Parse(token, func(token *jwt.Token) (any, error) {
		return store.jwtVerifyingKey(purpose, token)
	}, jwt.WithValidMethods([]string{"HS256"}))
	return err
}

func tokenKID(t *testing.T, token string) string {
	t.Helper()
	parsed, _, err := jwt.NewParser().ParseUnverified(token, jwt.MapClaims{})
	require.NoError(t, err)
	kid, _ := parsed.Header["kid"].(string)
	return kid
}

func macWith(t *testing.T, store *masterKeyStore, payload string) []byte {
	t.Helper()
	keys, err := store.macKeys(MACPurposeSSOState)
	require.NoError(t, err)
	mac := hmac.New(sha256.New, keys[0])
	mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func macVerifies(t *testing.T, store *masterKeyStore, payload string, signature []byte) bool {
	t.Helper()
	keys, err := store.macKeys(MACPurposeSSOState)
	require.NoError(t, err)
	for _, key := range keys {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(payload))
		if hmac.Equal(mac.Sum(nil), signature) {
			return true
		}
	}
	return false
}

func randomKey(t *testing.T) string {
	t.Helper()
	random := make([]byte, 36)
	_, err := rand.Read(random)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(random)
}

// oldEncrypt and oldDecrypt are the pre-rotation implementation, kept
// verbatim so compatibility doesn't hinge on today's helpers.
func oldEncrypt(t *testing.T, secret, plaintext string) string {
	t.Helper()
	key := sha256.Sum256([]byte(secret))
	block, err := aes.NewCipher(key[:])
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	nonce := make([]byte, gcm.NonceSize())
	_, err = io.ReadFull(rand.Reader, nonce)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plaintext), nil))
}

func oldDecrypt(t *testing.T, secret, encoded string) string {
	t.Helper()
	key := sha256.Sum256([]byte(secret))
	ciphertext, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err)
	block, err := aes.NewCipher(key[:])
	require.NoError(t, err)
	gcm, err := cipher.NewGCM(block)
	require.NoError(t, err)
	plaintext, err := gcm.Open(nil, ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():], nil)
	require.NoError(t, err)
	return string(plaintext)
}
