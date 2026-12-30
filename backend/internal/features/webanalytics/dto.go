package webanalytics

import "time"

// ReportDTO is a Web analytics report for one range: closed hours from
// rollups merged with the live part read from raw logs.
type ReportDTO struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
	// BucketSeconds is the width of a Series bucket.
	BucketSeconds int64         `json:"bucketSeconds"`
	Rollups       RollupInfoDTO `json:"rollups"`
	Live          LiveInfoDTO   `json:"live"`
	Sources       []SourceDTO   `json:"sources"`
	Selected      []string      `json:"selected"`
	Hosts         []HostDTO     `json:"hosts"`
	Totals        TotalsDTO     `json:"totals"`
	// Previous is the period before, rounded to whole hours; only Comparison
	// tells a change, as Totals has the hour in progress.
	Previous    *TotalsDTO     `json:"previous"`
	Comparison  *ComparisonDTO `json:"comparison"`
	Summaries   SummariesDTO   `json:"summaries"`
	Series      []BucketDTO    `json:"series"`
	Heatmap     []HourCountDTO `json:"heatmap"`
	Panels      PanelsDTO      `json:"panels"`
	Geo         GeoDTO         `json:"geo"`
	IPMode      string         `json:"ipMode"`
	ExcludeBots bool           `json:"excludeBots"`
}

// ComparisonDTO compares the range's closed hours with the same hours of the
// period before: 24 hours earlier for the last 24 hours, 7 days for the last
// 7. The hour in progress would always look like a drop, and an hour that
// isn't summarised on one side is left out on both. Ranges under 2 hours
// compare whole minutes or 5 minutes. Nil when too few hours can be compared.
type ComparisonDTO struct {
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	PreviousFrom time.Time `json:"previousFrom"`
	PreviousTo   time.Time `json:"previousTo"`
	// Hours is how many whole hours each side has (0 for ranges under 2
	// hours); fewer than From to To when some aren't summarised.
	Hours    int       `json:"hours"`
	Current  TotalsDTO `json:"current"`
	Previous TotalsDTO `json:"previous"`
}

// SummariesDTO says whether the project's hours are summarised.
type SummariesDTO struct {
	Enabled bool `json:"enabled"`
	// Until is when they stop unless someone opens the report again.
	Until *time.Time `json:"until"`
	// Started: opening this report started them (again).
	Started bool `json:"started"`
}

// RollupInfoDTO says which part of the range came from stored rollups.
type RollupInfoDTO struct {
	// Used is false for ranges under 2 hours, read entirely from raw logs.
	Used  bool       `json:"used"`
	Hours int        `json:"hours"`
	From  *time.Time `json:"from"`
	To    *time.Time `json:"to"`
	// LastBuiltAt is the newest build among the hours used.
	LastBuiltAt *time.Time `json:"lastBuiltAt"`
	// Missing hours in the range are not summarised yet (the worker is
	// backfilling) and not in the report.
	Missing int `json:"missing"`
}

// LiveInfoDTO describes the part read from raw logs now.
type LiveInfoDTO struct {
	From       time.Time `json:"from"`
	To         time.Time `json:"to"`
	Rows       int64     `json:"rows"`
	DurationMs int64     `json:"durationMs"`
	Cached     bool      `json:"cached"`
	// Partial: part of the range couldn't be read in time (or at all); the
	// counts leave it out.
	Partial bool `json:"partial"`
}

// SourceDTO is one access-log source (after merges) with its share of the
// range's requests.
type SourceDTO struct {
	Key          string            `json:"key"`
	Name         string            `json:"name"`
	DefaultName  string            `json:"defaultName"`
	IdentifiedBy string            `json:"identifiedBy"`
	Identity     []AttributeDTO    `json:"identity"`
	Kind         string            `json:"kind"`
	Format       string            `json:"format"`
	Fields       map[string]string `json:"fields"`
	// AllFields has every name each field was read from, the most used first,
	// and under "forwarded" those a visitor's address behind a proxy came from.
	AllFields    map[string][]string `json:"allFields"`
	Where        string              `json:"where"`
	Hosts        []string            `json:"hosts"`
	Requests     int64               `json:"requests"`
	Share        float64             `json:"share"`
	HasBytes     bool                `json:"hasBytes"`
	HasReferrer  bool                `json:"hasReferrer"`
	HasUserAgent bool                `json:"hasUserAgent"`
	HasDuration  bool                `json:"hasDuration"`
	HasTLS       bool                `json:"hasTls"`
	// PrivateClients: most client addresses are private and no forwarded one
	// is logged, so they are a load balancer's, not the visitors'.
	PrivateClients bool `json:"privateClients"`
	// CountInTotals: counted when no source is picked.
	CountInTotals bool `json:"countInTotals"`
	// MergedFrom lists the keys of sources merged into this one.
	MergedFrom []string `json:"mergedFrom"`
	// Merged says what those sources' logs are identified by.
	Merged     []MergedSourceDTO `json:"merged"`
	MergedInto string            `json:"mergedInto,omitempty"`
	FirstSeen  time.Time         `json:"firstSeen"`
	LastSeen   time.Time         `json:"lastSeen"`
}

// MergedSourceDTO is a source counted as another one.
type MergedSourceDTO struct {
	Key          string         `json:"key"`
	IdentifiedBy string         `json:"identifiedBy"`
	Identity     []AttributeDTO `json:"identity"`
}

type AttributeDTO struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type HostDTO struct {
	Host     string `json:"host"`
	Requests int64  `json:"requests"`
}

