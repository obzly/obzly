package users_repositories

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	user_models "obzly/internal/features/users/models"
	"obzly/internal/storage"
	"obzly/internal/util/logger"
)

// Master key ring: one active key encrypts stored secrets and signs
// sessions; older keys only decrypt and verify until retired
// (docs/runbooks/master-key-rotation.md). Values and tokens name their key:
// "v2:<key id>:<base64>" ciphertexts and a JWT "kid" header. The legacy key
// (the pre-rotation secret_keys row) writes the old unlabelled formats while
// it is active, so an upgrade changes nothing a not-yet-upgraded replica
// reads.
const (
	MasterKeyEnv     = "OBZLY_MASTER_KEY"
	MasterKeyFileEnv = "OBZLY_MASTER_KEY_FILE"

	JWTPurposeSession      = "session"
	JWTPurposeMFAChallenge = "mfa-challenge"

	MACPurposeSSOState        = "sso-state"
	MACPurposeOAuthState      = "oauth-state"
	MACPurposeCloudExternalID = "cloud-external-id"

	// MasterKeySessionLifetime is users_services' session lifetime: a
	// retired key's sessions end, so retiring waits this long after a rotation.
	MasterKeySessionLifetime = 30 * 24 * time.Hour

	ciphertextPrefix   = "v2:"
	minMasterKeyLength = 32
	generatedKeyBytes  = 32
	keyIDLength        = 16
	// masterKeyRingTTL is how soon a replica sees a key another process
	// activated; a value or token naming a key it doesn't know reloads at once.
	masterKeyRingTTL = 15 * time.Second
	// masterKeyReloadGap stops forged key ids from turning into a database
	// read each.
	masterKeyReloadGap = time.Second
	// secretKeyLockID serializes first-time creation across processes.
	secretKeyLockID = 7_302_114_551
)

