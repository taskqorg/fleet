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
	// commandStatement is the name prefix of a statement known by its command word only.
	commandStatement = "sql."
	// statementOperationAttr + operation: the time (us) of that operation in a row that more than one operation called.
	statementOperationAttr = "db.statement.op."
	// statementSpan is the name prefix of a statement's row; statementMeterSpan is the row each write-out adds for the
	// time it covers, so a minute without a statement differs from a minute without a meter.
	statementSpan      = "db.statement."
	statementMeterSpan = "db.meter"
	meterDroppedAttr   = "fleet.span_dropped"
	// statementLockWait: this statement waits for a lock and does no work of its own.
	statementLockWait = "AdvisoryXactLock"
)

type statementKey struct{ pool, operation, statement string }

type statementUse struct {
	calls, errors  uint64
	total, longest time.Duration
	hash           string
	class, trace   string // one failure's SQLSTATE or error class, and its trace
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

	// What readRises found last; days and daysAt are only its own.
	rises     []statementRise // of the last good read, at risesAt
	risesDays int             // the earlier days it rests on
	risesAt   time.Time
	risesErr  error // of the last read
	days      []map[string]float64
	daysAt    time.Time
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

func (m *statementMeter) end(ctx context.Context, conn *pgx.Conn, r *runningStatement, err error) {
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
		trace, _, _ := obs.ParseTraceparent(obs.Traceparent(ctx))
		if u.class == "" || trace != "" {
			u.class, u.trace = statementErrorClass(err), trace
		}
	}
}

