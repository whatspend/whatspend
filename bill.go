package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// itemKey is one line of a vendor's bill: a service and what was used.
type itemKey struct{ Service, Item string }

// Source is one vendor's billing data. Names it returns are already in
// plain words; the rest of the program knows nothing vendor-specific.
type Source interface {
	Vendor() string
	Spend(ctx context.Context, w window) (spend, error)
}

// window is the dates a bill covers. All are UTC midnights and end is
// exclusive. from is the earliest day any figure needs: the start of the
// previous period or of last month, whichever comes first.
type window struct{ from, prevStart, curStart, end time.Time }

// spend is what one vendor charged over a window.
type spend struct {
	// Dollars per item in the current period and in the one before it.
	cur, prev map[itemKey]float64
	// Dollars per service per day (YYYY-MM-DD), from window.from on.
	daily map[string]map[string]float64
	// scope says what the figures cover when that is not obvious, such
	// as "12 accounts".
	scope string
	// notes are caveats about these figures.
	notes []string
}

// charge is one dated amount, for vendors that report spend day by day.
type charge struct {
	date, service, item string
	usd                 float64
}

// split sorts dated charges into the figures a bill needs.
func (w window) split(charges []charge) spend {
	s := spend{cur: map[itemKey]float64{}, prev: map[itemKey]float64{}, daily: map[string]map[string]float64{}}
	cur, prev := w.curStart.Format(isoDate), w.prevStart.Format(isoDate)
	for _, c := range charges {
		switch {
		case c.date >= cur:
			s.cur[itemKey{c.service, c.item}] += c.usd
		case c.date >= prev:
			s.prev[itemKey{c.service, c.item}] += c.usd
		}
		if s.daily[c.service] == nil {
			s.daily[c.service] = map[string]float64{}
		}
		s.daily[c.service][c.date] += c.usd
	}
	return s
}

// spans cuts [from, end) into pieces of at most days days, for APIs that
// cap how much one request may cover.
func spans(from, end time.Time, days int) [][2]time.Time {
	var out [][2]time.Time
	for from.Before(end) {
		to := from.AddDate(0, 0, days)
		if to.After(end) {
			to = end
		}
		out = append(out, [2]time.Time{from, to})
		from = to
	}
	return out
}

type usageKey struct{ Vendor, Service, Item string }

type svcKey struct{ Vendor, Service string }

// dailySeries is cost per service per day: service -> date -> dollars.
type dailySeries map[svcKey]map[string]float64

// vendorSpend is the spend of every vendor that could be read.
type vendorSpend struct {
	vendors   []VendorLine
	cur, prev map[usageKey]float64
	daily     dailySeries
}

type DayCost struct {
	Date string  `json:"date"`
	USD  float64 `json:"usd"`
}

type VendorLine struct {
	Name string `json:"name"`
	// Scope says what the figures cover, such as "12 accounts", or is
	// empty when that is plain.
	Scope    string  `json:"scope"`
	USD      float64 `json:"usd"`
	Previous float64 `json:"previous_usd"`
}

type ServiceLine struct {
	Vendor   string  `json:"vendor"`
	Name     string  `json:"name"`
	USD      float64 `json:"usd"`
	Previous float64 `json:"previous_usd"`
}

type Driver struct {
	What   string  `json:"what"`
	Change float64 `json:"change_usd"`
}

type Mover struct {
	ServiceLine
	// When says when the change happened, such as "since 2026-11-20",
	// or is empty when it has no single date.
	When    string   `json:"when"`
	Drivers []Driver `json:"drivers"`
}

// Bill compares the last four complete weeks with the four before them,
// across every vendor that could be read.
type Bill struct {
	From     string  `json:"from"`
	To       string  `json:"to"`
	Current  float64 `json:"current_usd"`
	Previous float64 `json:"previous_usd"`

	// Month is the month the month figures describe, as 2026-12. On the
	// 1st it is still the month before, as the bill ends two days back.
	Month       string  `json:"month"`
	MonthToDate float64 `json:"month_to_date_usd"`
	MonthDays   int     `json:"month_days_elapsed"`
	// Projected is null when no day of the month is in yet.
	Projected *float64 `json:"projected_month_usd"`
	LastMonth float64  `json:"last_month_usd"`

	Daily []DayCost `json:"daily"`

	Vendors []VendorLine `json:"vendors"`

	Services   []ServiceLine `json:"services"`
	OtherCount int           `json:"other_services"`
	OtherUSD   float64       `json:"other_usd"`

	Movers []Mover `json:"movers"`

	// Notes are caveats about particular vendors' figures.
	Notes []string `json:"notes"`
	// Warnings names vendors that could not be read and so are missing
	// from every figure above.
	Warnings []string `json:"warnings"`
}