var (
	ErrMasterKeyUnavailable = fmt.Errorf(
		"a master key this server needs is supplied through %s (or %s), which this process doesn't have",
		MasterKeyEnv, MasterKeyFileEnv)
	// ErrUnknownMasterKey: the value or token names a key not in the ring
	// (retired, or never this deployment's).
	ErrUnknownMasterKey   = errors.New("encrypted or signed with a master key this server doesn't have")
	errCiphertextTooShort = errors.New("ciphertext too short")
	errMasterKeysMissing  = errors.New("the master_keys table doesn't exist yet: start the server once to migrate")

	keyIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// EncryptedColumn is a column holding Encrypt output, re-encrypted by a
// rotation. Key is the table's primary key.
type EncryptedColumn struct {
	Table  string
	Key    string
	Column string
}

type masterKey struct {
	id          string
	secret      []byte
	legacy      bool
	active      bool
	inDatabase  bool
	stored      bool
	fromEnv     bool
	createdAt   time.Time
	activatedAt *time.Time
}

type masterKeyRing struct {
	keys map[string]*masterKey
	// ordered: the active key, then the others newest first.
	ordered []*masterKey
	// envOrder is OBZLY_MASTER_KEY's order: a rotation moves to the first.
	envOrder []*masterKey
	active   *masterKey
	legacy   *masterKey
}

type masterKeyStore struct {
	db      func() *gorm.DB
	env     func() (value, file string)
	columns []EncryptedColumn

	// snapshot is read on every request without a lock; mu serializes reloads.
	snapshot atomic.Pointer[ringSnapshot]
	mu       sync.Mutex
}

type ringSnapshot struct {
	ring     *masterKeyRing
	loadedAt time.Time
}

// encryptedColumns must list every column written with Encrypt;
// Test_EncryptedColumns_CoverEverySchemaColumn checks the *_encrypted ones.
var encryptedColumns = []EncryptedColumn{
	{Table: "users", Key: "id", Column: "mfa_secret_encrypted"},
	{Table: "oauth_connectors", Key: "id", Column: "client_secret_encrypted"},
	{Table: "notification_channels", Key: "id", Column: "config_encrypted"},
	{Table: "shared_channels", Key: "id", Column: "config_encrypted"},
	{Table: "smtp_settings", Key: "source", Column: "password_encrypted"},
	{Table: "shared_config_keys", Key: "id", Column: "private_key_encrypted"},
	{Table: "synthetic_destinations", Key: "id", Column: "api_key_encrypted"},
	{Table: "synthetic_checks", Key: "id", Column: "secrets_encrypted"},
	{Table: "control_plane_signing_keys", Key: "kid", Column: "private_key_encrypted"},
	{Table: "cloud_federation_keys", Key: "id", Column: "private_key_encrypted"},
}

var defaultMasterKeys = &masterKeyStore{db: storage.GetDb, env: osMasterKeyEnv, columns: encryptedColumns}

func (s *masterKeyStore) current() (*masterKeyRing, error) {
	if snapshot := s.snapshot.Load(); snapshot != nil && time.Since(snapshot.loadedAt) < masterKeyRingTTL {
		return snapshot.ring, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if snapshot := s.snapshot.Load(); snapshot != nil && time.Since(snapshot.loadedAt) < masterKeyRingTTL {
		return snapshot.ring, nil
	}
	return s.reloadLocked(false)
}

// reload reads the ring now and fails on any error, for the rotation
// commands.
func (s *masterKeyStore) reload() (*masterKeyRing, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reloadLocked(true)
}

// keyByID reloads once when the id is unknown: another replica may have
// just activated it.
func (s *masterKeyStore) keyByID(id string) (*masterKey, error) {
	ring, err := s.current()
	if err != nil {
		return nil, err
	}
	key := ring.keys[id]
	if key == nil {
		s.mu.Lock()
		if snapshot := s.snapshot.Load(); snapshot == nil || time.Since(snapshot.loadedAt) >= masterKeyReloadGap {
			if fresh, err := s.reloadLocked(false); err == nil {
				key = fresh.keys[id]
			}
		} else {
			key = snapshot.ring.keys[id]
		}
		s.mu.Unlock()
	}
	if key == nil {
		return nil, ErrUnknownMasterKey
	}
	if key.secret == nil {
		return nil, ErrMasterKeyUnavailable
	}
	return key, nil
}

func (s *masterKeyStore) reloadLocked(strict bool) (*masterKeyRing, error) {
	ring, err := s.load()
	if err != nil {
		if previous := s.snapshot.Load(); previous != nil && !strict {
			// Keep serving the last good ring through a database blip.
			logger.GetLogger().Warn("Failed to reload the master keys, using the cached ones", "error", err)
			s.snapshot.Store(&ringSnapshot{ring: previous.ring, loadedAt: time.Now()})
			return previous.ring, nil
		}
		return nil, err
	}
	s.snapshot.Store(&ringSnapshot{ring: ring, loadedAt: time.Now()})
	return ring, nil
}

func (s *masterKeyStore) invalidate() {
	s.snapshot.Store(nil)
}

func (s *masterKeyStore) load() (*masterKeyRing, error) {
	// Rows first: opening the database loads .env, which may set the key.
	rows, err := s.rows()
	envKeys, envErr := s.environmentKeys()
	if envErr != nil {
		return nil, envErr
	}
	if isUndefinedTable(err) {
		return s.legacyOnlyRing(envKeys)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read master keys: %w", err)
	}
	if len(rows) == 0 {
		if err := s.bootstrap(envKeys); err != nil {
			return nil, err
		}
		if rows, err = s.rows(); err != nil {
			return nil, fmt.Errorf("failed to read master keys: %w", err)
		}
	}
	return buildRing(rows, envKeys)
}

func (s *masterKeyStore) rows() ([]user_models.MasterKey, error) {
	var rows []user_models.MasterKey
	err := s.db().Order("created_at DESC").Find(&rows).Error
	return rows, err
}

// legacyOnlyRing serves the secret_keys row before the migration that adds
// master_keys has run (startup work that runs ahead of migrations).
func (s *masterKeyStore) legacyOnlyRing(envKeys []*masterKey) (*masterKeyRing, error) {
	var legacy user_models.SecretKey
	if err := s.db().First(&legacy).Error; err != nil {
		return nil, errMasterKeysMissing
	}
	now := time.Now().UTC()
	row := user_models.MasterKey{KeyID: masterKeyID([]byte(legacy.Secret)), Secret: &legacy.Secret,
		Legacy: true, Active: true, CreatedAt: now, ActivatedAt: &now}
	return buildRing([]user_models.MasterKey{row}, envKeys)
}

// bootstrap creates the first key: the existing secret_keys row on an
// upgrade, else the first environment key, else a new one in the database.
// Concurrent first callers (replicas starting together) must agree on it.
func (s *masterKeyStore) bootstrap(envKeys []*masterKey) error {
	err := s.db().Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", secretKeyLockID).Error; err != nil {
			return err
		}
		var existing int64
		if err := tx.Model(&user_models.MasterKey{}).Count(&existing).Error; err != nil || existing > 0 {
			return err
		}
		now := time.Now().UTC()
		row := user_models.MasterKey{Active: true, CreatedAt: now, ActivatedAt: &now}
		var legacy user_models.SecretKey
		err := tx.First(&legacy).Error
		switch {
		case err == nil:
			row.KeyID, row.Secret, row.Legacy = masterKeyID([]byte(legacy.Secret)), &legacy.Secret, true
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return err
		case len(envKeys) > 0:
			row.KeyID = envKeys[0].id
		default:
			secret, err := generateMasterSecret()
			if err != nil {
				return err
			}
			row.KeyID, row.Secret = masterKeyID([]byte(secret)), &secret
		}
		return tx.Create(&row).Error
	})
	if err != nil {
		return fmt.Errorf("failed to create the master key: %w", err)
	}
	return nil
}

