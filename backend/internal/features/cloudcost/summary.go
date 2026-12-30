package cloudcost

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"obzly/internal/storage"
	"obzly/internal/synthetics/spec"
)

const (
	summaryDays = 90
)

type DailyPoint struct {
	Day       string  `json:"day"`
	Amount    float64 `json:"amount"`
	Estimated bool    `json:"estimated,omitempty"`
}

// CurrencySummary is one currency's month so far, last month and the last summaryDays days.
type CurrencySummary struct {
	Currency          string  `json:"currency"`
	MonthToDate       float64 `json:"monthToDate"`
	LastMonth         float64 `json:"lastMonth"`
	LastMonthSameDays float64 `json:"lastMonthSameDays"`
	// LastMonthFinal: no day of last month is estimated any more and every source that
	// delivered it has finalised it, so it won't change.
	LastMonthFinal bool `json:"lastMonthFinal"`
	// Compared: this month against last month over the days that are complete in both; nil when no
	// day of this month is yet, or some weren't delivered.
	Compared *MonthComparison `json:"compared,omitempty"`
	// Forecast is where the month is heading, worked out per connection as ForecastMethod says: the
	// provider's forecast, the last days' average (run-rate), or mixed. Nil when some connection has
	// cost this month but neither.
	Forecast       *float64     `json:"forecast,omitempty"`
	ForecastMethod string       `json:"forecastMethod,omitempty"`
	Daily          []DailyPoint `json:"daily"`
}

// MonthComparison is the cost of a month's first days up to Through, and of the same days of the
// month before.
type MonthComparison struct {
	Through     string  `json:"through"`
	MonthToDate float64 `json:"monthToDate"`
	LastMonth   float64 `json:"lastMonth"`
}

// SourceStatus is what one connection's source last delivered.
type SourceStatus struct {
	ProjectID      uuid.UUID `json:"projectId"`
	ConnectionID   uuid.UUID `json:"connectionId"`
	ConnectionName string    `json:"connectionName"`
	Provider       string    `json:"provider"`
	Source         string    `json:"source"`
	FromDay        *string   `json:"from,omitempty"`
	ToDay          *string   `json:"to,omitempty"`
	FinalThrough   *string   `json:"finalThrough,omitempty"`
	CoveredFrom    *string   `json:"coveredFrom,omitempty"`
	CoveredTo      *string   `json:"coveredTo,omitempty"`
	// Missing: first and last days between CoveredFrom and CoveredTo that never arrived.
	Missing []dayRange `json:"missing,omitempty" gorm:"-"`

	Covered     dayRanges  `json:"-"`
	Rows        int        `json:"rows"`
	DeliveredAt time.Time  `json:"deliveredAt"`
	ForecastAt  *time.Time `json:"forecastAt,omitempty"`
	// Retired: the connection was deleted or no longer reads cost here; Removing: an admin had its
	// data removed and that is under way.
	Retired  bool `json:"retired,omitempty"`
	Removing bool `json:"removing,omitempty"`
}

type SummaryDTO struct {
	Today         string            `json:"today"`
	Currencies    []CurrencySummary `json:"currencies"`
	Sources       []SourceStatus    `json:"sources"`
	OpenAnomalies int64             `json:"openAnomalies"`
}

// ResourceCost is one resource's cost from the exports (the billing APIs have no single-resource
// cost), by day and by charge category.
type ResourceCost struct {
	Currency string             `json:"currency"`
	Days     []DailyPoint       `json:"days"`
	Total    float64            `json:"total"`
	ByCharge map[string]float64 `json:"byCharge"`
}

type ResourceCostDTO struct {
	Keys       []string       `json:"keys"`
	Currencies []ResourceCost `json:"currencies"`
	// Covered: some export delivered these days for a connection of these projects.
	Covered bool `json:"covered"`
}

