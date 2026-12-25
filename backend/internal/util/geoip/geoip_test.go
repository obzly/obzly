package geoip

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test_CountryDB_WhenTheFileIsMissing_ReportsNoGeographyAndLooksNothingUp(t *testing.T) {
	db := NewCountryDB(func() string { return filepath.Join(t.TempDir(), "absent.mmdb") }, slog.Default())

	info := db.Info()
	assert.False(t, info.Available)
	assert.Contains(t, info.Error, "not found")
	assert.Empty(t, db.Lookup("198.51.100.0/24"), "no country, not \"unknown\"")
}

func Test_CountryDB_WhenTheFileIsNotAnMMDB_ReportsNoGeography(t *testing.T) {
	path := filepath.Join(t.TempDir(), "broken.mmdb")
	assert.NoError(t, os.WriteFile(path, []byte("not a database"), 0o600))
	db := NewCountryDB(func() string { return path }, slog.Default())

	assert.False(t, db.Info().Available)
	assert.Empty(t, db.Lookup("203.0.113.7"))
}

func Test_CountryDB_WhenOff_IsNilSafe(t *testing.T) {
	var db *CountryDB
	assert.False(t, db.Info().Available)
	assert.Empty(t, db.Lookup("192.0.2.1"))
}
