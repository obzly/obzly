package rum_reports

import (
	"cmp"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"obzly/internal/util/sketch"
)

// Dimensions a range is broken down by, and filtered on. dimAll has one key, "".
const (
	dimAll     = "all"
	dimPage    = "page"
	dimBrowser = "browser"
	dimDevice  = "device"
	dimCountry = "country"
	dimRelease = "release"
)

// Vitals, as indexes of cell.vitals.
const (
	vitalLCP = iota
	vitalINP
	vitalCLS
	vitalFCP
	vitalTTFB
	vitalCount
)

const (
	maxPages    = 100
	maxErrors   = 100
	maxRequests = 50
	maxElements = 5

	// totalPrecision: about 1.6% error for an app's sessions; keyPrecision:
	// about 6.5% for one page's or browser's, which are most of a row's size.
	totalPrecision = 12
	keyPrecision   = 8

	// clsScale: CLS is counted in ten-thousandths, so every vital is a whole
	// number and a sketch has at most a few hundred buckets.
	clsScale = 10_000
)

// dimLimits: keys kept per app and bucket; the rest are counted as "other".
var dimLimits = map[string]int{
	dimAll: 1, dimPage: maxPages, dimBrowser: 20, dimDevice: 10, dimCountry: 50, dimRelease: 30,
}

// breakdownDims are the dimensions stored beside the total; pages have their
// own part, because they are most of the size.
var (
	breakdownDims = []string{dimBrowser, dimDevice, dimCountry, dimRelease}
	allDims       = append([]string{dimAll, dimPage}, breakdownDims...)
)

// vitalDist: percentiles within 2%, and few exact values, so a page nobody
// visits takes a few bytes.
var vitalDist = sketch.NewDistSpec(16, 0.02)

// counter is a distinct count of sessions: exact until it is merged.
type counter struct {
	exact  int64
	merged bool
	hll    *sketch.HLL
}

// vital is one Web Vital's measurements; needs is "needs improvement".
type vital struct {
	good, needs, poor int64
	dist              *sketch.Dist
}

// cell is everything counted for one key of a dimension.
type cell struct {
	views, errors, requests, failed int64
	sessions, errorSessions         counter
	vitals                          [vitalCount]vital
}

type dimension struct {
	keys map[string]*cell
	// other is what the keys left out add up to (nil: none were).
	other *cell
}

type errorGroup struct {
	Name     string `json:"n,omitempty"`
	Message  string `json:"m,omitempty"`
	Page     string `json:"p,omitempty"`
	Count    int64  `json:"c"`
	FirstMs  int64  `json:"f"`
	LastMs   int64  `json:"l"`
	sessions counter
	// peak is the count of the bucket Page was taken from.
	peak int64
}

type requestGroup struct {
	Method  string `json:"m"`
	URL     string `json:"u"`
	Calls   int64  `json:"c"`
	Failed  int64  `json:"f,omitempty"`
	TraceID string `json:"t,omitempty"`
	TraceMs int64  `json:"a,omitempty"`
	// TraceFailed: the trace is of a failed call, which beats a newer one of
	// a call that worked.
	TraceFailed bool `json:"x,omitempty"`
	duration    *sketch.Dist
}

// state is one app's events over some time, in a form that can be merged.
type state struct {
	dims   map[string]*dimension
	errors map[string]*errorGroup
	// errorsCut: a merged part listed as many errors as one can, so it may
	// have left others out.
	errorsCut bool
	requests  map[string]*requestGroup
	// series, lcpParts and elements come from raw reads only.
	series map[int64]*cell
	// unknown are the chart's buckets without data to tell.
	unknown  map[time.Time]bool
	lcpParts [4]*sketch.Dist
	elements map[string]int64
}

func newState() *state {
	return &state{dims: map[string]*dimension{}, errors: map[string]*errorGroup{}, requests: map[string]*requestGroup{},
		series: map[int64]*cell{}, unknown: map[time.Time]bool{}, elements: map[string]int64{}}
}

func (s *state) dim(name string) *dimension {
	d := s.dims[name]
	if d == nil {
		d = &dimension{keys: map[string]*cell{}}
		s.dims[name] = d
	}
	return d
}

