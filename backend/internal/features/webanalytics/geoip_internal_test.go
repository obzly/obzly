package webanalytics

import (
	"log/slog"
	"testing"
	"time"

	"obzly/internal/util/geoip"
	"obzly/internal/util/sketch"

	"github.com/stretchr/testify/assert"
)

func Test_RollupFinish_WithoutACountryDatabase_KeepsEveryOtherList(t *testing.T) {
	db := geoip.NewCountryDB(func() string { return "" }, slog.Default())
	r := newRollup()
	sh := srcHost{"service\n\nnginx\nweb-1", "shop.example.com"}
	r.totals[bucketKey{time.Unix(0, 0).UTC(), sh.src, sh.host}] = newTotals()
	r.keys[sh] = keySet{}
	r.keys[sh].add(dimPrefix, "198.51.100.0/24", &keyAgg{hits: 3, visitors: sketch.NewHLL(keyPrecision)})
	r.keys[sh].add(dimIP, "198.51.100.0/24", &keyAgg{hits: 3, extra: "198.51.100.0/24"})
	r.keys[sh].add(dimPage, "/", &keyAgg{hits: 3})

	r.finish(db, true)

	assert.Empty(t, r.keys[sh][dimCountry], "no database, no countries")
	assert.Nil(t, r.keys[sh][dimPrefix], "prefixes are never kept")
	assert.Equal(t, "", r.keys[sh][dimIP]["198.51.100.0/24"].extra, "the prefix isn't stored as the country")
	assert.Equal(t, int64(3), r.keys[sh][dimPage]["/"].hits)
}