func statementErrorClass(err error) string {
	if code := pgCode(err); code != "" {
		return code
	}
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	return obs.Classify(err)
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
		// One command word stands for many texts, so its hash would say nothing.
		if key.statement != statementRest && key.statement != "unnamed" && !strings.HasPrefix(key.statement, commandStatement) {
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
		ops  map[string]time.Duration
	}
	rows := map[string]*statementRow{}
	for key, u := range uses {
		r := rows[key.statement]
		if r == nil {
			r = &statementRow{top: key, most: -1, ops: map[string]time.Duration{}}
			rows[key.statement] = r
		}
		r.ops[key.operation] += u.total
		if r.class == "" || r.trace == "" && u.trace != "" {
			r.class, r.trace = u.class, u.trace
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
		if len(r.ops) > 1 {
			for op, d := range r.ops {
				span.Set(statementOperationAttr+op, strconv.FormatInt(d.Microseconds(), 10))
			}
		}
		if r.errors > 0 {
			// The outcome stays ok in the store; every reader takes the error from the attribute (statementFailed).
			span.ErrorClass = r.class
			if r.trace != "" {
				span.Set("db.statement.error_trace", r.trace)
			}
			span.Set("db.statement.errors", strconv.FormatUint(r.errors, 10))
		}
		if r.hash != "" {
			span.Set("db.statement.hash", r.hash)
		}
		span.EndReading()
	}
	meter := row(statementMeterSpan, uint64(len(uses)), now.Sub(since))
	if spanWriter != nil {
		// The coordinator's own lost spans so far, as a host's heartbeat counts its own (telemetry_summary droppedSpans).
		meter.Set(meterDroppedAttr, strconv.FormatInt(spanWriter.Loss().Dropped(), 10))
	}
	meter.EndReading()
}

// statementRise is a statement and its time in a window. A nil or empty field is unknown.
type statementRise struct {
	Statement, Operation string // the operation that spent most of its time
	LockWait             bool   // time spent waiting for a lock, not work
	Calls, Errors        uint64
	Total, Longest       time.Duration
	Metered              time.Duration  // the part of the window that the meter covers
	OverHour, OverDays   *time.Duration // time above the hour before; above the same window of the highest earlier day
	Rose                 bool           // OverDays is more than earlier days differ among themselves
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

// risingStatements names up to limit statements that rose in [from, until), the most added time first. A statement rose when
// it took longer than in the same window of every earlier day, by more than any statement on one of those days exceeded all
// the others: of hundreds of statements a few always pass their own highest day by chance. When none rose, or fewer than two
// earlier days are known, it gives the statements with the most time instead.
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
	jump, rose, out := dayJump(days), []statementRise{}, []statementRise{}
	for name, s := range found {
		over := func(rate float64) *time.Duration {
			d := s.Total - time.Duration(rate*float64(metered))
			return &d
		}
		if hour != nil {
			s.OverHour = over(hour[name])
		}
		if s.Metered = metered; len(days) > 0 {
			s.OverDays = over(highestDay(days, name, -1))
			s.Rose = len(days) > 1 && float64(*s.OverDays) > jump*float64(metered)
		}
		if out = append(out, *s); s.Rose {
			rose = append(rose, *s)
		}
	}
	if len(rose) > 0 {
		out = rose
	}
	slices.SortFunc(out, func(a, b statementRise) int {
		if a.Rose && b.Rose && *a.OverDays != *b.OverDays {
			return cmp.Compare(*b.OverDays, *a.OverDays)
		}
		return cmp.Or(cmp.Compare(b.Total, a.Total), cmp.Compare(a.Statement, b.Statement))
	})
	out = out[:min(limit, len(out))]
	for i := range out {
		s := &out[i]
		if !s.Rose { // a beginning beside it would point at an innocent release
			continue
		}
		if err := s.findStart(ctx, from.AddDate(0, 0, -1), until, float64(s.Total-*s.OverDays)/float64(metered), float64(s.Total)/float64(metered)); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// highestDay is a statement's highest rate on the days, without the day at index but.
func highestDay(days []map[string]float64, name string, but int) (rate float64) {
	for i, day := range days {
		if i != but {
			rate = max(rate, day[name])
		}
	}
	return rate
}

// dayJump is the most by which a statement on one of the days exceeded all the other days.
func dayJump(days []map[string]float64) (jump float64) {
	for i, day := range days {
		for name, rate := range day {
			if name != statementMeterSpan {
				jump = max(jump, rate-highestDay(days, name, i))
			}
		}
	}
	return jump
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
	databaseTimeOld    = 3 * time.Minute // a read this long ago missed its next ones

	// The first words of the answer and those before the size of its rise: a card finds its largest rise by them (largestRise).
	databaseHead = "Database time of the "
	databaseRose = " These statements rose, by up to "
)

func init() {
	onStart(func(ctx context.Context, a *App) {
		every(ctx, "database-time", time.Minute, func(ctx context.Context) error { return a.store.meter.readRises(ctx, time.Now()) })
	})
}

// readRises keeps what risingStatements finds for databaseTime. Earlier days are read once per window, and again for exactly
// this window before a rise is named: a daily job that began since the last read is no rise. A failed read keeps the last
// good one.
func (m *statementMeter) readRises(ctx context.Context, now time.Time) error {
	if spanStore == nil {
		return nil
	}
	from, rises, err := now.Add(-databaseTimeWindow), []statementRise(nil), error(nil)
	judge := func() {
		if now.Sub(m.daysAt) >= databaseTimeWindow {
			var days []map[string]float64
			if days, err = statementDays(ctx, from, now); err != nil {
				return
			}
			m.days, m.daysAt = days, now
		}
		rises, err = risingStatements(ctx, from, now, m.days, databaseTimeRows)
	}
	if judge(); err == nil && len(rises) > 0 && rises[0].Rose && m.daysAt != now {
		m.daysAt = time.Time{}
		judge()
	}
	m.mu.Lock()
	if m.risesErr = err; err == nil {
		m.rises, m.risesDays, m.risesAt = rises, len(m.days), now
	}
	m.mu.Unlock()
	return err
}

// databaseTime says in plain lines what the database spends its time on: the statements that rose, since when and in which
// release, or else that none did and which take the most, and what runs at this moment. What could not be read is unknown.
func (m *statementMeter) databaseTime() string {
	m.mu.Lock()
	rises, days, at, err := m.rises, m.risesDays, m.risesAt, m.risesErr
	m.mu.Unlock()
	var lines []string
	if err != nil {
		why := cutRunes(oneLine(err.Error()), 200)
		if class := obs.Classify(err); class == "network" || class == "timeout" {
			why = class // the error itself names the address of the store
		}
		lines = append(lines, "Reading the telemetry store failed: "+why)
	}
	if at.IsZero() {
		lines = append(lines, "Which statements took more time than usual is unknown: no read succeeded since the coordinator started.")
	} else {
		head := databaseHead + minutesText(databaseTimeWindow) + " before " + dossierTime(at) + " UTC"
		if age := time.Since(at); age > databaseTimeOld {
			head = "OLD, the last good read was " + minutesText(age) + " ago. " + head
		}
		switch {
		case days < 2:
			head += fmt.Sprintf(". Whether a statement rose is unknown: the meter has %s to compare with, and it takes two. The most time:", daysText(days))
		case len(rises) > 0 && rises[0].Rose:
			head += fmt.Sprintf(", compared with the same time on %s."+databaseRose+"%s of each minute:", daysText(days), rises[0].each(*rises[0].OverDays).Round(time.Millisecond))
		default:
			head += fmt.Sprintf(", compared with the same time on %s. No statement rose by more than those days differ. The most time:", daysText(days))
		}
		lines = append(lines, head)
		for i := range rises {
			lines = append(lines, rises[i].text())
		}
		lines[len(lines)-1] += "\n" // an empty line ends the part about the rises
	}
	running, now := m.now(), time.Now()
	for _, r := range running[:min(databaseTimeRows, len(running))] {
		if age := now.Sub(r.since); age >= time.Second {
			lines = append(lines, fmt.Sprintf("Running at %s UTC for %s: %s (%s).", dossierTime(now), secondsText(age), r.statement, r.operation))
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

// each is a time in the window as time of each metered minute.
func (s *statementRise) each(d time.Duration) time.Duration {
	return time.Duration(float64(d) * float64(time.Minute) / float64(s.Metered))
}

func (s *statementRise) text() string {
	each := s.each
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
	out += over(s.OverDays, "highest earlier day") + over(s.OverHour, "hour before") + "."
	if s.Since == nil {
		if s.Rose {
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

func daysText(n int) string {
	if n == 1 {
		return "1 earlier day"
	}
	return fmt.Sprintf("%d earlier days", n)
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