const (
	// Four whole weeks, so both periods hold the same mix of weekdays and
	// a steady weekly pattern does not read as a change.
	days        = 28
	topServices = 10
	topMovers   = 5
	topDrivers  = 3
	// A change is news only if it is at least a dollar and at least this
	// share of the larger amount, so the wobble of a big bill is not.
	minChangeUSD   = 1.0
	minChangeShare = 0.02
	isoDate        = "2006-01-02"
)

// fetchBill reads every source at once. A vendor that fails is left out
// and named in Warnings, so one expired key does not hide the others.
func fetchBill(ctx context.Context, sources []Source, now time.Time) (Bill, error) {
	if len(sources) == 0 {
		return Bill{}, errors.New("no vendors configured")
	}
	// The bill ends with the day before yesterday (UTC). Vendors take up
	// to a day to finish billing a day, and a half-billed day would read
	// as a drop.
	end := now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	w := window{
		from:      lastMonthStart(end),
		prevStart: end.AddDate(0, 0, -2*days),
		curStart:  end.AddDate(0, 0, -days),
		end:       end,
	}
	if w.prevStart.Before(w.from) {
		w.from = w.prevStart
	}

	results := make([]spend, len(sources))
	errs := make([]error, len(sources))
	var wg sync.WaitGroup
	for i, s := range sources {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = s.Spend(ctx, w)
		}()
	}
	wg.Wait()

	u := vendorSpend{cur: map[usageKey]float64{}, prev: map[usageKey]float64{}, daily: dailySeries{}}
	warnings, notes, failed := []string{}, []string{}, []string{}
	for i, s := range sources {
		v := s.Vendor()
		if errs[i] != nil {
			warnings = append(warnings, clean(fmt.Sprintf("%s: left out: %v", v, errs[i])))
			failed = append(failed, clean(fmt.Sprintf("%s: %v", v, errs[i])))
			continue
		}
		sp := results[i]
		u.vendors = append(u.vendors, VendorLine{Name: v, Scope: clean(sp.scope)})
		for _, k := range sortedItems(sp.cur) {
			u.cur[usageKey{v, clean(k.Service), clean(k.Item)}] += sp.cur[k]
		}
		for _, k := range sortedItems(sp.prev) {
			u.prev[usageKey{v, clean(k.Service), clean(k.Item)}] += sp.prev[k]
		}
		for _, svc := range sortedKeys(sp.daily) {
			sk := svcKey{v, clean(svc)}
			if u.daily[sk] == nil {
				u.daily[sk] = map[string]float64{}
			}
			for date, usd := range sp.daily[svc] {
				u.daily[sk][date] += usd
			}
		}
		for _, n := range sp.notes {
			notes = append(notes, clean(v+": "+strings.TrimSuffix(n, ".")+"."))
		}
	}
	// With nothing to report, "left out" would suggest there is a report.
	if len(failed) == len(sources) {
		return Bill{}, errors.New(strings.Join(failed, "; "))
	}
	b := buildBill(u, end)
	b.Warnings, b.Notes = warnings, notes
	return b, nil
}

// clean makes a vendor-supplied name safe to print: control and format
// characters, which could break lines, send terminal escapes or reorder
// text, become spaces.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

func lastMonthStart(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month()-1, 1, 0, 0, 0, 0, time.UTC)
}

