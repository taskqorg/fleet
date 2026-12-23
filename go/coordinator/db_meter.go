// The statement meter (docs/designs/fleet-telemetry.md, "Statement meter"): what each database statement costs, once a
// minute as check spans, the statements that run now, and the read that names what added time. dbPoolTracer feeds it.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"fleet/obs"

	"github.com/jackc/pgx/v5"
)

// statementMeterKeys bounds the keys of one minute; the calls of further keys count under statementRest.
const statementMeterKeys = 5000

const (
	statementRest = "rest"
	// statementSpan is the name prefix of a statement's row; statementMeterSpan is the row each write-out adds for the
	// time it covers, so a minute without a statement differs from a minute without a meter.
	statementSpan      = "db.statement."
	statementMeterSpan = "db.meter"
	// statementLockWait: this statement waits for a lock and does no work of its own.
	statementLockWait = "AdvisoryXactLock"
)

type statementKey struct{ pool, operation, statement string }

type statementUse struct {
	calls, errors  uint64
	total, longest time.Duration
	hash           string
}

// runningStatement is a statement, or a batch, that has not ended. Its SQL text serves only the hash.
type runningStatement struct {
	statementKey
	since   time.Time
	counted time.Time // its time before this is in an earlier write-out
	sql     []string
}

type statementMeter struct {
	mu      sync.Mutex
	since   time.Time
	uses    map[statementKey]*statementUse
	running map[*pgx.Conn]*runningStatement

	// What readRises found last; days is only its own.
	rises           []statementRise
	risesErr        error
	risesAt, daysAt time.Time
	days            []map[string]float64
}

func newStatementMeter() *statementMeter {
	return &statementMeter{since: time.Now(), uses: map[statementKey]*statementUse{}, running: map[*pgx.Conn]*runningStatement{}}
}

// statementOperation is the work queue's or dispatch step's own label, else the pass, route pattern or operation name.
func statementOperation(ctx context.Context) string {
	if op := writeOperation(ctx); op != "unknown" {
		return op
	}
	if op, _ := ctx.Value(dbPoolOperationKey{}).(string); op != "" {
		return op
	}
	return "unknown"
}

func (m *statementMeter) start(ctx context.Context, conn *pgx.Conn, pool, statement string, sql ...string) *runningStatement {
	r := &runningStatement{statementKey: statementKey{pool, statementOperation(ctx), statement}, sql: sql}
	m.mu.Lock()
	r.since = time.Now()
	r.counted = r.since
	m.running[conn] = r
	m.mu.Unlock()
	return r
}

func (m *statementMeter) end(conn *pgx.Conn, r *runningStatement, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if m.running[conn] == r {
		delete(m.running, conn)
	}
	u := m.count(r, now)
	u.calls++
	if err != nil {
		u.errors++
	}
}

// count adds the time of r that no write-out has yet; the caller holds mu.
func (m *statementMeter) count(r *runningStatement, now time.Time) *statementUse {
	key := r.statementKey
	u := m.uses[key]
	if u == nil && len(m.uses) >= statementMeterKeys {
		key = statementKey{statement: statementRest}
		u = m.uses[key]
	}
	if u == nil {
		u = &statementUse{}
		if key.statement != statementRest && key.statement != "unnamed" {
			u.hash = sha256hex([]byte(strings.Join(r.sql, "\n")))[:12]
		}
		m.uses[key] = u
	}
	u.total += now.Sub(r.counted)
	u.longest = max(u.longest, now.Sub(r.since))
	r.counted = now
	return u
}

func (m *statementMeter) release(conn *pgx.Conn) {
	m.mu.Lock()
	delete(m.running, conn)
	m.mu.Unlock()
}

// now lists the running statements, longest first.
func (m *statementMeter) now() []runningStatement {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]runningStatement, 0, len(m.running))
	for _, r := range m.running {
		out = append(out, runningStatement{statementKey: r.statementKey, since: r.since})
	}
	slices.SortFunc(out, func(a, b runningStatement) int { return a.since.Compare(b.since) })
	return out
}