// TotalsDTO: Visitors is nil when no selected source logs client addresses;
// P95Ms is nil when none logs a duration. PageViews (pages opened, without
// static files, crawlers left out of lists, redirects and errors) is nil
// when the range has hours summarised before they were counted.
type TotalsDTO struct {
	Requests int64  `json:"requests"`
	Visitors *int64 `json:"visitors"`
	Failed   int64  `json:"failed"`
	NotFound int64  `json:"notFound"`
	Bytes    int64  `json:"bytes"`
	// BytesKnown is false when no selected source logs a response size.
	BytesKnown      bool     `json:"bytesKnown"`
	BotRequests     int64    `json:"botRequests"`
	P95Ms           *float64 `json:"p95Ms"`
	DurationSources []string `json:"durationSources"`
	PageViews       *int64   `json:"pageViews"`
}

type BucketDTO struct {
	Start    time.Time `json:"start"`
	Live     bool      `json:"live"`
	Requests int64     `json:"requests"`
	Status2  int64     `json:"status2xx"`
	Status3  int64     `json:"status3xx"`
	Status4  int64     `json:"status4xx"`
	Status5  int64     `json:"status5xx"`
	Other    int64     `json:"other"`
	Bytes    int64     `json:"bytes"`
	Visitors int64     `json:"visitors"`
}

type HourCountDTO struct {
	Hour     time.Time `json:"hour"`
	Requests int64     `json:"requests"`
}

// RowDTO is one top-list row. Visitors is nil for lists without them.
type RowDTO struct {
	Key       string     `json:"key"`
	Hits      int64      `json:"hits"`
	Visitors  *int64     `json:"visitors,omitempty"`
	Bytes     int64      `json:"bytes"`
	Errors5xx int64      `json:"errors5xx"`
	LastSeen  *time.Time `json:"lastSeen,omitempty"`
	Tag       string     `json:"tag,omitempty"`
	Country   string     `json:"country,omitempty"`
}

type PanelsDTO struct {
	Pages     []RowDTO `json:"pages"`
	NotFound  []RowDTO `json:"notFound"`
	Static    []RowDTO `json:"static"`
	Referrers []RowDTO `json:"referrers"`
	IPs       []RowDTO `json:"ips"`
	Browsers  []RowDTO `json:"browsers"`
	Systems   []RowDTO `json:"systems"`
	Devices   []RowDTO `json:"devices"`
	Countries []RowDTO `json:"countries"`
	VHosts    []RowDTO `json:"vhosts"`
	Methods   []RowDTO `json:"methods"`
	Protocols []RowDTO `json:"protocols"`
	TLS       []RowDTO `json:"tls"`
	Status    []RowDTO `json:"status"`
	// Crawlers by name; hours summarised before v1.3.11 have none.
	Crawlers []RowDTO `json:"crawlers"`
}

// GeoDTO: country lookups and the attribution DB-IP's licence requires.
type GeoDTO struct {
	Enabled      bool   `json:"enabled"`
	Available    bool   `json:"available"`
	DatabaseType string `json:"databaseType,omitempty"`
	Attribution  string `json:"attribution"`
	Error        string `json:"error,omitempty"`
}

// SettingsDTO is the settings drawer: the editable settings plus how the
// rollups are doing.
type SettingsDTO struct {
	IPMode           string           `json:"ipMode"`
	RetentionDays    int              `json:"retentionDays"`
	LogRetentionDays int              `json:"logRetentionDays"`
	ExcludeBots      bool             `json:"excludeBots"`
	StaticExtensions string           `json:"staticExtensions"`
	GeoEnabled       bool             `json:"geoEnabled"`
	Geo              GeoDTO           `json:"geo"`
	Sources          []SourceDTO      `json:"sources"`
	Build            *BuildDTO        `json:"build"`
	Storage          StorageDTO       `json:"storage"`
	Schema           []SchemaFieldDTO `json:"schema"`
	CanManage        bool             `json:"canManage"`
	BuildDelayMin    int              `json:"buildDelayMinutes"`
	// BuildEnabled is the switch for summarising hours; SummariesUntil is
	// when they stop by themselves unless someone opens the report.
	BuildEnabled   bool       `json:"buildEnabled"`
	SummariesUntil *time.Time `json:"summariesUntil"`
	// FailedHours couldn't be summarised yet and wait for another try.
	FailedHours int `json:"failedHours"`
}

type BuildDTO struct {
	Hour       time.Time `json:"hour"`
	BuiltAt    time.Time `json:"builtAt"`
	DurationMs int64     `json:"durationMs"`
	RowsRead   int64     `json:"rowsRead"`
}

type StorageDTO struct {
	Hours int64 `json:"hours"`
	Bytes int64 `json:"bytes"`
}

// SchemaFieldDTO is one normalized field and the names it's read from.
type SchemaFieldDTO struct {
	Name    string   `json:"name"`
	Label   string   `json:"label"`
	Aliases []string `json:"aliases"`
}

// UpdateSettingsDTO: nil fields are left as they are.
type UpdateSettingsDTO struct {
	IPMode           *string           `json:"ipMode"`
	RetentionDays    *int              `json:"retentionDays"`
	ExcludeBots      *bool             `json:"excludeBots"`
	StaticExtensions *string           `json:"staticExtensions"`
	GeoEnabled       *bool             `json:"geoEnabled"`
	BuildEnabled     *bool             `json:"buildEnabled"`
	Sources          []UpdateSourceDTO `json:"sources"`
}

// UpdateSourceDTO renames a source ("" restores its default name) or merges
// it into another ("" un-merges), or leaves it out of totals.
type UpdateSourceDTO struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	MergedInto string `json:"mergedInto"`
	// CountInTotals nil leaves it as it is.
	CountInTotals *bool `json:"countInTotals"`
}
