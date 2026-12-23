package main

// walkingIndex runs a read whose page an index already holds in order, planned with sorting off for that statement.
// Under row security the planner estimates a few matching rows, so it reads and sorts them all instead of walking the
// index and stopping at the page (bot_runs: 1.1 s against 8 ms over 13.6k runs).
func walkingIndex[T any](q *Request, read func() (T, error)) (out T, err error) {
	d := q.db()
	previous, err := d.PlannerSort(q.ctx())
	if err != nil {
		return out, err
	}
	if err = d.PlannerSetSort(q.ctx(), "off"); err != nil {
		return out, err
	}
	if out, err = read(); err != nil {
		return out, err
	}
	return out, d.PlannerSetSort(q.ctx(), previous)
}