// writeOut sends one span per statement, with the pool and operation that spent most of its time: a span per key would be up
// to four times as many rows. A statement still running counts with its time so far and no call, so a statement of many
// minutes shows while it runs and in the minutes it ran.
func (m *statementMeter) writeOut() {
	m.mu.Lock()
	now := time.Now() // under mu, as in start and end: a clock read before it could lie behind a time already counted
	for _, r := range m.running {
		m.count(r, now)
	}
	uses, since := m.uses, m.since
	m.uses, m.since = make(map[statementKey]*statementUse, len(uses)), now
	m.mu.Unlock()

	row := func(name string, items uint64, d time.Duration) *obs.Span {
		_, span := obs.StartAt(context.Background(), name, obs.KindCheck, since)
		span.Items, span.DurationNs = &items, uint64(d)
		return span
	}
	type statementRow struct {
		statementUse
		top  statementKey
		most time.Duration
	}
	rows := map[string]*statementRow{}
	for key, u := range uses {
		r := rows[key.statement]
		if r == nil {
			r = &statementRow{top: key, most: -1}
			rows[key.statement] = r
		}
		r.calls, r.errors, r.total, r.longest = r.calls+u.calls, r.errors+u.errors, r.total+u.total, max(r.longest, u.longest)
		if u.total > r.most {
			r.top, r.most, r.hash = key, u.total, u.hash
		}
	}
	for name, r := range rows {
		span := row(statementSpan+name, r.calls, r.total)
		span.Set("fleet.pool", r.top.pool)
		span.Set("fleet.operation", r.top.operation)
		span.Set("db.statement.operation_us", strconv.FormatInt(r.most.Microseconds(), 10))
		span.Set("db.statement.longest_us", strconv.FormatInt(r.longest.Microseconds(), 10))
		if r.errors > 0 {
			span.Set("db.statement.errors", strconv.FormatUint(r.errors, 10))
		}
		if r.hash != "" {
			span.Set("db.statement.hash", r.hash)
		}
		span.EndReading()
	}
	row(statementMeterSpan, uint64(len(uses)), now.Sub(since)).EndReading()
}

// statementRise is a statement that took more time in a window than it usually does. A nil or empty field is unknown.
type statementRise struct {
	Statement, Operation string // the operation that spent most of its time
	LockWait             bool   // time spent waiting for a lock, not work
	Calls, Errors        uint64
	Total, Longest       time.Duration
	Metered              time.Duration  // the part of the window that the meter covers
	OverHour, OverDays   *time.Duration // time above the hour before; above the median of the same window on earlier days
	Since                *time.Time     // when the rise began, and the release that ran then
	Release              string
	Installed            *time.Time // when that release started, if the day before the window began without it
	TextSince            *time.Time // when this SQL text first ran, if the day before the window began without it
}

// statementReadLimits bound each read of the meter's rows on the server that also takes every span.
const statementReadLimits = " SETTINGS max_execution_time = 20, max_threads = 2"

const statementMeterRows = "service = 'coordinator' AND kind = 'check' AND (name = '" + statementMeterSpan + "' OR startsWith(name, '" + statementSpan + "'))" +
	" AND start >= fromUnixTimestamp64Micro({from:Int64}) AND start < fromUnixTimestamp64Micro({until:Int64})"

func statementWindow(from, until time.Time) map[string]string {
	return map[string]string{"from": strconv.FormatInt(from.UnixMicro(), 10), "until": strconv.FormatInt(until.UnixMicro(), 10)}
}

// statementRates reads the time per metered second of each statement in a window; nil when the meter did not run in it.
func statementRates(ctx context.Context, from, until time.Time) (map[string]float64, error) {
	var rows []struct {
		Name string
		Ns   uint64
	}
	if err := spanStore.Query(ctx, "SELECT name AS Name, sum(duration_ns) AS Ns FROM span WHERE "+statementMeterRows+" GROUP BY name"+statementReadLimits, statementWindow(from, until), &rows); err != nil {
		return nil, err
	}
	times := map[string]float64{}
	for _, r := range rows {
		times[r.Name] = float64(r.Ns)
	}
	metered := times[statementMeterSpan]
	if metered == 0 {
		return nil, nil
	}
	for name := range times {
		times[name] /= metered
	}
	return times, nil
}

// statementDays reads the same window of the seven days before, without the days on which the meter did not run.
func statementDays(ctx context.Context, from, until time.Time) ([]map[string]float64, error) {
	if spanStore == nil {
		return nil, errors.New("no span store")
	}
	var days []map[string]float64
	for d := 1; d <= 7; d++ {
		day, err := statementRates(ctx, from.AddDate(0, 0, -d), until.AddDate(0, 0, -d))
		if err != nil {
			return nil, err
		}
		if day != nil {
			days = append(days, day)
		}
	}
	return days, nil
}