func (s *Service) Summary(ctx context.Context, projects []uuid.UUID) (*SummaryDTO, error) {
	today := utcDay(s.now())
	monthStart := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	lastStart := monthStart.AddDate(0, -1, 0)
	lastEnd := monthStart.AddDate(0, 0, -1)
	lastSameEnd := lastStart.AddDate(0, 0, today.Day()-1)
	if lastSameEnd.Month() != lastStart.Month() {
		lastSameEnd = monthStart.AddDate(0, 0, -1)
	}
	from := today.AddDate(0, 0, -summaryDays+1)
	if lastStart.Before(from) {
		from = lastStart
	}
	db := storage.GetDb().WithContext(ctx)
	var rows []struct {
		ConnectionID uuid.UUID
		Day          time.Time
		Currency     string
		Amount       float64
		Estimated    bool
	}
	if err := db.Raw(`SELECT connection_id, day, currency, SUM(effective)::float8 AS amount,
			bool_or(estimated) AS estimated
		FROM cloud_cost_daily WHERE project_id IN ? AND day BETWEEN ? AND ? GROUP BY 1, 2, 3 ORDER BY 2`,
		projects, from.Format(dayLayout), today.Format(dayLayout)).Scan(&rows).Error; err != nil {
		return nil, err
	}
	byCurrency := map[string]*CurrencySummary{}
	costs := map[string]connectionCosts{}
	dailyFrom := today.AddDate(0, 0, -summaryDays+1)
	for _, row := range rows {
		day := utcDay(row.Day)
		summary := byCurrency[row.Currency]
		if summary == nil {
			summary = &CurrencySummary{Currency: row.Currency, Daily: []DailyPoint{}}
			byCurrency[row.Currency] = summary
			costs[row.Currency] = connectionCosts{}
		}
		costs[row.Currency].add(row.ConnectionID, day, row.Amount)
		switch {
		case !day.Before(monthStart):
			summary.MonthToDate += row.Amount
		case !day.Before(lastStart):
			summary.LastMonth += row.Amount
			if !day.After(lastSameEnd) {
				summary.LastMonthSameDays += row.Amount
			}
		}
		if !day.Before(dailyFrom) {
			text := day.Format(dayLayout)
			if n := len(summary.Daily); n > 0 && summary.Daily[n-1].Day == text {
				summary.Daily[n-1].Amount += row.Amount
				summary.Daily[n-1].Estimated = summary.Daily[n-1].Estimated || row.Estimated
			} else {
				summary.Daily = append(summary.Daily,
					DailyPoint{Day: text, Amount: row.Amount, Estimated: row.Estimated})
			}
		}
	}
	delivered, err := s.deliveredDays(ctx, projects, Filters{}, false, lastStart, today)
	if err != nil {
		return nil, err
	}
	forecasts, err := s.monthForecasts(ctx, projects, s.now())
	if err != nil {
		return nil, err
	}
	for currency := range forecasts {
		if byCurrency[currency] == nil {
			byCurrency[currency] = &CurrencySummary{Currency: currency, Daily: []DailyPoint{}}
		}
	}
	for currency, summary := range byCurrency {
		summary.Compared = compareMonths(delivered, costs[currency], today)
		if month := projectMonth(delivered, costs[currency], forecasts[currency], today); month.known {
			summary.Forecast, summary.ForecastMethod = &month.amount, month.method
		}
	}
	var settled []struct {
		Currency  string
		Estimated bool
		Final     bool
	}
	if err := db.Raw(`SELECT d.currency, bool_or(d.estimated) AS estimated,
			bool_and(COALESCE(s.final_through >= ?, false)) AS final
		FROM (SELECT project_id, connection_id, source, currency, bool_or(estimated) AS estimated
			FROM cloud_cost_daily WHERE project_id IN ? AND day BETWEEN ? AND ? GROUP BY 1, 2, 3, 4) d
		LEFT JOIN cloud_cost_sources s ON s.project_id = d.project_id AND s.connection_id = d.connection_id
			AND s.source = d.source
		GROUP BY 1`, lastEnd.Format(dayLayout), projects, lastStart.Format(dayLayout), lastEnd.Format(dayLayout)).
		Scan(&settled).Error; err != nil {
		return nil, err
	}
	for _, row := range settled {
		if summary := byCurrency[row.Currency]; summary != nil {
			summary.LastMonthFinal = row.Final && !row.Estimated
		}
	}
	result := &SummaryDTO{Today: today.Format(dayLayout), Currencies: []CurrencySummary{}}
	for _, currency := range sortedKeys(byCurrency) {
		result.Currencies = append(result.Currencies, *byCurrency[currency])
	}
	sources, err := s.Sources(ctx, projects)
	if err != nil {
		return nil, err
	}
	result.Sources = sources
	// The same days the list of anomalies shows.
	err = db.Model(&Anomaly{}).Where("project_id IN ? AND status = 'open' AND day >= ?", projects,
		today.AddDate(0, 0, -summaryDays+1).Format(dayLayout)).Count(&result.OpenAnomalies).Error
	return result, err
}

// Sources is what each connection's sources last delivered.
func (s *Service) Sources(ctx context.Context, projects []uuid.UUID) ([]SourceStatus, error) {
	var sources []SourceStatus
	err := storage.GetDb().WithContext(ctx).Raw(`SELECT s.project_id, s.connection_id, s.connection_name, s.provider,
			s.source, to_char(s.from_day, 'YYYY-MM-DD') AS from_day, to_char(s.to_day, 'YYYY-MM-DD') AS to_day,
			to_char(s.final_through, 'YYYY-MM-DD') AS final_through,
			to_char(s.covered_from, 'YYYY-MM-DD') AS covered_from, to_char(s.covered_to, 'YYYY-MM-DD') AS covered_to,
			s.covered, s.rows, s.delivered_at,
			(SELECT max(f.updated_at) FROM cloud_cost_forecasts f WHERE f.project_id = s.project_id
				AND f.connection_id = s.connection_id) AS forecast_at,
			r.connection_id IS NOT NULL AS retired, COALESCE(r.remove_all, FALSE) AS removing
		FROM cloud_cost_sources s LEFT JOIN cloud_cost_retired r ON r.project_id = s.project_id
			AND r.connection_id = s.connection_id
		WHERE s.project_id IN ? ORDER BY lower(s.connection_name), s.source`,
		projects).Scan(&sources).Error
	if sources == nil {
		sources = []SourceStatus{}
	}
	for i := range sources {
		sources[i].Missing = sources[i].Covered.gaps()
	}
	return sources, err
}

