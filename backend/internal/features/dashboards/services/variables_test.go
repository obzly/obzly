package dashboards_services

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	dashboards_dto "obzly/internal/features/dashboards/dto"
	dashboards_models "obzly/internal/features/dashboards/models"
	logs_core "obzly/internal/features/logs/core"
	"obzly/internal/query/resultcache"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	wafService = `{"type":"condition","condition":{"field":"service_name","operator":"equals","value":"aws-waf-eu"}}`
	wafBlocked = `{"type":"condition","condition":{"field":"action","operator":"equals","value":"BLOCK"}}`
	wafACL     = `{"type":"condition","condition":{"field":"webaclId","operator":"equals","value":"${webacl}"}}`
)

func group(operator string, children ...string) string {
	out := `{"type":"logical","logic":{"operator":"` + operator + `","children":[`
	for i, child := range children {
		if i > 0 {
			out += ","
		}
		out += child
	}
	return out + `]}}`
}

func queryOf(t *testing.T, text string) *logs_core.QueryNode {
	t.Helper()
	var query *logs_core.QueryNode
	require.NoError(t, json.Unmarshal([]byte(text), &query))
	return query
}

// The same cases as dashboardVariables.test.ts: the browser and the Site must
// make the same query of a dashboard nobody has picked a value on.
func Test_WithoutUnsetConditions_LeavesOutOnlyConditionsOnUnsetVariables(t *testing.T) {
	for name, tc := range map[string]struct{ saved, want string }{
		"alone":            {wafACL, `null`},
		"one left":         {group("and", wafService, wafACL), wafService},
		"two left":         {group("and", wafService, wafBlocked, wafACL), group("and", wafService, wafBlocked)},
		"nested":           {group("and", wafService, group("or", wafACL)), wafService},
		"negated":          {group("and", wafService, group("not", wafACL)), wafService},
		"negation kept":    {group("and", group("not", wafBlocked), wafACL), group("not", wafBlocked)},
		"nothing to leave": {group("and", wafService), group("and", wafService)},
		"other text": {
			`{"type":"condition","condition":{"field":"message","operator":"contains","value":"${HOME}"}}`,
			`{"type":"condition","condition":{"field":"message","operator":"contains","value":"${HOME}"}}`},
		"part of a value": {
			`{"type":"condition","condition":{"field":"host","operator":"equals","value":"a-${webacl}"}}`,
			`{"type":"condition","condition":{"field":"host","operator":"equals","value":"a-${webacl}"}}`},
		"list of unset": {
			`{"type":"condition","condition":{"field":"webaclId","operator":"in","value":["${webacl}"]}}`, `null`},
		"list with a value": {
			`{"type":"condition","condition":{"field":"webaclId","operator":"in","value":["${webacl}","x"]}}`,
			`{"type":"condition","condition":{"field":"webaclId","operator":"in","value":["${webacl}","x"]}}`},
	} {
		t.Run(name, func(t *testing.T) {
			saved := queryOf(t, tc.saved)
			got, err := json.Marshal(WithoutUnsetConditions(saved, map[string]bool{"webacl": true}))
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
			after, err := json.Marshal(saved)
			require.NoError(t, err)
			assert.JSONEq(t, tc.saved, string(after), "the saved query is left as it is")
		})
	}
}

// A kept-fast dashboard with a variable is warmed as it opens, under the keys
// the browser's own requests get.
func Test_Warmer_DashboardWithAnUnsetVariable_WarmsWhatTheBrowserAsksFor(t *testing.T) {
	const sql = "SELECT count(*) AS requests FROM logs"
	projectID := uuid.New()
	dashboard := func(defaultValue string) *dashboards_models.Dashboard {
		return &dashboards_models.Dashboard{ID: uuid.New(), ProjectID: projectID,
			Variables: dashboards_models.Variables{{Key: "webacl", Source: dashboards_models.VariableSourceLogField,
				LogFieldName: "webaclId", DefaultValue: defaultValue}},
			Tabs: dashboards_models.Tabs{{Panels: dashboards_models.Panels{
				{ID: "blocked", Type: dashboards_models.PanelTypeRankedList, GroupField: "action", Limit: 5,
					Query: queryOf(t, group("and", wafService, wafBlocked, wafACL))},
				{ID: "sql", Type: dashboards_models.PanelTypeStat, Source: dashboards_models.PanelSourceLogsSQL,
					SQL: sql, Query: queryOf(t, group("and", wafService, wafACL))},
			}}},
		}
	}
	var logRequests []*logs_core.AggregationRequestDTO
	var sqlKeys []string
	now := time.Date(2026, 12, 15, 10, 5, 2, 0, time.UTC)
	warmerOf := func(d *dashboards_models.Dashboard) *Warmer {
		logRequests, sqlKeys = nil, nil
		return &Warmer{
			dashboards: keptWarm{d},
			aggregate: func(_ context.Context, _ uuid.UUID, request *logs_core.AggregationRequestDTO) error {
				logRequests = append(logRequests, request)
				return nil
			},
			now: func() time.Time { return now },
			log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			shared: func(_ context.Context, id uuid.UUID, request *dashboards_dto.PanelQueryRequestDTO) (time.Duration, error) {
				_, key, _ := sharedPanelEntry(id, request)
				sqlKeys = append(sqlKeys, key)
				return time.Second, nil
			},
			costs: memoryWarmCosts{}, sharedBudget: time.Minute,
		}
	}

	w := warmerOf(dashboard(""))
	require.NoError(t, w.WarmOnce(context.Background()))
	require.NoError(t, w.WarmSharedOnce(context.Background()))

	require.Len(t, logRequests, 1)
	// The query is part of the hour cache's key, so it has to be the same JSON.
	assert.Equal(t, resultcache.Key("q", projectID, queryOf(t, group("and", wafService, wafBlocked))),
		resultcache.Key("q", projectID, logRequests[0].Query))
	from := now.Add(-24 * time.Hour)
	_, asked, _ := sharedPanelEntry(projectID, &dashboards_dto.PanelQueryRequestDTO{
		Panel: dashboards_models.Panel{ID: "sql", Type: dashboards_models.PanelTypeStat,
			Source: dashboards_models.PanelSourceLogsSQL, SQL: sql, Query: queryOf(t, wafService)},
		TimeRange: &logs_core.TimeRangeDTO{From: &from, To: &now},
	})
	assert.Equal(t, []string{asked}, sqlKeys)

	w = warmerOf(dashboard("arn"))
	require.NoError(t, w.WarmOnce(context.Background()))
	require.NoError(t, w.WarmSharedOnce(context.Background()))
	assert.Empty(t, logRequests, "a variable with a default opens on that value")
	assert.Empty(t, sqlKeys)
}