func (s *masterKeyStore) environmentKeys() ([]*masterKey, error) {
	value, file := s.env()
	value, file = strings.TrimSpace(value), strings.TrimSpace(file)
	if value != "" && file != "" {
		return nil, fmt.Errorf("set %s or %s, not both", MasterKeyEnv, MasterKeyFileEnv)
	}
	source, raw := MasterKeyEnv, value
	if file != "" {
		content, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("failed to read %s: %w", MasterKeyFileEnv, err)
		}
		source, raw = MasterKeyFileEnv, string(content)
	}
	var keys []*masterKey
	seen := map[string]bool{}
	for _, line := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if len(line) < minMasterKeyLength {
			return nil, fmt.Errorf("%s: each key needs at least %d characters (openssl rand -base64 48)",
				source, minMasterKeyLength)
		}
		id := masterKeyID([]byte(line))
		if !seen[id] {
			seen[id] = true
			keys = append(keys, &masterKey{id: id, secret: []byte(line), fromEnv: true})
		}
	}
	return keys, nil
}

func (s *masterKeyStore) encrypt(plaintext string) (string, error) {
	ring, err := s.current()
	if err != nil {
		return "", err
	}
	key, err := ring.activeKey()
	if err != nil {
		return "", err
	}
	return encryptWith(key, plaintext)
}

func (s *masterKeyStore) decrypt(encoded string) (string, error) {
	if rest, ok := strings.CutPrefix(encoded, ciphertextPrefix); ok {
		id, body, ok := strings.Cut(rest, ":")
		if !ok {
			return "", errors.New("malformed ciphertext")
		}
		key, err := s.keyByID(id)
		if err != nil {
			return "", err
		}
		return openSealed(key.derive("aead"), body)
	}
	ring, err := s.current()
	if err != nil {
		return "", err
	}
	if ring.legacy == nil || ring.legacy.secret == nil {
		return "", ErrUnknownMasterKey
	}
	return openSealed(legacyKey(ring.legacy.secret), encoded)
}

func (s *masterKeyStore) jwtSigningKey(purpose string) (string, []byte, error) {
	ring, err := s.current()
	if err != nil {
		return "", nil, err
	}
	key, err := ring.activeKey()
	if err != nil {
		return "", nil, err
	}
	if key.legacy {
		return "", key.secret, nil
	}
	return key.id, key.derive("jwt " + purpose), nil
}

// jwtVerifyingKey: a token without "kid" predates key ids and was signed
// with the legacy secret itself.
func (s *masterKeyStore) jwtVerifyingKey(purpose string, token *jwt.Token) (any, error) {
	if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
		return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
	}
	kid, found := token.Header["kid"]
	if !found {
		ring, err := s.current()
		if err != nil {
			return nil, err
		}
		if ring.legacy == nil || ring.legacy.secret == nil {
			return nil, ErrUnknownMasterKey
		}
		return ring.legacy.secret, nil
	}
	id, ok := kid.(string)
	if !ok {
		return nil, ErrUnknownMasterKey
	}
	key, err := s.keyByID(id)
	if err != nil {
		return nil, err
	}
	return key.derive("jwt " + purpose), nil
}

func (s *masterKeyStore) macKeys(purpose string) ([][]byte, error) {
	ring, err := s.current()
	if err != nil {
		return nil, err
	}
	active, err := ring.activeKey()
	if err != nil {
		return nil, err
	}
	keys := [][]byte{active.macKey(purpose)}
	for _, key := range ring.ordered {
		if key != active && key.secret != nil {
			keys = append(keys, key.macKey(purpose))
		}
	}
	return keys, nil
}