// buildBill turns spend into a bill for the four weeks ending before end.
// Sums run in a fixed order so the same data always prints the same
// figures.
func buildBill(u vendorSpend, end time.Time) Bill {
	curStart := end.AddDate(0, 0, -days)
	monthStart := time.Date(end.Year(), end.Month(), 1, 0, 0, 0, 0, time.UTC)
	b := Bill{
		From:      curStart.Format(isoDate),
		To:        end.AddDate(0, 0, -1).Format(isoDate),
		Month:     monthStart.Format("2006-01"),
		MonthDays: end.Day() - 1,
		Daily:     []DayCost{},
		Vendors:   []VendorLine{},
		Services:  []ServiceLine{},
		Movers:    []Mover{},
		Notes:     []string{},
		Warnings:  []string{},
	}

	bySvc := map[svcKey]*ServiceLine{}
	byVendor := map[string]*VendorLine{}
	for _, v := range u.vendors {
		byVendor[v.Name] = &VendorLine{Name: v.Name, Scope: v.Scope}
	}
	line := func(k usageKey) (*ServiceLine, *VendorLine) {
		sk := svcKey{k.Vendor, k.Service}
		if bySvc[sk] == nil {
			bySvc[sk] = &ServiceLine{Vendor: k.Vendor, Name: k.Service}
		}
		if byVendor[k.Vendor] == nil {
			byVendor[k.Vendor] = &VendorLine{Name: k.Vendor}
		}
		return bySvc[sk], byVendor[k.Vendor]
	}
	for _, k := range sortedUsage(u.cur) {
		s, vendor := line(k)
		s.USD += u.cur[k]
		vendor.USD += u.cur[k]
		b.Current += u.cur[k]
	}
	for _, k := range sortedUsage(u.prev) {
		s, vendor := line(k)
		s.Previous += u.prev[k]
		vendor.Previous += u.prev[k]
		b.Previous += u.prev[k]
	}

	for _, v := range byVendor {
		b.Vendors = append(b.Vendors, *v)
	}
	sort.Slice(b.Vendors, func(i, j int) bool {
		if b.Vendors[i].USD != b.Vendors[j].USD {
			return b.Vendors[i].USD > b.Vendors[j].USD
		}
		return b.Vendors[i].Name < b.Vendors[j].Name
	})

	lines := make([]ServiceLine, 0, len(bySvc))
	for _, l := range bySvc {
		lines = append(lines, *l)
	}
	byName := func(i, j int) bool {
		if lines[i].Vendor != lines[j].Vendor {
			return lines[i].Vendor < lines[j].Vendor
		}
		return lines[i].Name < lines[j].Name
	}

	sort.Slice(lines, func(i, j int) bool {
		if lines[i].USD != lines[j].USD {
			return lines[i].USD > lines[j].USD
		}
		return byName(i, j)
	})
	for _, l := range lines {
		switch {
		case math.Abs(l.USD) < 0.005:
		case len(b.Services) < topServices:
			b.Services = append(b.Services, l)
		default:
			b.OtherCount++
			b.OtherUSD += l.USD
		}
	}

	sort.Slice(lines, func(i, j int) bool {
		di, dj := math.Abs(lines[i].USD-lines[i].Previous), math.Abs(lines[j].USD-lines[j].Previous)
		if di != dj {
			return di > dj
		}
		return byName(i, j)
	})
	for _, l := range lines {
		if len(b.Movers) == topMovers {
			break
		}
		if !noticeable(l.USD, l.Previous) {
			continue
		}
		change := l.USD - l.Previous
		sk := svcKey{l.Vendor, l.Name}
		b.Movers = append(b.Movers, Mover{l, timing(u.daily[sk], curStart, change), drivers(sk, change, u.cur, u.prev)})
	}

	totals := map[string]float64{}
	for _, sk := range sortedSvcs(u.daily) {
		for date, v := range u.daily[sk] {
			totals[date] += v
		}
	}
	for t := lastMonthStart(end); t.Before(end); t = t.AddDate(0, 0, 1) {
		v := totals[t.Format(isoDate)]
		if t.Before(monthStart) {
			b.LastMonth += v
		} else {
			b.MonthToDate += v
		}
	}
	for t := curStart; t.Before(end); t = t.AddDate(0, 0, 1) {
		b.Daily = append(b.Daily, DayCost{t.Format(isoDate), totals[t.Format(isoDate)]})
	}
	if b.MonthDays > 0 {
		// The rest of the month is projected from a typical recent day,
		// not the month's average, so a one-off charge early in the month
		// (a support fee, a yearly purchase) counts once, not every day.
		var week []float64
		for i := 1; i <= 7; i++ {
			week = append(week, totals[end.AddDate(0, 0, -i).Format(isoDate)])
		}
		left := monthStart.AddDate(0, 1, -1).Day() - b.MonthDays
		p := b.MonthToDate + median(week)*float64(left)
		b.Projected = &p
	}
	return b
}