// total is the state's one dimAll cell (never nil).
func (s *state) total() *cell {
	if c := s.dim(dimAll).keys[""]; c != nil {
		return c
	}
	return newCell(dimAll)
}

func precisionOf(dim string) uint8 {
	if dim == dimAll {
		return totalPrecision
	}
	return keyPrecision
}

func newCell(dim string) *cell {
	return &cell{sessions: newCounter(precisionOf(dim)), errorSessions: newCounter(precisionOf(dim))}
}

func newCounter(precision uint8) counter {
	return counter{hll: sketch.NewHLL(precision)}
}

func (c *counter) count() int64 {
	if !c.merged {
		return c.exact
	}
	return c.hll.Estimate()
}

func (c *counter) merge(other *counter) {
	if other.exact == 0 && !other.merged {
		return
	}
	if c.exact == 0 && !c.merged {
		c.exact, c.merged = other.exact, other.merged
	} else {
		c.merged = true
	}
	c.hll.Merge(other.hll)
}

func (v *vital) merge(other *vital) {
	v.good += other.good
	v.needs += other.needs
	v.poor += other.poor
	v.dist = vitalDist.Merge(v.dist, other.dist)
}

func (v *vital) count() int64 { return v.good + v.needs + v.poor }

// p75 is nil when nothing was measured.
func (v *vital) p75(scale float64) *float64 { return p75Of(v.dist, scale) }

func p75Of(d *sketch.Dist, scale float64) *float64 {
	if d.Empty() {
		return nil
	}
	value := vitalDist.Quantile(d, 0.75) / scale
	return &value
}

func (c *cell) merge(other *cell) {
	c.views += other.views
	c.errors += other.errors
	c.requests += other.requests
	c.failed += other.failed
	c.sessions.merge(&other.sessions)
	c.errorSessions.merge(&other.errorSessions)
	for i := range c.vitals {
		c.vitals[i].merge(&other.vitals[i])
	}
}

func (d *dimension) merge(name string, other *dimension) {
	for key, c := range other.keys {
		d.add(name, key, c)
	}
	if other.other != nil {
		d.addOther(name, other.other)
	}
}

func (d *dimension) add(name, key string, c *cell) {
	if d.keys[key] == nil {
		d.keys[key] = newCell(name)
	}
	d.keys[key].merge(c)
}

func (d *dimension) addOther(name string, c *cell) {
	if d.other == nil {
		d.other = newCell(name)
	}
	d.other.merge(c)
}

// ranked are the keys, most viewed first.
func (d *dimension) ranked() []string {
	keys := make([]string, 0, len(d.keys))
	for key := range d.keys {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(d.keys[b].views, d.keys[a].views), strings.Compare(a, b))
	})
	return keys
}

// truncate counts all but the limit most viewed keys as "other".
func (d *dimension) truncate(name string, limit int) {
	keys := d.ranked()
	for _, key := range keys[min(limit, len(keys)):] {
		d.addOther(name, d.keys[key])
		delete(d.keys, key)
	}
}

func (g *errorGroup) merge(other *errorGroup) {
	if other.LastMs >= g.LastMs {
		g.Name, g.Message = other.Name, other.Message
	}
	if other.peak > g.peak {
		g.Page, g.peak = other.Page, other.peak
	}
	if g.FirstMs == 0 || other.FirstMs < g.FirstMs {
		g.FirstMs = other.FirstMs
	}
	g.LastMs = max(g.LastMs, other.LastMs)
	g.Count += other.Count
	g.sessions.merge(&other.sessions)
}

func (r *requestGroup) merge(other *requestGroup) {
	r.Calls += other.Calls
	r.Failed += other.Failed
	r.duration = vitalDist.Merge(r.duration, other.duration)
	newer := other.TraceMs > r.TraceMs
	if other.TraceID != "" && (r.TraceID == "" || (other.TraceFailed && !r.TraceFailed) ||
		(other.TraceFailed == r.TraceFailed && newer)) {
		r.TraceID, r.TraceMs, r.TraceFailed = other.TraceID, other.TraceMs, other.TraceFailed
	}
}