func (r *masterKeyRing) activeKey() (*masterKey, error) {
	if r.active == nil {
		return nil, errors.New("no active master key")
	}
	if r.active.secret == nil {
		return nil, ErrMasterKeyUnavailable
	}
	return r.active, nil
}

func (k *masterKey) derive(label string) []byte {
	key, err := hkdf.Key(sha256.New, k.secret, nil, "obzly master key: "+label, 32)
	if err != nil {
		panic(err) // only for an impossible output length
	}
	return key
}

// macKey: the legacy key keeps its pre-rotation MAC key, so states and
// external ids issued before the upgrade still verify.
func (k *masterKey) macKey(purpose string) []byte {
	if k.legacy {
		return legacyKey(k.secret)
	}
	return k.derive("mac " + purpose)
}

func (k *masterKey) source() string {
	switch {
	case k.fromEnv && k.stored:
		return "environment and database"
	case k.fromEnv || (k.inDatabase && !k.stored):
		return "environment"
	default:
		return "database"
	}
}

func buildRing(rows []user_models.MasterKey, envKeys []*masterKey) (*masterKeyRing, error) {
	ring := &masterKeyRing{keys: map[string]*masterKey{}, envOrder: envKeys}
	for _, row := range rows {
		if !keyIDPattern.MatchString(row.KeyID) {
			return nil, fmt.Errorf("master_keys holds a malformed key id %q", row.KeyID)
		}
		key := &masterKey{id: row.KeyID, legacy: row.Legacy, active: row.Active, inDatabase: true,
			createdAt: row.CreatedAt, activatedAt: row.ActivatedAt}
		if row.Secret != nil {
			key.secret, key.stored = []byte(*row.Secret), true
		}
		ring.keys[key.id] = key
		ring.ordered = append(ring.ordered, key)
		if key.active {
			ring.active = key
		}
		if key.legacy {
			ring.legacy = key
		}
	}
	for _, envKey := range envKeys {
		if key := ring.keys[envKey.id]; key != nil {
			key.secret, key.fromEnv = envKey.secret, true
			continue
		}
		ring.keys[envKey.id] = envKey
		ring.ordered = append(ring.ordered, envKey)
	}
	if ring.active == nil {
		return nil, errors.New("no active master key in master_keys")
	}
	slices.SortStableFunc(ring.ordered, func(a, b *masterKey) int {
		switch {
		case a.active:
			return -1
		case b.active:
			return 1
		}
		return 0
	})
	return ring, nil
}

func encryptWith(key *masterKey, plaintext string) (string, error) {
	if key.legacy {
		return seal(legacyKey(key.secret), plaintext)
	}
	sealed, err := seal(key.derive("aead"), plaintext)
	if err != nil {
		return "", err
	}
	return ciphertextPrefix + key.id + ":" + sealed, nil
}

func seal(key []byte, plaintext string) (string, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("failed to generate nonce: %w", err)
	}
	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plaintext), nil)), nil
}

func openSealed(key []byte, encoded string) (string, error) {
	ciphertext, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("failed to decode ciphertext: %w", err)
	}
	gcm, err := newGCM(key)
	if err != nil {
		return "", err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return "", errCiphertextTooShort
	}
	nonce, sealed := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, sealed, nil)
	if err != nil {
		return "", fmt.Errorf("failed to decrypt: %w", err)
	}
	return string(plaintext), nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("failed to create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("failed to create GCM: %w", err)
	}
	return gcm, nil
}

// legacyKey is the pre-rotation derivation: the AES key and the MAC key.
func legacyKey(secret []byte) []byte {
	key := sha256.Sum256(secret)
	return key[:]
}

// masterKeyID is a fingerprint, so replicas name an environment key alike
// without storing it.
func masterKeyID(secret []byte) string {
	sum := sha256.Sum256(append([]byte("obzly-master-key-id:"), secret...))
	return hex.EncodeToString(sum[:])[:keyIDLength]
}

func generateMasterSecret() (string, error) {
	random := make([]byte, generatedKeyBytes)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(random), nil
}

func osMasterKeyEnv() (string, string) {
	return os.Getenv(MasterKeyEnv), os.Getenv(MasterKeyFileEnv)
}

func isUndefinedTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}
