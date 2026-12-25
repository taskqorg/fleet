package main

// walkingIndex runs a read whose page an index already holds in order, planned with sorting off for that statement.
// Under row security the planner estimates a few matching rows, so it reads and sorts them all instead of walking the
// index and stopping at the page (bot_runs: 1.1 s against 8 ms over 13.6k runs).
// It serves a read of a small partial index too, when the query orders those rows by the index: the dispatch pass read
// every execution to find the few open ones, because row security hides the index's own condition from the estimate.
// It also runs without JIT: the penalty of a sort that stays unavoidable puts the estimate over jit_above_cost, and
// compiling a thread page then took 0.8 s of its 0.83 s.
func walkingIndex[T any](q *Request, read func() (T, error)) (T, error) {
	return resourceLineageQuery(q, func() (out T, err error) {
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
	})
}
