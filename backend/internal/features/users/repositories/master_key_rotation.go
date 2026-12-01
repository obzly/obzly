package users_repositories

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"gorm.io/gorm"

	user_models "obzly/internal/features/users/models"
)

const (
	// MasterKeySettleTime is how long a rotation waits after activating a
	// key before re-encrypting, so every replica's ring has it by then and
	// none writes a value under the old key behind the rotation.
	MasterKeySettleTime = 2*masterKeyRingTTL + 5*time.Second

	reencryptBatch  = 200
	reencryptPasses = 3
)

var (
	// ErrNothingToRotate: the active key is the first environment key.
	ErrNothingToRotate = fmt.Errorf(
		"the active master key is the first key in %s: put a new key first, keep the current one after it, "+
			"restart every replica and run the rotation again", MasterKeyEnv)
	ErrRetireTooSoon = errors.New("sessions signed with the older keys may still be in use")
)

// MasterKeyInfo describes one key of the ring; never the key itself.
type MasterKeyInfo struct {
	ID          string
	Active      bool
	Legacy      bool
	Available   bool
	Source      string
	CreatedAt   *time.Time
	ActivatedAt *time.Time
	// StoredValues is how many encrypted values use the key.
	StoredValues int64
}

type MasterKeyStatus struct {
	Keys []MasterKeyInfo
	// UnknownValues use a key the ring doesn't have.
	UnknownValues int64
	// PendingValues still use another key than the active one.
	PendingValues int64
	// UnimportedSecrets are secret_keys rows the ring doesn't hold, as a
	// data-only restore over a started install leaves.
	UnimportedSecrets int
}

type RotationReport struct {
	ActiveKeyID string
	// Resumed: a previous rotation was unfinished, so no new key was added.
	Resumed     bool
	Reencrypted int
	// Failed values couldn't be decrypted and stay as they were.
	Failed    int
	Remaining int64
}

// MasterKeyStatusNow reports the ring and how many stored values use each key.
func MasterKeyStatusNow() (*MasterKeyStatus, error) {
	return defaultMasterKeys.status()
}

// RotateMasterKey adds a new master key (the first OBZLY_MASTER_KEY entry
// when set, else a generated one in the database), makes it active and
// re-encrypts every stored secret under it. Rerun after an interruption, it
// finishes the same rotation instead of adding another key.
func RotateMasterKey(settle time.Duration, progress io.Writer) (*RotationReport, error) {
	return defaultMasterKeys.rotate(settle, progress)
}

// RetireMasterKeys deletes the keys no stored value uses any more. Sessions
// signed with them end, so before MasterKeySessionLifetime has passed since
// the rotation it needs force.
func RetireMasterKeys(force bool) ([]string, error) {
	return defaultMasterKeys.retire(force, time.Now().UTC())
}

func (s *masterKeyStore) status() (*MasterKeyStatus, error) {
	ring, err := s.reload()
	if err != nil {
		return nil, err
	}
	counts, err := s.countByKey()
	if err != nil {
		return nil, err
	}
	status := &MasterKeyStatus{}
	for _, key := range ring.ordered {
		info := MasterKeyInfo{ID: key.id, Active: key.active, Legacy: key.legacy, Available: key.secret != nil,
			Source: key.source(), ActivatedAt: key.activatedAt, StoredValues: counts[key.id]}
		if key.inDatabase {
			createdAt := key.createdAt
			info.CreatedAt = &createdAt
		}
		if key.legacy {
			info.StoredValues += counts[""]
		}
		status.Keys = append(status.Keys, info)
	}
	status.UnknownValues = unknownCount(counts, ring)
	var legacySecrets []string
	if err := s.db().Model(&user_models.SecretKey{}).Pluck("secret", &legacySecrets).Error; err != nil {
		return nil, err
	}
	for _, secret := range legacySecrets {
		if ring.keys[masterKeyID([]byte(secret))] == nil {
			status.UnimportedSecrets++
		}
	}
	status.PendingValues = pendingCount(counts, ring.active)
	return status, nil
}