func (s *state) merge(other *state) {
	for name, d := range other.dims {
		s.dim(name).merge(name, d)
	}
	s.errorsCut = s.errorsCut || other.errorsCut || len(other.errors) >= maxErrors
	for id, group := range other.errors {
		if s.errors[id] == nil {
			s.errors[id] = &errorGroup{sessions: newCounter(keyPrecision)}
		}
		s.errors[id].merge(group)
	}
	for key, group := range other.requests {
		if s.requests[key] == nil {
			s.requests[key] = &requestGroup{Method: group.Method, URL: group.URL}
		}
		s.requests[key].merge(group)
	}
	for at, c := range other.series {
		s.addSeries(at, c)
	}
	for i := range s.lcpParts {
		s.lcpParts[i] = vitalDist.Merge(s.lcpParts[i], other.lcpParts[i])
	}
	for element, count := range other.elements {
		s.elements[element] += count
	}
}

// addSeries adds c's chart measures (views, errors, vitals) to the bucket at ms.
func (s *state) addSeries(at int64, c *cell) {
	point := s.series[at]
	if point == nil {
		point = &cell{}
		s.series[at] = point
	}
	point.views += c.views
	point.errors += c.errors
	for i := range point.vitals {
		point.vitals[i].merge(&c.vitals[i])
	}
}

// truncate keeps what a stored bucket holds.
func (s *state) truncate() {
	for name, d := range s.dims {
		d.truncate(name, dimLimits[name])
	}
	for _, id := range s.topErrors()[min(maxErrors, len(s.errors)):] {
		delete(s.errors, id)
	}
	for _, key := range s.topRequests()[min(maxRequests, len(s.requests)):] {
		delete(s.requests, key)
	}
}

func (s *state) topErrors() []string {
	ids := make([]string, 0, len(s.errors))
	for id := range s.errors {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b string) int {
		return cmp.Or(cmp.Compare(s.errors[b].Count, s.errors[a].Count), strings.Compare(a, b))
	})
	return ids
}

func (s *state) topRequests() []string {
	keys := make([]string, 0, len(s.requests))
	for key := range s.requests {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b string) int {
		return cmp.Or(cmp.Compare(s.requests[b].Calls, s.requests[a].Calls), strings.Compare(a, b))
	})
	return keys
}

// Parts of a stored bucket: a view reads only those it shows.
const (
	partCore     = "core"
	partPages    = "pages"
	partErrors   = "errors"
	partRequests = "requests"
)

var allParts = []string{partCore, partPages, partErrors, partRequests}

type storedCounter struct {
	Exact  int64  `json:"n,omitempty"`
	Merged bool   `json:"m,omitempty"`
	HLL    []byte `json:"h,omitempty"`
}

type storedCell struct {
	Views         int64              `json:"v,omitempty"`
	Errors        int64              `json:"e,omitempty"`
	Requests      int64              `json:"r,omitempty"`
	Failed        int64              `json:"f,omitempty"`
	Sessions      storedCounter      `json:"s"`
	ErrorSessions storedCounter      `json:"x"`
	Vitals        [vitalCount][]byte `json:"w"`
}

type storedDimension struct {
	Keys  map[string]*storedCell `json:"k"`
	Other *storedCell            `json:"o,omitempty"`
}

type storedError struct {
	errorGroup
	Sessions storedCounter `json:"s"`
}

type storedRequest struct {
	requestGroup
	Duration []byte `json:"d,omitempty"`
}

// encode is the state's parts; empty ones are left out.
func (s *state) encode() (map[string][]byte, error) {
	core, pages := map[string]*storedDimension{}, map[string]*storedDimension{}
	for name, d := range s.dims {
		stored := &storedDimension{Keys: make(map[string]*storedCell, len(d.keys)), Other: storeCell(d.other)}
		for key, c := range d.keys {
			stored.Keys[key] = storeCell(c)
		}
		if name == dimPage {
			pages[name] = stored
		} else {
			core[name] = stored
		}
	}
	errors := make(map[string]storedError, len(s.errors))
	for id, group := range s.errors {
		errors[id] = storedError{*group, storeCounter(&group.sessions)}
	}
	requests := make([]storedRequest, 0, len(s.requests))
	for _, key := range s.topRequests() {
		group := s.requests[key]
		requests = append(requests, storedRequest{*group, vitalDist.Compact(group.duration).AppendBinary(nil)})
	}
	parts := map[string][]byte{}
	for _, part := range []struct {
		name  string
		size  int
		value any
	}{
		{partCore, len(core), core}, {partPages, len(pages), pages},
		{partErrors, len(errors), errors}, {partRequests, len(requests), requests},
	} {
		if part.size == 0 {
			continue
		}
		data, err := json.Marshal(part.value)
		if err != nil {
			return nil, err
		}
		parts[part.name] = data
	}
	return parts, nil
}