// Resource is the cost of the resource named by key over the last days, from exports.
func (s *Service) Resource(ctx context.Context, projects []uuid.UUID, key string, days int) (*ResourceCostDTO, error) {
	days = min(max(days, 1), 366)
	today := utcDay(s.now())
	from := today.AddDate(0, 0, -days+1)
	keys := resourceKeys(key)
	db := storage.GetDb().WithContext(ctx)
	var rows []struct {
		Day            time.Time
		Currency       string
		ChargeCategory string
		Amount         float64
		Estimated      bool
	}
	if err := db.Raw(`SELECT day, currency, charge_category, SUM(effective)::float8 AS amount,
			bool_or(estimated) AS estimated FROM cloud_cost_daily
		WHERE project_id IN ? AND source = 'export' AND resource IN ? AND day BETWEEN ? AND ?
		GROUP BY 1, 2, 3 ORDER BY 1`, projects, keys, from.Format(dayLayout), today.Format(dayLayout)).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	byCurrency := map[string]*ResourceCost{}
	dayIndex := map[string]map[string]int{}
	for _, row := range rows {
		cost := byCurrency[row.Currency]
		if cost == nil {
			cost = &ResourceCost{Currency: row.Currency, ByCharge: map[string]float64{}}
			byCurrency[row.Currency] = cost
			dayIndex[row.Currency] = map[string]int{}
		}
		day := utcDay(row.Day).Format(dayLayout)
		i, ok := dayIndex[row.Currency][day]
		if !ok {
			cost.Days = append(cost.Days, DailyPoint{Day: day})
			i = len(cost.Days) - 1
			dayIndex[row.Currency][day] = i
		}
		cost.Days[i].Amount += row.Amount
		cost.Days[i].Estimated = cost.Days[i].Estimated || row.Estimated
		cost.Total += row.Amount
		cost.ByCharge[firstNonEmpty(row.ChargeCategory, "Usage")] += row.Amount
	}
	result := &ResourceCostDTO{Keys: keys, Currencies: []ResourceCost{}}
	for _, currency := range sortedKeys(byCurrency) {
		result.Currencies = append(result.Currencies, *byCurrency[currency])
	}
	// Only an export of the resource's own cloud can have it: an AWS export says nothing about an
	// Azure VM.
	var covered int64
	err := db.Raw(`SELECT count(*) FROM cloud_cost_sources WHERE project_id IN ? AND source = 'export'
		AND provider = ? AND covered_to >= ?`, projects, resourceProvider(keys[0]), from.Format(dayLayout)).
		Scan(&covered).Error
	result.Covered = covered > 0
	return result, err
}

var (
	awsInstanceARN = regexp.MustCompile(`^arn:aws[a-z-]*:ec2:[^:]*:\d{12}:instance/(i-[0-9a-f]+)$`)
	// awsEC2ResourceARN: volumes, Elastic IPs and the like, which billing names by their ID.
	awsEC2ResourceARN = regexp.MustCompile(`^arn:aws[a-z-]*:ec2:[^:]*:\d{12}:[a-z-]+/([a-z]+-[0-9a-f]+)$`)
)

// resourceKeys are the ways billing names a resource inventory knows by its cloud ID: an EC2
// instance by its ID, an S3 bucket by its name, an Azure resource by its lowercased ID.
func resourceKeys(key string) []string {
	key = strings.TrimSpace(key)
	keys := []string{key}
	if strings.HasPrefix(strings.ToLower(key), "/subscriptions/") {
		return []string{strings.ToLower(key)}
	}
	if match := awsInstanceARN.FindStringSubmatch(key); match != nil {
		keys = append(keys, match[1])
	} else if match := awsEC2ResourceARN.FindStringSubmatch(key); match != nil {
		keys = append(keys, match[1])
	}
	if bucket, ok := strings.CutPrefix(key, "arn:aws:s3:::"); ok && bucket != "" {
		keys = append(keys, bucket)
	}
	return keys
}

// resourceProvider tells an Azure resource ID (/subscriptions/...) from an AWS ARN or ID.
func resourceProvider(key string) string {
	if strings.HasPrefix(key, "/subscriptions/") {
		return spec.ProviderAzure
	}
	return spec.ProviderAWS
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