// noticeable reports whether a move from before to now is news.
func noticeable(now, before float64) bool {
	d := math.Abs(now - before)
	return d >= minChangeUSD && d >= minChangeShare*math.Max(math.Abs(now), math.Abs(before))
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if n := len(s); n%2 == 1 {
		return s[n/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// drivers explains a service's change: the items that moved the same
// way, largest first.
func drivers(service svcKey, change float64, cur, prev map[usageKey]float64) []Driver {
	delta := map[string]float64{}
	for _, k := range sortedUsage(cur) {
		if k.Vendor == service.Vendor && k.Service == service.Service {
			delta[k.Item] += cur[k]
		}
	}
	for _, k := range sortedUsage(prev) {
		if k.Vendor == service.Vendor && k.Service == service.Service {
			delta[k.Item] -= prev[k]
		}
	}
	out := []Driver{}
	for what, d := range delta {
		if math.Abs(d) >= minChangeUSD && (d > 0) == (change > 0) {
			out = append(out, Driver{what, d})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		di, dj := math.Abs(out[i].Change), math.Abs(out[j].Change)
		if di != dj {
			return di > dj
		}
		return out[i].What < out[j].What
	})
	if len(out) > topDrivers {
		out = out[:topDrivers]
	}
	return out
}

// timing says when a service's change happened, from its daily costs:
// "since DATE" for a level that shifted and stayed, "mostly on DATE" for
// a one-day event, or "" when the change was gradual, began before the
// period, or does not stand out from the usual day-to-day wobble.
func timing(perDay map[string]float64, curStart time.Time, change float64) string {
	sign := 1.0
	if change < 0 {
		sign = -1
	}
	at := func(i int) float64 { return perDay[curStart.AddDate(0, 0, i).Format(isoDate)] }

	// The old level, and how much it moved from day to day.
	var baseline, spread float64
	for i := 1; i <= days; i++ {
		baseline += at(-i)
	}
	baseline /= days
	for i := 1; i <= days; i++ {
		d := at(-i) - baseline
		spread += d * d
	}
	spread = math.Sqrt(spread / days)

	// excess[i] is how far day i of the period sits from the old level,
	// in the direction of the change; prior(i) is the same for the i-th
	// day before the period.
	excess := make([]float64, days)
	for i := range excess {
		excess[i] = sign * (at(i) - baseline)
	}
	prior := func(i int) float64 { return sign * (at(-i) - baseline) }

	const week = 7
	var step float64
	for _, e := range excess[days-week:] {
		step += e
	}
	step /= week
	if step > 0 && step > 3*spread/math.Sqrt(week) {
		start, ok := shiftStart(excess, prior, step, change)
		if ok {
			return "since " + curStart.AddDate(0, 0, start).Format(isoDate)
		}
		if start < 0 {
			return ""
		}
	}

	peak := 0
	for i, e := range excess {
		if e > excess[peak] {
			peak = i
		}
	}
	// A one-day event must stand out from the old wobble, and the level
	// must have come back down after it: a cost that is still raised is
	// not a one-off.
	settled := true
	if n := days - 1 - peak; n > 0 {
		var after float64
		for _, e := range excess[peak+1:] {
			after += e
		}
		settled = after/float64(n) < excess[peak]/4
	}
	if excess[peak] >= math.Abs(change)/2 && excess[peak] >= 4*spread && settled {
		return "mostly on " + curStart.AddDate(0, 0, peak).Format(isoDate)
	}
	return ""
}

// shiftStart finds the first day of a level shift whose new level is
// step above the old one. A start of -1 means the cost did change but the
// days show no clear start, so no date of any kind should be given.
func shiftStart(excess []float64, prior func(int) float64, step, change float64) (int, bool) {
	const week = 7
	// The latest day can still be filling in, so a low last day does not
	// end the run.
	end := len(excess)
	if excess[end-1] <= step/2 {
		end--
	}
	// Walk back while the cost stays past the midpoint between the old
	// level and the new one.
	start, sum := end, 0.0
	for start > 0 && excess[start-1] > step/2 {
		start--
		sum += excess[start]
	}
	// A real shift leaves the days before it near the old level; a steady
	// climb does not, and has no single start date. A shift on the first
	// day is judged by the week before the period.
	var before float64
	n := start
	if start == 0 {
		for i := 1; i <= week; i++ {
			before += prior(i)
		}
		n = week
	} else {
		for _, e := range excess[:start] {
			before += e
		}
	}
	if end-start < 3 || sum < math.Abs(change)/2 || before/float64(n) >= step/4 {
		return start, false
	}
	// A raised day in the week before start means the run broke on a
	// quiet day, such as a weekend for a cost that runs on weekdays, and
	// the shift began earlier or was never a clean step. No date beats a
	// wrong one.
	for i := start - week; i < start; i++ {
		e := 0.0
		if i >= 0 {
			e = excess[i]
		} else {
			e = prior(-i)
		}
		if e > step/2 {
			return -1, false
		}
	}
	return start, true
}

func sortedItems(m map[itemKey]float64) []itemKey {
	keys := make([]itemKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Service != keys[j].Service {
			return keys[i].Service < keys[j].Service
		}
		return keys[i].Item < keys[j].Item
	})
	return keys
}

func sortedUsage(m map[usageKey]float64) []usageKey {
	keys := make([]usageKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Vendor != b.Vendor {
			return a.Vendor < b.Vendor
		}
		if a.Service != b.Service {
			return a.Service < b.Service
		}
		return a.Item < b.Item
	})
	return keys
}

func sortedSvcs(m dailySeries) []svcKey {
	keys := make([]svcKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Vendor != keys[j].Vendor {
			return keys[i].Vendor < keys[j].Vendor
		}
		return keys[i].Service < keys[j].Service
	})
	return keys
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
