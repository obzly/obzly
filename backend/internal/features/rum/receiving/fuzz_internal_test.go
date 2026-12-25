package rum_receiving

import (
	"testing"
	"time"

	rum_core "obzly/internal/features/rum/core"

	"github.com/google/uuid"
)

func Fuzz_ToRows_AnyBody_NeverPanics(f *testing.F) {
	f.Add([]byte(`{"v":1,"now":1700000000000,"sid":"0123456789abcdef0123456789abcdef","events":[` + validEvent + `]}`))
	f.Add([]byte(`{"v":1,"now":1,"sid":"0123456789abcdef0123456789abcdef","events":[{"t":"error","at":1,` +
		`"vid":"0123456789abcdef","msg":"https://a@b/c?d 1234567","stack":"at f (https://a/b.js:1:2)\n@:1:1"}]}`))
	app := &rum_core.App{ID: uuid.New(), ProjectID: uuid.New(), Name: "Contoso"}
	f.Fuzz(func(t *testing.T, body []byte) {
		request, err := decode(body)
		if err != nil {
			return
		}
		now := time.Now().UTC()
		rows, invalid := toRows(app, request, visitor{}, now)
		if len(rows)+invalid != len(request.Events) {
			t.Fatalf("%d rows and %d invalid of %d events", len(rows), invalid, len(request.Events))
		}
		for _, row := range rows {
			if row.Timestamp.After(now) || row.Timestamp.Before(now.Add(-rum_core.MaxEventAge)) {
				t.Fatalf("event at %s", row.Timestamp)
			}
		}
	})
}