// decode adds one part of a stored bucket to s, which must not hold that part yet.
func (s *state) decode(part string, data []byte) error {
	switch part {
	case partCore, partPages:
		var dims map[string]*storedDimension
		if err := json.Unmarshal(data, &dims); err != nil {
			return err
		}
		for name, stored := range dims {
			d := s.dim(name)
			for key, sc := range stored.Keys {
				c, err := loadCell(sc, precisionOf(name))
				if err != nil {
					return err
				}
				d.keys[key] = c
			}
			if stored.Other != nil {
				c, err := loadCell(stored.Other, precisionOf(name))
				if err != nil {
					return err
				}
				d.other = c
			}
		}
	case partErrors:
		var errors map[string]*storedError
		if err := json.Unmarshal(data, &errors); err != nil {
			return err
		}
		for id, stored := range errors {
			group := stored.errorGroup
			sessions, err := loadCounter(stored.Sessions, keyPrecision)
			if err != nil {
				return err
			}
			group.sessions, group.peak = sessions, group.Count
			s.errors[id] = &group
		}
	case partRequests:
		var requests []storedRequest
		if err := json.Unmarshal(data, &requests); err != nil {
			return err
		}
		for _, stored := range requests {
			group := stored.requestGroup
			duration, err := sketch.ParseDist(stored.Duration)
			if err != nil {
				return err
			}
			group.duration = duration
			s.requests[requestKey(group.Method, group.URL)] = &group
		}
	}
	return nil
}

func requestKey(method, url string) string { return method + " " + url }

func storeCounter(c *counter) storedCounter {
	return storedCounter{Exact: c.exact, Merged: c.merged, HLL: c.hll.Encode()}
}

func loadCounter(stored storedCounter, precision uint8) (counter, error) {
	hll, err := sketch.ParseHLL(stored.HLL, precision)
	return counter{exact: stored.Exact, merged: stored.Merged, hll: hll}, err
}

func storeCell(c *cell) *storedCell {
	if c == nil {
		return nil
	}
	stored := &storedCell{Views: c.views, Errors: c.errors, Requests: c.requests, Failed: c.failed,
		Sessions: storeCounter(&c.sessions), ErrorSessions: storeCounter(&c.errorSessions)}
	for i := range c.vitals {
		v := &c.vitals[i]
		if v.count() == 0 {
			continue
		}
		data := binary.AppendUvarint(nil, uint64(v.good))
		data = binary.AppendUvarint(data, uint64(v.needs))
		data = binary.AppendUvarint(data, uint64(v.poor))
		stored.Vitals[i] = vitalDist.Compact(v.dist).AppendBinary(data)
	}
	return stored
}

func loadCell(stored *storedCell, precision uint8) (*cell, error) {
	c := &cell{views: stored.Views, errors: stored.Errors, requests: stored.Requests, failed: stored.Failed}
	var err error
	if c.sessions, err = loadCounter(stored.Sessions, precision); err != nil {
		return nil, err
	}
	if c.errorSessions, err = loadCounter(stored.ErrorSessions, precision); err != nil {
		return nil, err
	}
	for i, data := range stored.Vitals {
		if len(data) == 0 {
			continue
		}
		v := &c.vitals[i]
		for _, count := range []*int64{&v.good, &v.needs, &v.poor} {
			value, n := binary.Uvarint(data)
			if n <= 0 {
				return nil, sketch.ErrMalformed
			}
			*count, data = int64(value), data[n:]
		}
		if v.dist, err = sketch.ParseDist(data); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func timeOf(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
