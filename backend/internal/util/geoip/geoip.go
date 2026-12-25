// Package geoip looks visitor addresses up in a country database, for Web
// analytics and real user monitoring.
package geoip

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"sync"
	"time"

	"obzly/internal/config"
	"obzly/internal/util/logger"

	"github.com/oschwald/maxminddb-golang/v2"
)

// UnknownCountry is an address the database doesn't place (private ranges,
// new allocations).
const UnknownCountry = "??"

// Info describes the country database in use, for the settings drawer.
type Info struct {
	Available    bool      `json:"available"`
	DatabaseType string    `json:"databaseType,omitempty"`
	BuildTime    time.Time `json:"buildTime,omitzero"`
	Error        string    `json:"error,omitempty"`
}

// CountryDB looks visitor addresses up in a country MMDB (DB-IP Lite, CC BY
// 4.0, bundled in the image; any GeoIP2-Country compatible file works). It
// opens lazily and a missing or unreadable file only means no countries.
type CountryDB struct {
	// path is read on first use (the configuration loads lazily).
	path   func() string
	log    *slog.Logger
	once   sync.Once
	reader *maxminddb.Reader
	info   Info
}

type countryRecord struct {
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
}

var countryDB = NewCountryDB(func() string { return config.GetEnv().WebAnalyticsGeoIPDB }, logger.GetLogger())

// GetCountryDB is the configured database, opened once per process.
func GetCountryDB() *CountryDB { return countryDB }

func NewCountryDB(path func() string, log *slog.Logger) *CountryDB {
	return &CountryDB{path: path, log: log}
}

// Info opens the database if it hasn't been and reports what it is.
func (d *CountryDB) Info() Info {
	if d == nil {
		return Info{Error: "country lookup is off"}
	}
	d.open()
	return d.info
}

// Lookup is network's ISO country code, UnknownCountry when the database
// doesn't place it, and "" when there is no database.
func (d *CountryDB) Lookup(network string) string {
	if d == nil {
		return ""
	}
	d.open()
	if d.reader == nil {
		return ""
	}
	prefix, err := netip.ParsePrefix(network)
	var addr netip.Addr
	if err == nil {
		addr = prefix.Addr()
	} else if addr, err = netip.ParseAddr(network); err != nil {
		return UnknownCountry
	}
	var record countryRecord
	if err := d.reader.Lookup(addr).Decode(&record); err != nil || record.Country.ISOCode == "" {
		return UnknownCountry
	}
	return record.Country.ISOCode
}

func (d *CountryDB) open() {
	d.once.Do(func() {
		path := d.path()
		if path == "" {
			d.info = Info{Error: "no country database configured"}
			return
		}
		if _, err := os.Stat(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				d.info = Info{Error: "country database not found at " + path}
			} else {
				d.info = Info{Error: "country database unreadable"}
			}
			d.log.Warn("No country database: visitors' countries stay empty", "path", path,
				"error", err)
			return
		}
		reader, err := maxminddb.Open(path)
		if err != nil {
			d.info = Info{Error: "country database could not be opened"}
			d.log.Warn("The country database could not be opened", "path", path, "error", err)
			return
		}
		d.reader = reader
		d.info = Info{Available: true, DatabaseType: reader.Metadata.DatabaseType,
			BuildTime: reader.Metadata.BuildTime().UTC()}
	})
}