func (s *masterKeyStore) rotate(settle time.Duration, progress io.Writer) (*RotationReport, error) {
	ring, err := s.reload()
	if err != nil {
		return nil, err
	}
	active, err := ring.activeKey()
	if err != nil {
		return nil, err
	}
	counts, err := s.countByKey()
	if err != nil {
		return nil, err
	}
	// Values under a key the ring doesn't have can never move; they don't
	// hold a rotation open.
	report := &RotationReport{Resumed: pendingCount(counts, active)-unknownCount(counts, ring) > 0}
	if !report.Resumed {
		if err := s.activateNext(ring); err != nil {
			return nil, err
		}
		if ring, err = s.reload(); err != nil {
			return nil, err
		}
		if active, err = ring.activeKey(); err != nil {
			return nil, err
		}
	}
	report.ActiveKeyID = active.id

	if active.activatedAt != nil {
		if wait := time.Until(active.activatedAt.Add(settle)); wait > 0 {
			_, _ = fmt.Fprintf(progress, "Waiting %s for every replica to pick up key %s...\n",
				wait.Round(time.Second), active.id)
			time.Sleep(wait)
		}
	}

	for range reencryptPasses {
		moved, failed, err := s.reencrypt(active, progress)
		if err != nil {
			return report, err
		}
		report.Reencrypted += moved
		report.Failed = failed
		if counts, err = s.countByKey(); err != nil {
			return report, err
		}
		report.Remaining = pendingCount(counts, active)
		if report.Remaining == 0 || moved == 0 {
			break
		}
	}
	return report, nil
}

// activateNext makes the first environment key active, or a new database
// key when no environment key is set.
func (s *masterKeyStore) activateNext(ring *masterKeyRing) error {
	now := time.Now().UTC()
	row := user_models.MasterKey{Active: true, CreatedAt: now, ActivatedAt: &now}
	if len(ring.envOrder) > 0 {
		row.KeyID = ring.envOrder[0].id
		if row.KeyID == ring.active.id {
			return ErrNothingToRotate
		}
	} else {
		secret, err := generateMasterSecret()
		if err != nil {
			return err
		}
		row.KeyID, row.Secret = masterKeyID([]byte(secret)), &secret
	}
	err := s.db().Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", secretKeyLockID).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE master_keys SET active = FALSE WHERE active").Error; err != nil {
			return err
		}
		return tx.Exec(`INSERT INTO master_keys (key_id, secret, legacy, active, created_at, activated_at)
			VALUES (?, ?, FALSE, TRUE, ?, ?)
			ON CONFLICT (key_id) DO UPDATE SET active = TRUE, activated_at = EXCLUDED.activated_at`,
			row.KeyID, row.Secret, now, now).Error
	})
	if err != nil {
		return fmt.Errorf("failed to activate the new master key: %w", err)
	}
	return nil
}

// reencrypt moves every value not under active to it. Each update only
// applies if the value is unchanged, so a concurrent save (already under
// the active key) is never overwritten.
func (s *masterKeyStore) reencrypt(active *masterKey, progress io.Writer) (int, int, error) {
	moved, failed := 0, 0
	for _, column := range s.columns {
		var last any
		for {
			query := fmt.Sprintf(`SELECT %[1]s AS k, %[2]s AS v FROM %[3]s
				WHERE %[2]s IS NOT NULL AND %[2]s <> '' AND NOT (%[4]s)`,
				quoteIdent(column.Key), quoteIdent(column.Column), quoteIdent(column.Table),
				underKeySQL(quoteIdent(column.Column), active))
			args := []any{}
			if last != nil {
				query += " AND " + quoteIdent(column.Key) + " > ?"
				args = append(args, last)
			}
			query += fmt.Sprintf(" ORDER BY %s LIMIT %d", quoteIdent(column.Key), reencryptBatch)
			batch, err := s.selectBatch(query, args)
			if err != nil {
				return moved, failed, fmt.Errorf("%s.%s: %w", column.Table, column.Column, err)
			}
			if len(batch) == 0 {
				break
			}
			for _, item := range batch {
				plaintext, err := s.decrypt(item.value)
				if err != nil {
					failed++
					_, _ = fmt.Fprintf(progress, "Can't decrypt %s.%s where %s = %v: %v\n",
						column.Table, column.Column, column.Key, item.key, err)
					continue
				}
				encrypted, err := encryptWith(active, plaintext)
				if err != nil {
					return moved, failed, err
				}
				result := s.db().Exec(fmt.Sprintf("UPDATE %s SET %s = ? WHERE %s = ? AND %s = ?",
					quoteIdent(column.Table), quoteIdent(column.Column), quoteIdent(column.Key),
					quoteIdent(column.Column)), encrypted, item.key, item.value)
				if result.Error != nil {
					return moved, failed, fmt.Errorf("%s.%s: %w", column.Table, column.Column, result.Error)
				}
				moved += int(result.RowsAffected)
			}
			last = batch[len(batch)-1].key
		}
	}
	return moved, failed, nil
}