// risingStatements names up to limit statements that added the most time in [from, until): above the same window of the
// seven days before, or above the hour before while there are no such days. As that hour can hold the same fault, the
// statements with the longest total then fill the list.
func risingStatements(ctx context.Context, from, until time.Time, days []map[string]float64, limit int) ([]statementRise, error) {
	if spanStore == nil {
		return nil, errors.New("no span store")
	}
	if _, err := spanLag(); err != nil {
		return nil, err
	}
	var rows []struct {
		Name, Operation       string
		Ns, Calls, Errors, Us uint64
	}
	if err := spanStore.Query(ctx, `SELECT name AS Name, attrs['fleet.operation'] AS Operation, sum(duration_ns) AS Ns, sum(ifNull(items, 0)) AS Calls,
		sum(toUInt64OrZero(attrs['db.statement.errors'])) AS Errors, max(toUInt64OrZero(attrs['db.statement.longest_us'])) AS Us
		FROM span WHERE `+statementMeterRows+` GROUP BY Name, Operation ORDER BY sum(toUInt64OrZero(attrs['db.statement.operation_us'])) DESC, Name, Operation`+statementReadLimits, statementWindow(from, until), &rows); err != nil {
		return nil, err
	}
	hour, err := statementRates(ctx, from.Add(-time.Hour), from)
	if err != nil {
		return nil, err
	}
	metered, found := time.Duration(0), map[string]*statementRise{}
	if len(rows) == 0 {
		return nil, errors.New("it has no rows of the statement meter for this time")
	}
	for _, r := range rows {
		if r.Name == statementMeterSpan {
			metered = time.Duration(r.Ns)
			continue
		}
		s := found[r.Name]
		if s == nil { // the rows come with the longest operation first
			name := strings.TrimPrefix(r.Name, statementSpan)
			s = &statementRise{Statement: name, Operation: r.Operation, LockWait: name == statementLockWait}
			found[r.Name] = s
		}
		s.Calls, s.Errors, s.Total = s.Calls+r.Calls, s.Errors+r.Errors, s.Total+time.Duration(r.Ns)
		s.Longest = max(s.Longest, time.Duration(r.Us)*time.Microsecond)
	}
	usual, out := map[string]float64{}, []statementRise{}
	for name, s := range found {
		over := func(rate float64) *time.Duration {
			usual[s.Statement] = rate
			d := s.Total - time.Duration(rate*float64(metered))
			return &d
		}
		if hour != nil {
			s.OverHour = over(hour[name])
		}
		if len(days) > 0 {
			rates := make([]float64, len(days))
			for i, day := range days {
				rates[i] = day[name]
			}
			slices.Sort(rates)
			s.OverDays = over((rates[(len(rates)-1)/2] + rates[len(rates)/2]) / 2)
		}
		if s.Metered = metered; s.added() > 0 || s.OverDays == nil {
			out = append(out, *s)
		}
	}
	slices.SortFunc(out, func(a, b statementRise) int {
		return cmp.Or(cmp.Compare(b.added(), a.added()), cmp.Compare(b.Total, a.Total), cmp.Compare(a.Statement, b.Statement))
	})
	out = out[:min(limit, len(out))]
	for i := range out {
		rate := usual[out[i].Statement]
		if out[i].added() == 0 {
			rate = 0 // no more than in the hour before, and no earlier day to tell whether that is usual: look for its beginning
		}
		if err := out[i].findStart(ctx, from.AddDate(0, 0, -1), until, rate, float64(out[i].Total)/float64(metered)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// added is the time above the usual, 0 when there is none or no usual is known.
func (s *statementRise) added() time.Duration {
	if s.OverDays != nil {
		return max(0, *s.OverDays)
	}
	if s.OverHour != nil {
		return max(0, *s.OverHour)
	}
	return 0
}

// findStart finds when the time per metered second left its usual rate: the point with the lowest running sum of
// (rate - cut). The cut lies a tenth of the way up, so a fault that grows is dated by its beginning and one quiet minute does
// not end it. A rise as old as the range, or as the meter, has no known beginning.
func (s *statementRise) findStart(ctx context.Context, from, until time.Time, usual, present float64) error {
	params := statementWindow(from, until)
	params["name"] = statementSpan + s.Statement
	var rows []struct {
		At                int64
		Version, Hash     string
		Ns, Metered, Runs uint64
	}
	if err := spanStore.Query(ctx, `SELECT toUnixTimestamp64Micro(start) AS At, any(version) AS Version, anyIf(attrs['db.statement.hash'], name = {name:String}) AS Hash,
		sumIf(duration_ns, name = {name:String}) AS Ns, sumIf(duration_ns, name = '`+statementMeterSpan+`') AS Metered, countIf(name = {name:String}) AS Runs
		FROM span WHERE `+statementMeterRows+` AND name IN ({name:String}, '`+statementMeterSpan+`') GROUP BY start ORDER BY start`+statementReadLimits, params, &rows); err != nil {
		return err
	}
	cut := usual + (present-usual)/10
	sum, lowest, began, text, hash := 0.0, 0.0, 0, -1, ""
	for i, r := range rows {
		if sum += float64(r.Ns) - cut*float64(r.Metered); sum < lowest {
			lowest, began = sum, i+1
		}
		if r.Runs > 0 && r.Hash != hash {
			hash, text = r.Hash, i
		}
	}
	if began > 0 && began < len(rows) {
		at := time.UnixMicro(rows[began].At)
		s.Since, s.Release = &at, rows[began].Version
		first := began
		for first > 0 && rows[first-1].Version == s.Release {
			first--
		}
		if first > 0 {
			installed := time.UnixMicro(rows[first].At)
			s.Installed = &installed
		}
	}
	if text > 0 && hash != "" {
		at := time.UnixMicro(rows[text].At)
		s.TextSince = &at
	}
	return nil
}

const (
	databaseTimeWindow = 10 * time.Minute
	databaseTimeRows   = 3
)

func init() {
	onStart(func(ctx context.Context, a *App) { every(ctx, "database-time", time.Minute, a.store.meter.readRises) })
}

// readRises keeps the statements that added time just now for databaseTime. The usual of earlier days is read once an hour.
func (m *statementMeter) readRises(ctx context.Context) error {
	if spanStore == nil {
		return nil
	}
	now := time.Now()
	from, rises, err := now.Add(-databaseTimeWindow), []statementRise(nil), error(nil)
	if now.Sub(m.daysAt) >= time.Hour {
		if m.days, err = statementDays(ctx, from, now); err == nil {
			m.daysAt = now
		}
	}
	if err == nil {
		rises, err = risingStatements(ctx, from, now, m.days, databaseTimeRows)
	}
	m.mu.Lock()
	m.rises, m.risesErr, m.risesAt = rises, err, now
	m.mu.Unlock()
	return err
}

// databaseTime says in plain lines what the database spends its time on: the statements that added the most, since when and
// in which release, and what runs at this moment. What could not be read is unknown.
func (m *statementMeter) databaseTime() string {
	m.mu.Lock()
	rises, err, at := m.rises, m.risesErr, m.risesAt
	m.mu.Unlock()
	if at.IsZero() {
		return "Which statements took more time than usual is unknown: nothing was read yet since the coordinator started."
	}
	lines := []string{"Database time of the last " + minutesText(databaseTimeWindow) + ", read " + dossierTime(at) + " UTC."}
	switch {
	case err != nil:
		lines = append(lines, "Which statements took more time than usual is unknown. Reading the telemetry store failed: "+cutRunes(oneLine(err.Error()), 200))
	case len(rises) == 0:
		lines = append(lines, "No statement took more time than usual.")
	}
	for i := range rises {
		lines = append(lines, rises[i].text())
	}
	running := m.now()
	for _, r := range running[:min(databaseTimeRows, len(running))] {
		if age := time.Since(r.since); age >= time.Second {
			lines = append(lines, fmt.Sprintf("Running now for %s: %s (%s).", secondsText(age), r.statement, r.operation))
		}
	}
	return strings.Join(lines, "\n")
}

func (s *statementRise) text() string {
	each := func(d time.Duration) time.Duration {
		return time.Duration(float64(d) * float64(time.Minute) / float64(s.Metered))
	}
	what := "took"
	if s.LockWait {
		what = "waited for a lock"
	}
	out := fmt.Sprintf("%s %s %s of each minute, mostly for %s: %.0f calls a minute, longest %s", s.Statement, what, secondsText(each(s.Total)),
		s.Operation, float64(s.Calls)*float64(time.Minute)/float64(s.Metered), secondsText(s.Longest))
	if s.Errors > 0 {
		out += fmt.Sprintf(", %d failed", s.Errors)
	}
	over := func(d *time.Duration, than string) string {
		if d == nil {
			return "; " + than + ": unknown"
		}
		return "; " + than + ": " + secondsText(each(max(0, s.Total-*d)))
	}
	out += over(s.OverDays, "same time on earlier days") + over(s.OverHour, "hour before") + "."
	if s.Since == nil {
		if s.added() > 0 {
			out += " When this began is unknown."
		}
	} else {
		out += " Began " + dossierTime(*s.Since) + " UTC in " + s.Release
		if s.Installed != nil {
			out += ", which was installed " + minutesText(s.Since.Sub(*s.Installed)) + " before"
		}
		out += "."
	}
	if s.TextSince != nil {
		out += " Its SQL text first ran " + dossierTime(*s.TextSince) + " UTC."
	}
	return out
}

func secondsText(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%.3g ms", float64(d)/float64(time.Millisecond))
	}
	return fmt.Sprintf("%.3g s", d.Seconds())
}

func minutesText(d time.Duration) string {
	switch n := int(d.Minutes()); n {
	case 0:
		return "less than a minute"
	case 1:
		return "1 minute"
	default:
		return fmt.Sprintf("%d minutes", n)
	}
}