type storedValue struct {
	key   any
	value string
}

func (s *masterKeyStore) selectBatch(query string, args []any) ([]storedValue, error) {
	rows, err := s.db().Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var batch []storedValue
	for rows.Next() {
		var item storedValue
		if err := rows.Scan(&item.key, &item.value); err != nil {
			return nil, err
		}
		batch = append(batch, item)
	}
	return batch, rows.Err()
}

func (s *masterKeyStore) retire(force bool, now time.Time) ([]string, error) {
	ring, err := s.reload()
	if err != nil {
		return nil, err
	}
	active, err := ring.activeKey()
	if err != nil {
		return nil, err
	}
	var retiring []*masterKey
	for _, key := range ring.ordered {
		if key.inDatabase && !key.active {
			retiring = append(retiring, key)
		}
	}
	if len(retiring) == 0 {
		return nil, nil
	}
	counts, err := s.countByKey()
	if err != nil {
		return nil, err
	}
	for _, key := range retiring {
		used := counts[key.id]
		if key.legacy {
			used += counts[""]
		}
		if used > 0 {
			return nil, fmt.Errorf("%d stored values still use key %s: run the rotation again first", used, key.id)
		}
	}
	if !force && active.activatedAt != nil && now.Sub(*active.activatedAt) < MasterKeySessionLifetime {
		return nil, fmt.Errorf("%w until %s", ErrRetireTooSoon,
			active.activatedAt.Add(MasterKeySessionLifetime).Format(time.RFC3339))
	}

	ids := make([]string, 0, len(retiring))
	legacy := false
	for _, key := range retiring {
		ids = append(ids, key.id)
		legacy = legacy || key.legacy
	}
	err = s.db().Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", secretKeyLockID).Error; err != nil {
			return err
		}
		if err := tx.Exec("DELETE FROM master_keys WHERE key_id IN ? AND NOT active", ids).Error; err != nil {
			return err
		}
		if legacy {
			return tx.Exec("DELETE FROM secret_keys").Error
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to retire master keys: %w", err)
	}
	s.invalidate()
	sort.Strings(ids)
	return ids, nil
}

// countByKey counts stored values per key id; "" is the legacy format.
func (s *masterKeyStore) countByKey() (map[string]int64, error) {
	counts := map[string]int64{}
	for _, column := range s.columns {
		col := quoteIdent(column.Column)
		var rows []struct {
			KID   string `gorm:"column:kid"`
			Count int64  `gorm:"column:count"`
		}
		err := s.db().Raw(fmt.Sprintf(`SELECT
				CASE WHEN %[1]s LIKE 'v2:%%' THEN split_part(%[1]s, ':', 2) ELSE '' END AS kid, count(*) AS count
			FROM %[2]s WHERE %[1]s IS NOT NULL AND %[1]s <> '' GROUP BY 1`,
			col, quoteIdent(column.Table))).Scan(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("%s.%s: %w", column.Table, column.Column, err)
		}
		for _, row := range rows {
			counts[row.KID] += row.Count
		}
	}
	return counts, nil
}

func pendingCount(counts map[string]int64, active *masterKey) int64 {
	activeID := active.id
	if active.legacy {
		activeID = ""
	}
	var pending int64
	for id, count := range counts {
		if id != activeID {
			pending += count
		}
	}
	return pending
}

func unknownCount(counts map[string]int64, ring *masterKeyRing) int64 {
	var unknown int64
	for id, count := range counts {
		if (id == "" && ring.legacy == nil) || (id != "" && ring.keys[id] == nil) {
			unknown += count
		}
	}
	return unknown
}

// underKeySQL matches values encrypted under key. Key ids are hex, so they
// can sit in the pattern.
func underKeySQL(column string, key *masterKey) string {
	if key.legacy {
		return column + " NOT LIKE 'v2:%'"
	}
	return column + " LIKE 'v2:" + key.id + ":%'"
}

func quoteIdent(name string) string {
	return `"` + name + `"`
}
