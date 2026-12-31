// The one place this package assembles SQL at run time (docs/designs/fleet-standard.md S2, DESIGN_RULES.md). Every
// fixed statement is a typed query (queries/*.sql); sqlc cannot express a statement whose shape follows the request:
// a keyset page of the resource item table a category names, in the requested direction from an exclusive or
// inclusive position, an analytics_query grouped by the requested dimensions under the requested filters, and a list
// page (tasks, sessions), its counts and groups under the list's filter, group and sort.
// Identifiers and expressions come only from the allowlists in this file, chosen by typed inputs (a contract enum or a
// typed constant); every request value is a bind parameter.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"fleet/contract"
)

// sqlItemTable: one resource item table (resource_projection.go), its C-order key tuple, the key and item it returns,
// and the condition of a text query or of a price group.
type sqlItemTable struct {
	name      string
	tuple     [2]string
	key, item string
	search    string // with $2: the text query (tools)
	group     string // with $2, $3: the currency and basis of a price group (prices)
}

const sqlToolKey = `jsonb_build_object('kind','tool','name',name,'connection',nullif(connection,''))`
const sqlCostKey = `jsonb_build_object('kind','cost','currency',nullif(currency,''),'basis',basis)`
const sqlPriceKey = `jsonb_build_object('kind','price','priceId',price_id,'observedAt',observed_at)`

var sqlItemTables = map[contract.ResourceCategory]sqlItemTable{
	"tools": {name: "resource_tool", tuple: [2]string{`name COLLATE "C"`, `connection COLLATE "C"`},
		key: sqlToolKey, item: sqlToolKey + ` || jsonb_build_object('calls',calls,'errors',errors)`,
		search: `strpos(lower(name),lower($2))>0`},
	"costs": {name: "resource_cost", tuple: [2]string{`currency COLLATE "C"`, `basis COLLATE "C"`},
		key: sqlCostKey, item: sqlCostKey + ` || jsonb_build_object('value',value,'usages',usages,'note',CASE WHEN basis='subscription' THEN 'Subscription list-price equivalent' END,'reason',CASE WHEN basis='unavailable' THEN 'No recorded valuation' END,'priceCount',(SELECT count(*) FROM resource_price_ref p WHERE p.project_id=resource_cost.project_id AND p.currency=resource_cost.currency AND p.basis=resource_cost.basis))`},
	"prices": {name: "resource_price_ref", tuple: [2]string{`price_id COLLATE "C"`, `observed_at`},
		key: sqlPriceKey, item: sqlPriceKey + ` || jsonb_build_object('group',jsonb_build_object('currency',nullif(currency,''),'basis',basis))`,
		group: `currency=$2 AND basis=$3`},
}

// sqlComparison: a keyset position relative to a key tuple.
type sqlComparison string

const (
	sqlAfter      sqlComparison = ">"
	sqlAtOrAfter  sqlComparison = ">="
	sqlBefore     sqlComparison = "<"
	sqlAtOrBefore sqlComparison = "<="
)

// inclusive: the comparison that also admits the position itself.
func (c sqlComparison) inclusive() sqlComparison {
	if c == sqlBefore || c == sqlAtOrBefore {
		return sqlAtOrBefore
	}
	return sqlAtOrAfter
}

// sqlItems: the rows of one project's item table that a request selects.
type sqlItems struct {
	table sqlItemTable
	where string
	args  []any
}

// sqlResourceItems selects category's rows of project: those whose name contains query (tools, when query is not
// empty) or those of one price group (prices: group is required).
func sqlResourceItems(category contract.ResourceCategory, project, query string, group *contract.ResourceGroup) sqlItems {
	t := sqlItemTables[category]
	s := sqlItems{table: t, where: "project_id=$1", args: []any{project}}
	if t.search != "" && query != "" {
		s.where += " AND " + t.search
		s.args = append(s.args, query)
	}
	if t.group != "" {
		currency := ""
		if group.Currency != nil {
			currency = *group.Currency
		}
		s.where += " AND " + t.group
		s.args = append(s.args, currency, string(group.Basis))
	}
	return s
}

// position: the condition and arguments of the selected rows at cmp to the key tuple values (two bind parameters), or
// of every selected row for nil values.
func (s sqlItems) position(values []any, cmp sqlComparison) (string, []any) {
	args := append([]any{}, s.args...)
	where := s.where
	if values != nil {
		a := len(args) + 1
		args = append(args, values...)
		where += fmt.Sprintf(" AND (%s,%s) %s ($%d,$%d)", s.table.tuple[0], s.table.tuple[1], cmp, a, a+1)
	}
	return where, args
}

// page: at most limit (key, item) rows at cmp to values in key order, descending or ascending. The direction applies to
// both tuple elements (ORDER BY tuple DESC would not use the two-column C-order index).
func (s sqlItems) page(values []any, cmp sqlComparison, descending bool, limit int64) (string, []any) {
	where, args := s.position(values, cmp)
	direction := "ASC"
	if descending {
		direction = "DESC"
	}
	args = append(args, limit)
	return fmt.Sprintf("SELECT %s,%s FROM %s WHERE %s ORDER BY %s %s,%s %s LIMIT $%d", s.table.key, s.table.item, s.table.name, where,
		s.table.tuple[0], direction, s.table.tuple[1], direction, len(args)), args
}

// one: one selected row at cmp to values, if there is one.
func (s sqlItems) one(values []any, cmp sqlComparison) (string, []any) {
	where, args := s.position(values, cmp)
	return "SELECT 1 FROM " + s.table.name + " WHERE " + where + " LIMIT 1", args
}

// count: how many rows are selected.
func (s sqlItems) count() (string, []any) {
	return "SELECT count(*) FROM " + s.table.name + " WHERE " + s.where, s.args
}

// sqlAnalyticsFilter: one requested filter, the leaves whose dimension value ('unknown' for none) is one of values; no
// values filter nothing.
type sqlAnalyticsFilter struct {
	dim    contract.AnalyticsDimension
	values []string
}

// sqlAnalytics: the analytics_query statement and its arguments. It reads the caller's visible leaves started in
// [from, to) (inside the caller's RLS transaction, never escalating fleet.project_ids) under the system activity, the
// project and the filters, grouped by dims (each one of analyticsDimExpr) with a total row, with costs when cost.
func sqlAnalytics(from, to time.Time, system *contract.SystemActivity, project *string, filters []sqlAnalyticsFilter, dims []contract.AnalyticsDimension, cost, wantCalls, wantP50, wantP95, needWindowVisible, currentTriggerInstances bool) (string, []any) {
	params := []any{from, to}
	baseConds := []string{analyticsLeafFilter, "e.started_at >= $1", "e.started_at < $2", systemFilter(system, "e.system_actor")}
	if currentTriggerInstances {
		// Only a trigger that fired lately is looked up: this join reads the window's runs once for each trigger, and
		// most triggers are long switched off (99 triggers, 4.3 s for 7 days on prod, 2026-12-29). A run that starts
		// more than a day after its trigger last fired is not counted.
		baseConds = append(baseConds, `EXISTS (
 SELECT 1 FROM trigger tr WHERE tr.id = e.data->>'launchTriggerId'
 AND tr.last_fire_at >= $1::timestamptz - interval '1 day'
 AND e.started_at >= tr.created_at
 AND (tr.session_id = e.session_id OR tr.bot_id = e.bot_id)
)`)
	}
	if project != nil {
		params = append(params, *project)
		baseConds = append(baseConds, fmt.Sprintf("e.project_id = $%d", len(params)))
	}
	conds := []string{}
	needCategory := false
	needWorkRole := slices.Contains(dims, analyticsWorkRole)
	for _, f := range filters {
		if len(f.values) > 0 && f.dim == contract.AnalyticsDimensionCategory {
			needCategory = true
		}
		appendStringFilter(&conds, &params, analyticsDimExpr[f.dim], f.values)
	}
	filterSQL := ""
	if len(conds) > 0 {
		filterSQL = " WHERE " + strings.Join(conds, " AND ")
	}

	dimCols := make([]string, len(dims))
	dimNullChecks := make([]string, len(dims))
	dimGroupCols := make([]string, len(dims))
	for i, d := range dims {
		if d == contract.AnalyticsDimensionCategory {
			needCategory = true
		}
		expr := analyticsDimExpr[d]
		col := fmt.Sprintf("dim_%d", i)
		dimCols[i] = fmt.Sprintf("coalesce(nullif(%s, ''), 'unknown') AS %s", expr, col)
		dimNullChecks[i] = fmt.Sprintf("(nullif(%s, '') IS NULL)", expr)
		dimGroupCols[i] = col
	}
	unknownExpr := "false"
	if len(dimNullChecks) > 0 {
		unknownExpr = strings.Join(dimNullChecks, " OR ")
	}

	ctes := []string{
		`conn_meta AS MATERIALIZED (SELECT m.id::text AS id, m.provider::text AS provider FROM fleet_conn_meta_all() m)`,
	}
	if needCategory {
		ctes = append(ctes, `agent_cats AS MATERIALIZED (
 SELECT da.id, nullif((dar.content::jsonb)->>'category', '') AS category
 FROM definition da
 JOIN definition_revision dar ON dar.kind = da.kind AND dar.id = da.id AND dar.revision = da.head
 WHERE da.kind = 'agent' AND dar.content IS NOT NULL AND left(dar.content, 1) = '{'
)`)
	}
	ctes = append(ctes,
		fmt.Sprintf(`base_leaves AS (%s WHERE %s)`, analyticsBaseLeavesSelect(needCategory, needWorkRole, wantCalls, system != nil && (*system == contract.SystemActivityInclude || *system == contract.SystemActivityOnly), cost), strings.Join(baseConds, " AND ")),
		fmt.Sprintf(`leaves AS (
 SELECT l.*, %s%s
 FROM base_leaves l%s
)`,
			func() string {
				if len(dimCols) > 0 {
					return strings.Join(dimCols, ", ") + ", "
				}
				return ""
			}(),
			fmt.Sprintf("(%s) AS has_unknown_dim", unknownExpr),
			filterSQL),
	)
	leavesBaseSQL := "WITH " + strings.Join(ctes, ",\n")
	windowVisibleExpr := "0::bigint"
	if needWindowVisible {
		windowVisibleExpr = "(SELECT count(*) FROM execution_spend WHERE started_at >= $1 AND started_at < $2) + (SELECT count(*) FROM tool_call_receipt WHERE started_at >= $1 AND started_at < $2)"
	}
	measureSQL := sqlMeasureSelect(wantP50, wantP95)

	var querySQL string
	if cost {
		querySQL = leavesBaseSQL + ",\n" + analyticsLeafCostCTEs + ",\n"
	} else {
		querySQL = leavesBaseSQL + ",\n"
	}
	if !cost {
		querySQL = strings.TrimSuffix(querySQL, ",\n") + "\n"
	}

	dimListSQL := strings.Join(dimGroupCols, ", ")
	if len(dims) == 0 {
		if cost {
			querySQL += fmt.Sprintf(`cost_agg AS (
 SELECT currency, cost_basis, sum(amount)::float8 AS value, sum(unpriced)::bigint AS unpriced,
  coalesce(jsonb_agg(DISTINCT jsonb_build_object('id', price_id, 'observedAt', obs_ms)) FILTER (WHERE price_id IS NOT NULL), '[]'::jsonb) AS prices
 FROM leaf_cost_items
 GROUP BY currency, cost_basis
),
cost_json AS (
 SELECT coalesce(jsonb_agg(jsonb_build_object('currency', currency, 'basis', cost_basis, 'value', value, 'prices', prices, 'unpriced', unpriced)), '[]'::jsonb) AS costs
 FROM cost_agg
)
SELECT true AS is_total, '[]'::jsonb AS dims, %s AS stats, (SELECT costs FROM cost_json) AS costs,
 %s AS window_visible,
 (count(*) FILTER (WHERE has_unknown_dim))::bigint AS unknown_cnt
FROM leaves`, measureSQL, windowVisibleExpr)
		} else {
			querySQL += fmt.Sprintf(`SELECT true AS is_total, '[]'::jsonb AS dims, %s AS stats, '[]'::jsonb AS costs,
 %s AS window_visible,
 (count(*) FILTER (WHERE has_unknown_dim))::bigint AS unknown_cnt
FROM leaves`, measureSQL, windowVisibleExpr)
		}
	} else {
		dimJSONBuild := "jsonb_build_array(" + dimListSQL + ")"
		if cost {
			querySQL += fmt.Sprintf(`metrics_agg AS (
 SELECT (GROUPING(dim_0) = 1) AS is_total,
  CASE WHEN GROUPING(dim_0) = 1 THEN '[]'::jsonb ELSE %s END AS dims,
  %s,
  %s AS stats,
  (count(*) FILTER (WHERE has_unknown_dim))::bigint AS unknown_cnt
 FROM leaves
 GROUP BY GROUPING SETS ((%s), ())
),
cost_grouped AS (
 SELECT (GROUPING(dim_0) = 1) AS is_total,
  CASE WHEN GROUPING(dim_0) = 1 THEN '[]'::jsonb ELSE %s END AS dims,
  currency, cost_basis, sum(amount)::float8 AS value, sum(unpriced)::bigint AS unpriced,
  coalesce(jsonb_agg(DISTINCT jsonb_build_object('id', price_id, 'observedAt', obs_ms)) FILTER (WHERE price_id IS NOT NULL), '[]'::jsonb) AS prices
 FROM leaf_cost_items
 GROUP BY GROUPING SETS ((%s, currency, cost_basis), (currency, cost_basis))
),
cost_json AS (
 SELECT is_total, dims,
  coalesce(jsonb_agg(jsonb_build_object('currency', currency, 'basis', cost_basis, 'value', value, 'prices', prices, 'unpriced', unpriced)), '[]'::jsonb) AS costs
 FROM cost_grouped
 GROUP BY is_total, dims
)
SELECT m.is_total, m.dims, m.stats, coalesce(c.costs, '[]'::jsonb) AS costs,
 %s AS window_visible,
 m.unknown_cnt
FROM metrics_agg m
LEFT JOIN cost_json c ON c.is_total = m.is_total AND c.dims = m.dims
ORDER BY m.is_total ASC, %s`, dimJSONBuild, dimListSQL, measureSQL, dimListSQL,
				dimJSONBuild, dimListSQL, windowVisibleExpr,
				func() string {
					parts := make([]string, len(dims))
					for i := range dims {
						parts[i] = fmt.Sprintf("m.dim_%d ASC NULLS LAST", i)
					}
					return strings.Join(parts, ", ")
				}())
		} else {
			querySQL += fmt.Sprintf(`SELECT (GROUPING(dim_0) = 1) AS is_total,
 CASE WHEN GROUPING(dim_0) = 1 THEN '[]'::jsonb ELSE %s END AS dims,
 %s AS stats,
 '[]'::jsonb AS costs,
 %s AS window_visible,
 (count(*) FILTER (WHERE has_unknown_dim))::bigint AS unknown_cnt
FROM leaves
GROUP BY GROUPING SETS ((%s), ())
ORDER BY is_total ASC, %s`, dimJSONBuild, measureSQL, windowVisibleExpr, dimListSQL,
				func() string {
					parts := make([]string, len(dims))
					for i := range dims {
						parts[i] = fmt.Sprintf("dim_%d ASC NULLS LAST", i)
					}
					return strings.Join(parts, ", ")
				}())
		}
	}

	return querySQL, params
}

const (
	analyticsNumericRegex = `^[-+]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$`
	analyticsLeafFilter   = `e.kind NOT IN ('pipeline_run', 'pipeline_step') AND NOT (e.kind = 'child_agent' AND t.execution_id IS NULL)`
)

// analyticsDimExpr maps every contract AnalyticsDimension to its nullable PostgreSQL expression
// over the leaves CTE alias `l` (sourced strictly from typed execution/join columns).
// Balancing groups only its shipped role profiles. The recovery class reference
// distinguishes stronger recovery turns from ordinary turns of coding-worker.
const analyticsWorkRole contract.AnalyticsDimension = "work_role"

var analyticsDimExpr = map[contract.AnalyticsDimension]string{
	analyticsWorkRole:                           `l.work_role`,
	contract.AnalyticsDimensionDay:              `to_char(l.started_at AT TIME ZONE 'UTC', 'YYYY-MM-DD')`,
	contract.AnalyticsDimensionHour:             `to_char(l.started_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24":00:00Z"')`,
	contract.AnalyticsDimensionWeek:             `to_char(date_trunc('week', l.started_at AT TIME ZONE 'UTC'), 'YYYY-MM-DD')`,
	contract.AnalyticsDimensionProject:          `l.project_id`,
	contract.AnalyticsDimensionKind:             `l.kind`,
	contract.AnalyticsDimensionParent:           `l.parent_execution_id`,
	contract.AnalyticsDimensionPipeline:         `l.pipeline_id`,
	contract.AnalyticsDimensionPipelineRevision: `l.pipeline_revision::text`,
	contract.AnalyticsDimensionStep:             `l.step_id`,
	contract.AnalyticsDimensionProfileId:        `l.profile_id`,
	contract.AnalyticsDimensionProfileRevision:  `l.profile_revision::text`,
	contract.AnalyticsDimensionHarness:          `l.harness`,
	contract.AnalyticsDimensionModel:            `l.model`,
	contract.AnalyticsDimensionProvider:         `l.provider`,
	contract.AnalyticsDimensionAccount:          `l.account_id`,
	contract.AnalyticsDimensionHost:             `l.host_id`,
	contract.AnalyticsDimensionConnection:       `l.connection`,
	contract.AnalyticsDimensionExperiment:       `l.experiment_id`,
	contract.AnalyticsDimensionVariant:          `l.variant`,
	contract.AnalyticsDimensionState:            `l.state`,
	contract.AnalyticsDimensionOutcome:          `l.outcome`,
	contract.AnalyticsDimensionPerson:           `l.person`,
	contract.AnalyticsDimensionPurpose:          `l.purpose`,
	contract.AnalyticsDimensionCategory:         `l.category`,
	contract.AnalyticsDimensionBot:              `l.bot_id`,
	contract.AnalyticsDimensionTrigger:          `l.trigger`,
	contract.AnalyticsDimensionQuiet:            `l.quiet`,
	contract.AnalyticsDimensionApp:              `l.app_id`,
}

// analyticsBaseLeavesSelect builds the column projection over `execution e` + `execution_totals t` + `conn_meta`,
// each connection found by a subquery in its own column: a question that asks for neither cost nor provider then drops
// every column it does not read (`leaves` is not MATERIALIZED), and never unpacks `data`, tens of KB a run,
// skipping agent definition JSONB parsing and tool_calls jsonb_each unless requested.
func analyticsBaseLeavesSelect(needCategory, needWorkRole, needCalls, systemCalls, dataOnce bool) string {
	// A question with cost reads `leaves` twice, so PostgreSQL computes every column of every run, and each
	// `e.data->>` unpacks the stored value again. dataOnce unpacks it once per run. Without cost the columns
	// that nobody reads are dropped as before, and an unpacking of its own would be the loss.
	val := func(key string) string { return "e.data->>'" + key + "'" }
	botContext, freeData, dataJoin := "e.data->'botContext'", "e.data", ""
	if dataOnce {
		val = func(key string) string { return `x."` + key + `"` }
		botContext, freeData = `x."botContext"`, `jsonb_build_object('billed', x."billed", 'outcome', x."outcome")`
		dataJoin = `
 CROSS JOIN LATERAL jsonb_to_record(CASE WHEN jsonb_typeof(e.data) = 'object' THEN e.data END) AS x("launchTriggerId" text, "automationSource" text, "automationQuiet" text, "botContext" jsonb,
  "connection" text, "provider" text, "tool" text, "outcome" text, "startedAt" text, "billed" text)`
	}
	source := "execution"
	wall, wallBasis, active, activeBasis := "t.wall_ms", "coalesce(t.wall_ms_basis, 'unavailable')", "t.active_ms", "coalesce(t.active_ms_basis, 'unavailable')"
	hasTotals := "t.execution_id IS NOT NULL"
	if systemCalls {
		source = "execution_observation"
		wall = "coalesce(t.wall_ms, e.telemetry_wall_ms)"
		active = "coalesce(t.active_ms, e.telemetry_wall_ms)"
		wallBasis = "coalesce(t.wall_ms_basis, CASE WHEN e.telemetry_wall_ms IS NOT NULL THEN 'measured' ELSE 'unavailable' END)"
		activeBasis = "coalesce(t.active_ms_basis, CASE WHEN e.telemetry_wall_ms IS NOT NULL THEN 'measured' ELSE 'unavailable' END)"
		hasTotals += " OR e.telemetry_wall_ms IS NOT NULL"
	}
	catExpr := "NULL::text AS category,"
	catJoin := ""
	if needCategory {
		catExpr = "ac.category AS category,"
		catJoin = "\n LEFT JOIN agent_cats ac ON ac.id = e.profile_id"
	}
	var workRole string
	if needWorkRole {
		workRole = `CASE e.profile_id
   WHEN 'coding-worker' THEN CASE WHEN e.definitions @> '[{"kind":"model-class","id":"coding-recovery"}]' THEN 'coding-recovery' ELSE 'coding' END
   WHEN 'codex-reviewer' THEN 'reviewer'
   WHEN 'claude-reviewer' THEN 'reviewer'
   WHEN 'codex-designer' THEN 'designer'
   WHEN 'pm' THEN 'strong'
  END AS work_role,`
	}
	callsExpr := `0::bigint AS leaf_calls,
  0::bigint AS leaf_call_errors`
	if needCalls {
		callsExpr = `(CASE WHEN e.kind = 'tool_run' THEN 1::bigint
        ELSE coalesce((SELECT sum((v->>'calls')::bigint) FROM jsonb_each(coalesce(t.tool_calls->'byTool', '{}'::jsonb)) kv(k, v) WHERE (v->>'calls') ~ '^[0-9]+$'), 0)
           + coalesce((CASE WHEN (t.tool_calls->'other'->>'calls') ~ '^[0-9]+$' THEN (t.tool_calls->'other'->>'calls')::bigint END), 0)
   END) AS leaf_calls,
  (CASE WHEN e.kind = 'tool_run' THEN (CASE WHEN e.state IN ('failed', 'cancelled') THEN 1::bigint ELSE 0::bigint END)
        ELSE coalesce((SELECT sum((v->>'errors')::bigint) FROM jsonb_each(coalesce(t.tool_calls->'byTool', '{}'::jsonb)) kv(k, v) WHERE (v->>'errors') ~ '^[0-9]+$'), 0)
           + coalesce((CASE WHEN (t.tool_calls->'other'->>'errors') ~ '^[0-9]+$' THEN (t.tool_calls->'other'->>'errors')::bigint END), 0)
   END) AS leaf_call_errors`
	}
	return `
 SELECT
  e.id,
  e.kind::text AS kind,
  e.state::text AS state,
  e.project_id,
  e.task_id,
  e.session_id,
  e.bot_id,
  coalesce(nullif(` + val("launchTriggerId") + `, ''), nullif(` + val("automationSource") + `, ''),
           'builtin:' || nullif(` + botContext + `->>'cause', '')) AS trigger,
  coalesce(` + val("automationQuiet") + `, ` + botContext + `->>'quiet') AS quiet,
  e.app_id,
  e.parent_execution_id,
  e.pipeline_id,
  e.pipeline_revision,
  e.step_id,
  e.profile_id,
  e.profile_revision,
  CASE
   WHEN e.system_actor IS NOT NULL THEN 'system'
   WHEN e.experiment_id IS NOT NULL THEN 'lab'
   WHEN coalesce(e.task_id, e.review_task_id) IS NOT NULL THEN 'task'
   WHEN e.session_id IS NOT NULL THEN 'conversation'
   ELSE 'other'
  END AS purpose,
  ` + catExpr + workRole + `
  e.harness,
  coalesce(t.model, e.model) AS model,
  coalesce((SELECT c.provider FROM conn_meta c WHERE c.id = (SELECT 'connection:' || nullif(` + val("connection") + `, ''))),
   (SELECT c.provider FROM conn_meta c WHERE c.id = e.account_id), nullif(` + val("provider") + `, ''), CASE e.harness WHEN 'codex' THEN 'openai' WHEN 'claude' THEN 'anthropic' WHEN 'antigravity' THEN 'google' END) AS provider,
  e.account_id,
  e.host_id,
  nullif(` + val("connection") + `, '') AS connection,
  nullif(` + val("tool") + `, '') AS tool_name,
  e.experiment_id,
  e.variant,
  e.system_actor,
  coalesce(nullif(` + val("outcome") + `, ''), CASE WHEN e.state IN ('succeeded', 'failed', 'cancelled') THEN e.state::text END) AS outcome,
  coalesce(e.directed_by, t.directed_by) AS person,
  e.started_at,
  e.ended_at,
  coalesce(e.started_at, CASE WHEN ` + val("startedAt") + ` ~ '^[0-9]{1,15}$' THEN to_timestamp((` + val("startedAt") + `)::bigint / 1000.0) END, e.ended_at, e.last_seen_at) AS leaf_at,
  (` + hasTotals + `) AS has_totals,
  (coalesce(t.billing_basis, '') = 'subscription') AS is_sub,
  t.tokens_input,
  coalesce(t.tokens_input_basis, 'unavailable') AS tokens_input_basis,
  t.tokens_reasoning,
  coalesce(t.tokens_reasoning_basis, 'unavailable') AS tokens_reasoning_basis,
  t.api_ms,
  coalesce(t.api_ms_basis, 'unavailable') AS api_ms_basis,
  t.tokens_output,
  coalesce(t.tokens_output_basis, 'unavailable') AS tokens_output_basis,
  t.tokens_cache_read,
  coalesce(t.tokens_cache_read_basis, 'unavailable') AS tokens_cache_read_basis,
  t.tokens_cache_write,
  coalesce(t.tokens_cache_write_basis, 'unavailable') AS tokens_cache_write_basis,
  t.tokens_long,
  ` + wall + ` AS wall_ms,
  ` + wallBasis + ` AS wall_ms_basis,
  ` + active + ` AS active_ms,
  ` + activeBasis + ` AS active_ms_basis,
  t.cpu_ms,
  coalesce(t.cpu_ms_basis, 'unavailable') AS cpu_ms_basis,
  t.peak_memory_bytes,
  coalesce(t.peak_memory_bytes_basis, 'unavailable') AS peak_memory_bytes_basis,
  coalesce(t.turn_count, 0)::bigint AS turn_count,
  t.tool_calls,
  coalesce(t.tool_calls_basis, 'unavailable') AS tool_calls_basis,
  t.connection_cost,
  -- priced by model and token kind (an agent run, a model tool call), else by the connection's usage
  (CASE WHEN e.kind = 'tool_run' THEN nullif(coalesce(t.model, e.model), '') IS NOT NULL ELSE t.connection_cost IS NULL END) AS by_tokens,
  fleet_free_call(e.kind::text, ` + freeData + `, t.connection_cost) AS free_call,
  coalesce(t.connection_cost_basis, 'unavailable') AS connection_cost_basis,
  coalesce(` + val("connection") + `, '') || '/' || coalesce(` + val("tool") + `, '') AS conn_subject,
  nullif(t.connection_cost->>'unit', '') AS conn_unit,
  CASE
   WHEN t.connection_cost IS NOT NULL AND coalesce(t.connection_cost->>'credits', CASE WHEN t.connection_cost->>'unit' = 'credits' THEN t.connection_cost->>'amount' END) ~ '` + analyticsNumericRegex + `'
   THEN coalesce(t.connection_cost->>'credits', CASE WHEN t.connection_cost->>'unit' = 'credits' THEN t.connection_cost->>'amount' END)::float8
  END AS credits,
  CASE WHEN t.connection_cost IS NOT NULL AND t.connection_cost_basis = 'measured' THEN
   CASE
    WHEN nullif(t.connection_cost->>'currency', '') ~ '^[A-Z]{3}$'
     AND coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency')) ~ '` + analyticsNumericRegex + `'
     THEN t.connection_cost->>'currency'
    WHEN nullif(t.connection_cost->>'unit', '') ~ '^[A-Z]{3}$'
     AND coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit')) ~ '` + analyticsNumericRegex + `'
     THEN t.connection_cost->>'unit'
   END
  END AS direct_currency,
  CASE WHEN t.connection_cost IS NOT NULL AND t.connection_cost_basis = 'measured' THEN
   CASE
    WHEN nullif(t.connection_cost->>'currency', '') ~ '^[A-Z]{3}$'
     AND coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency')) ~ '` + analyticsNumericRegex + `'
     THEN coalesce(t.connection_cost->>'cost', t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'currency'))::numeric
    WHEN nullif(t.connection_cost->>'unit', '') ~ '^[A-Z]{3}$'
     AND coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit')) ~ '` + analyticsNumericRegex + `'
     THEN coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit'))::numeric
   END
  END AS direct_amount,
  CASE
   WHEN t.connection_cost IS NOT NULL AND coalesce(t.connection_cost->>'amount', CASE WHEN nullif(t.connection_cost->>'unit', '') IS NOT NULL THEN t.connection_cost->>(t.connection_cost->>'unit') END) ~ '` + analyticsNumericRegex + `'
   THEN coalesce(t.connection_cost->>'amount', t.connection_cost->>(t.connection_cost->>'unit'))::numeric
  END AS conn_amount,
  ` + callsExpr + `
 FROM ` + source + ` e
 LEFT JOIN execution_totals t ON t.execution_id = e.id` + catJoin + dataJoin
}

// analyticsLeafCostCTEs assumes a `leaves` CTE is in scope and prices every leaf (fleet_spend_items) BEFORE any outer
// GROUP BY (`CA-04`).
const analyticsLeafCostCTEs = `
leaf_cost_items AS (
 SELECT l.*, ci.currency, ci.cost_basis, ci.amount, ci.price_id, ci.obs_ms, ci.unpriced
 FROM leaves l
 CROSS JOIN LATERAL fleet_spend_items(l.kind, l.by_tokens, l.free_call, l.is_sub, l.direct_currency, l.direct_amount, l.conn_subject, l.conn_unit, l.conn_amount,
  l.connection_cost IS NOT NULL, l.model, l.leaf_at, l.tokens_input, l.tokens_output, l.tokens_cache_read, l.tokens_cache_write, l.tokens_long) ci
)`

func appendStringFilter(conds *[]string, params *[]any, expr string, vals []string) {
	if len(vals) == 0 {
		return
	}
	*params = append(*params, vals)
	*conds = append(*conds, fmt.Sprintf("coalesce(nullif(%s, ''), 'unknown') = ANY($%d)", expr, len(*params)))
}

func sqlMeasureSelect(wantP50, wantP95 bool) string {
	p50Expr := "NULL::float8"
	if wantP50 {
		p50Expr = "(percentile_cont(0.5) WITHIN GROUP (ORDER BY wall_ms))::float8"
	}
	p95Expr := "NULL::float8"
	if wantP95 {
		p95Expr = "(percentile_cont(0.95) WITHIN GROUP (ORDER BY wall_ms))::float8"
	}
	return `jsonb_build_object(
 'count', count(*)::bigint,
 'failed', (count(*) FILTER (WHERE state = 'failed'))::bigint,
 'tokensIn', sum(tokens_input)::float8,
 'tokensInHave', (count(*) FILTER (WHERE tokens_input IS NOT NULL))::bigint,
 'tokensInSub', (count(*) FILTER (WHERE tokens_input IS NOT NULL AND tokens_input_basis = 'subscription'))::bigint,
 'tokensInEst', (count(*) FILTER (WHERE tokens_input IS NOT NULL AND tokens_input_basis = 'estimated'))::bigint,
 'tokensInExpected', (count(*) FILTER (WHERE kind IN ('agent_run', 'child_agent') OR tokens_input IS NOT NULL))::bigint,
 'tokensOut', sum(tokens_output)::float8,
 'tokensOutHave', (count(*) FILTER (WHERE tokens_output IS NOT NULL))::bigint,
 'tokensOutSub', (count(*) FILTER (WHERE tokens_output IS NOT NULL AND tokens_output_basis = 'subscription'))::bigint,
 'tokensOutEst', (count(*) FILTER (WHERE tokens_output IS NOT NULL AND tokens_output_basis = 'estimated'))::bigint,
 'tokensOutExpected', (count(*) FILTER (WHERE kind IN ('agent_run', 'child_agent') OR tokens_output IS NOT NULL))::bigint,
 'tokensCR', sum(tokens_cache_read)::float8,
 'tokensCRHave', (count(*) FILTER (WHERE tokens_cache_read IS NOT NULL))::bigint,
 'tokensCRSub', (count(*) FILTER (WHERE tokens_cache_read IS NOT NULL AND tokens_cache_read_basis = 'subscription'))::bigint,
 'tokensCREst', (count(*) FILTER (WHERE tokens_cache_read IS NOT NULL AND tokens_cache_read_basis = 'estimated'))::bigint,
 'tokensCRExpected', (count(*) FILTER (WHERE kind IN ('agent_run', 'child_agent') OR tokens_cache_read IS NOT NULL))::bigint,
 'tokensCW', sum(tokens_cache_write)::float8,
 'tokensCWHave', (count(*) FILTER (WHERE tokens_cache_write IS NOT NULL))::bigint,
 'tokensCWSub', (count(*) FILTER (WHERE tokens_cache_write IS NOT NULL AND tokens_cache_write_basis = 'subscription'))::bigint,
 'tokensCWEst', (count(*) FILTER (WHERE tokens_cache_write IS NOT NULL AND tokens_cache_write_basis = 'estimated'))::bigint,
 'tokensCWExpected', (count(*) FILTER (WHERE kind IN ('agent_run', 'child_agent') OR tokens_cache_write IS NOT NULL))::bigint,
 'wallMs', sum(wall_ms)::float8,
 'wallMsP50', ` + p50Expr + `,
 'wallMsP95', ` + p95Expr + `,
 'wallMsHave', (count(*) FILTER (WHERE wall_ms IS NOT NULL))::bigint,
 'wallMsSub', (count(*) FILTER (WHERE wall_ms IS NOT NULL AND wall_ms_basis = 'subscription'))::bigint,
 'wallMsEst', (count(*) FILTER (WHERE wall_ms IS NOT NULL AND wall_ms_basis = 'estimated'))::bigint,
 'wallMsExpected', count(*)::bigint,
 'activeMs', sum(active_ms)::float8,
 'activeMsHave', (count(*) FILTER (WHERE active_ms IS NOT NULL))::bigint,
 'activeMsSub', (count(*) FILTER (WHERE active_ms IS NOT NULL AND active_ms_basis = 'subscription'))::bigint,
 'activeMsEst', (count(*) FILTER (WHERE active_ms IS NOT NULL AND active_ms_basis = 'estimated'))::bigint,
 'activeMsExpected', count(*)::bigint,
 'cpuMs', sum(cpu_ms)::float8,
 'cpuMsHave', (count(*) FILTER (WHERE cpu_ms IS NOT NULL))::bigint,
 'cpuMsSub', (count(*) FILTER (WHERE cpu_ms IS NOT NULL AND cpu_ms_basis = 'subscription'))::bigint,
 'cpuMsEst', (count(*) FILTER (WHERE cpu_ms IS NOT NULL AND cpu_ms_basis = 'estimated'))::bigint,
 'cpuMsExpected', (count(*) FILTER (WHERE kind <> 'tool_run' OR cpu_ms IS NOT NULL))::bigint,
 'peakMem', max(peak_memory_bytes)::float8,
 'peakMemHave', (count(*) FILTER (WHERE peak_memory_bytes IS NOT NULL))::bigint,
 'peakMemSub', (count(*) FILTER (WHERE peak_memory_bytes IS NOT NULL AND peak_memory_bytes_basis = 'subscription'))::bigint,
 'peakMemEst', (count(*) FILTER (WHERE peak_memory_bytes IS NOT NULL AND peak_memory_bytes_basis = 'estimated'))::bigint,
 'peakMemExpected', (count(*) FILTER (WHERE kind <> 'tool_run' OR peak_memory_bytes IS NOT NULL))::bigint,
 'calls', sum(CASE WHEN kind = 'tool_run' OR tool_calls IS NOT NULL THEN leaf_calls END)::float8,
 'callsHave', (count(*) FILTER (WHERE kind = 'tool_run' OR tool_calls IS NOT NULL))::bigint,
 'callsExpected', (count(*) FILTER (WHERE kind IN ('agent_run', 'child_agent', 'tool_run')))::bigint,
 'credits', sum(credits)::float8,
 'creditsHave', (count(*) FILTER (WHERE credits IS NOT NULL))::bigint,
 'creditsExpected', (count(*) FILTER (WHERE credits IS NOT NULL OR conn_unit = 'credits'))::bigint
) || jsonb_build_object(
 'tokensReasoning', sum(tokens_reasoning)::float8,
 'tokensReasoningHave', (count(*) FILTER (WHERE tokens_reasoning IS NOT NULL))::bigint,
 'tokensReasoningSub', (count(*) FILTER (WHERE tokens_reasoning IS NOT NULL AND tokens_reasoning_basis = 'subscription'))::bigint,
 'tokensReasoningEst', (count(*) FILTER (WHERE tokens_reasoning IS NOT NULL AND tokens_reasoning_basis = 'estimated'))::bigint,
 'tokensReasoningExpected', (count(*) FILTER (WHERE kind IN ('agent_run', 'child_agent') OR tokens_reasoning IS NOT NULL))::bigint,
 'apiMs', sum(api_ms)::float8,
 'apiMsHave', (count(*) FILTER (WHERE api_ms IS NOT NULL))::bigint,
 'apiMsSub', (count(*) FILTER (WHERE api_ms IS NOT NULL AND api_ms_basis = 'subscription'))::bigint,
 'apiMsEst', (count(*) FILTER (WHERE api_ms IS NOT NULL AND api_ms_basis = 'estimated'))::bigint,
 'apiMsExpected', (count(*) FILTER (WHERE kind IN ('agent_run', 'child_agent') OR api_ms IS NOT NULL))::bigint
)`
}

// Lists (task_page, sessions_list, list_membership, nav_counts): a list's filter is read once into a rowFilter; its
// conditions, group and sort keys come from the allowlists below, every filter value is a bind parameter, and the rows
// scan into the typed rows of tasks.go (taskListDBRow) and sessions.go (sessionListDBRow).

// rowFilter: a list filter as sent. HasProjects: projectId was sent (Projects, and ProjectsNull for null, work
// outside projects); HasExclude: excludeProjectId was sent ("-" in Exclude is null: no project, as the other
// operations name it); States: the state filter (an element that is not a string reads ""); Search: the list search
// syntax (search.go parseSearchQuery); Archived: archived sessions instead of the others. Sessions only: BotIDs,
// Subjects, Rooms and Origins (each matches any of its values) and Listed (false: the hidden conversations instead).
type rowFilter struct {
	Untriaged    bool
	ChangedSince *time.Time
	HasProjects  bool
	Projects     []string
	ProjectsNull bool
	HasExclude   bool
	Exclude      []string
	States       []string
	Search       *string
	Archived     bool
	BotIDs       []string
	FoldQuiet    bool
	Subjects     []string
	Rooms        []string
	Origins      []string
	Listed       *bool
	PMProject    string
	// Pins: the caller's pinned Tasks rows (rowPins.tasks, OR-12), which join the list inside its project scope whatever its
	// states, search and triage; rows and counts read the same condition (design-system/README.md#counts-are-views).
	Pins []string
}

// rowFilterOf reads a filter as sent (a null projectId item is work outside projects, which a typed list of strings
// cannot hold). A field the list does not implement, or one of the wrong type, is a 400, never a silent "all rows".
func rowFilterOf(raw json.RawMessage, known ...string) (rowFilter, error) {
	var f rowFilter
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return f, nil
	}
	names := make([]string, 0, len(fields))
	for k := range fields {
		names = append(names, k)
	}
	slices.Sort(names)
	jsonKind := func(v json.RawMessage) byte {
		v = bytes.TrimSpace(v)
		if len(v) == 0 {
			return 0
		}
		return v[0]
	}
	for _, k := range names {
		if !slices.Contains(known, k) {
			return f, fail(400, "Unknown filter field "+k+"; this list takes "+strings.Join(known, ", "))
		}
		v, ok := fields[k], false
		switch k {
		case "state", "excludeProjectId":
			ok = jsonKind(v) == '['
		case "projectId":
			var l []json.RawMessage
			ok = jsonKind(v) == '[' && json.Unmarshal(v, &l) == nil && len(l) > 0
		case "search", "pmProject", "view":
			ok = jsonKind(v) == '"'
			if ok && k == "pmProject" {
				ok = json.Unmarshal(v, &f.PMProject) == nil && idOK(f.PMProject)
			}
		case "changedSince":
			var epoch int64
			ok = json.Unmarshal(v, &epoch) == nil && epoch > 0 && epoch <= 999999999999999
			if ok {
				at := time.UnixMilli(epoch)
				f.ChangedSince = &at
			}
		case "archived", "listed", "untriaged", "pins":
			ok = jsonKind(v) == 't' || jsonKind(v) == 'f'
		case "botId", "subject", "room", "origin":
			var l []string
			ok = jsonKind(v) == '[' && json.Unmarshal(v, &l) == nil && len(l) > 0
		}
		if !ok {
			return f, fail(400, "Invalid filter field "+k)
		}
	}
	// ids: the strings of a project list and whether it holds null; any other element is a 400.
	ids := func(field string) ([]string, bool, error) {
		var l []*string
		if err := json.Unmarshal(fields[field], &l); err != nil {
			return nil, false, fail(400, "Invalid "+field)
		}
		out, null := []string{}, false
		for _, x := range l {
			if x == nil {
				null = true
			} else {
				out = append(out, *x)
			}
		}
		return out, null, nil
	}
	var err error
	if _, f.HasProjects = fields["projectId"]; f.HasProjects {
		if f.Projects, f.ProjectsNull, err = ids("projectId"); err != nil {
			return f, err
		}
	}
	if _, f.HasExclude = fields["excludeProjectId"]; f.HasExclude {
		var null bool
		if f.Exclude, null, err = ids("excludeProjectId"); err != nil {
			return f, err
		}
		if null {
			f.Exclude = append(f.Exclude, "-")
		}
	}
	if v, ok := fields["state"]; ok {
		var l []json.RawMessage
		json.Unmarshal(v, &l)
		for _, x := range l {
			var s string
			json.Unmarshal(x, &s)
			f.States = append(f.States, s)
		}
	}
	if v, ok := fields["search"]; ok {
		var s string
		json.Unmarshal(v, &s)
		f.Search = &s
	}
	if v, ok := fields["untriaged"]; ok {
		json.Unmarshal(v, &f.Untriaged)
	}
	if v, ok := fields["archived"]; ok {
		json.Unmarshal(v, &f.Archived)
	}
	if v, ok := fields["listed"]; ok {
		f.Listed = new(bool)
		json.Unmarshal(v, f.Listed)
	}
	for k, to := range map[string]*[]string{"botId": &f.BotIDs, "subject": &f.Subjects, "room": &f.Rooms, "origin": &f.Origins} {
		if v, ok := fields[k]; ok {
			json.Unmarshal(v, to)
		}
	}
	for _, o := range f.Origins {
		if !slices.Contains(sessionOrigins, o) {
			return f, fail(400, "origin must be one of "+strings.Join(sessionOrigins, ", "))
		}
	}
	return f, nil
}

// projectConds: the projectId filter and the excludeProjectId exclusion (the person's ignored projects, OR-34; a
// project in both is left out) as conditions on col; set (not empty): a text[] expression of more projects a row
// belongs to, which projectId matches too (a conversation's project set). The exclusion stays on col.
func (f rowFilter) projectConds(p *[]any, col, set string, c []string) []string {
	if f.HasProjects {
		o := []string{}
		if len(f.Projects) > 0 {
			*p = append(*p, f.Projects)
			o = append(o, fmt.Sprintf("%s=ANY($%d)", col, len(*p)))
			if set != "" {
				o = append(o, fmt.Sprintf("%s && $%d::text[]", set, len(*p)))
			}
		}
		if f.ProjectsNull {
			o = append(o, col+" IS NULL")
		}
		if len(o) > 0 {
			c = append(c, "("+strings.Join(o, " OR ")+")")
		}
	}
	if f.HasExclude {
		c = projectNotIn(c, p, col, f.Exclude)
	}
	return c
}

// stateConds: the state filter as a condition on expr; a state the list does not have is a 400.
func (f rowFilter) stateConds(p *[]any, expr string, states []string, c []string) ([]string, error) {
	if len(f.States) == 0 {
		return c, nil
	}
	for _, s := range f.States {
		if !slices.Contains(states, s) {
			return nil, fail(400, "Invalid state")
		}
	}
	*p = append(*p, f.States)
	return append(c, fmt.Sprintf("%s=ANY($%d)", expr, len(*p))), nil
}

// projectNotIn: the condition "col is not one of ids" ('-' is no project) appended to c; none when ids is empty. A row
// without a project stays unless '-' is among ids.
func projectNotIn(c []string, p *[]any, col string, ids []string) []string {
	named := slices.DeleteFunc(slices.Clone(ids), func(x string) bool { return x == "-" })
	return notInProjects(c, p, col, named, len(named) < len(ids))
}

// notInProjects: the conditions "col is none of named" and, with null, "col is set" appended to c.
func notInProjects(c []string, p *[]any, col string, named []string, null bool) []string {
	if len(named) > 0 {
		*p = append(*p, named)
		c = append(c, fmt.Sprintf("NOT coalesce(%s=ANY($%d),false)", col, len(*p)))
	}
	if null {
		c = append(c, col+" IS NOT NULL")
	}
	return c
}

func where(c []string) string {
	if len(c) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(c, " AND ")
}

// searchWhere: the list search syntax (parseSearchQuery) as SQL conditions, one syntax for Spotlight and every list
// (OR-36): each word must be in one of the text columns; each field term in its column (state exact, the others contain).
// A field the list has no column for matches nothing, never everything.
func searchWhere(raw string, p *[]any, text []string, fields map[string]string, withState bool) []string {
	s, c := parseSearchQuery(raw), []string{}
	for _, w := range strings.Fields(s.text) {
		*p = append(*p, likePattern(w))
		o := []string{}
		for _, col := range text {
			o = append(o, fmt.Sprintf("lower(coalesce(%s,'')) LIKE $%d", col, len(*p)))
		}
		c = append(c, "("+strings.Join(o, " OR ")+")")
	}
	for _, k := range searchFields {
		v, ok := s.fields[k]
		if !ok {
			continue
		}
		col, has := fields[k]
		switch {
		case !has:
			c = append(c, "false")
		case k == "state" && !withState: // per-state counts: every state, like the state filter
		case k == "state":
			*p = append(*p, strings.ToLower(v))
			c = append(c, fmt.Sprintf("%s=$%d", col, len(*p)))
		default:
			*p = append(*p, likePattern(v))
			c = append(c, fmt.Sprintf("lower(coalesce(%s,'')) LIKE $%d", col, len(*p)))
		}
	}
	return c
}

// sqlJSONTime: a timestamp as its JSON text (to_jsonb), the form the list rows answer with.
func sqlJSONTime(col string) string { return "(to_jsonb(" + col + ")#>>'{}')" }

// Tasks (tasks.go task_page, taskMembership, taskSummary; nav_counts.go).

// sqlTaskState: a task's list state; "held" is a paused task with pause_reason 'held' (fleet-pm-agent.md §4).
const sqlTaskState = "(CASE WHEN t.state='paused' AND t.pause_reason='held' THEN 'held' ELSE t.state::text END)"

type taskGroup struct {
	sql     string
	derived bool
}

var taskGroups = map[string]taskGroup{
	"none":     {"left(t.id,0)", false},
	"priority": {"(CASE t.priority WHEN 'urgent' THEN '1' WHEN 'normal' THEN '2' ELSE '3' END)", false},
	"project":  {"coalesce(t.project_id,'~')", false},
	"agent":    {"coalesce(d.agent,'~')", true},
	"host":     {"coalesce(d.host,'~')", true},
	"state":    {"(CASE " + sqlTaskState + " WHEN 'waiting' THEN '1' WHEN 'failed' THEN '2' WHEN 'in_progress' THEN '3' WHEN 'queued' THEN '4' WHEN 'held' THEN '5' WHEN 'paused' THEN '6' WHEN 'completed' THEN '7' ELSE '8' END)", false},
}

// taskSorts: the second sort key inside a group (owner review P7), ascending numbers; "-" before a name is descending.
// The default is recently changed first. Migrations 47 and 61 index each sort for the priority and project groupings and for no grouping;
// ponytail: the other groupings sort the filtered tasks, add their indexes when those lists outgrow a scan.
var taskSorts = map[string]string{"changed": "(extract(epoch FROM t.updated_at AT TIME ZONE 'UTC')*1000)::float8", "created": "(t.seq::float8)"}

const defaultTaskSort = "-changed"

// defaultTaskGroup is the grouping a view without one uses (view-url.ts DEFAULT_TASK_GROUP).
const defaultTaskGroup = "project"

func taskSortOf(v *string) (string, error) {
	s := defaultTaskSort
	if v != nil && *v != "" {
		s = *v
	}
	expr, ok := taskSorts[strings.TrimPrefix(s, "-")]
	if !ok {
		return "", fail(400, "sort must be changed, created, -changed or -created")
	}
	if strings.HasPrefix(s, "-") {
		return "(-" + expr + ")", nil
	}
	return expr, nil
}

var taskLabels = map[string]string{"priority": "t.priority", "state": sqlTaskState, "project": "t.project_id", "agent": "d.agent", "host": "d.host"}

func groupOf(g *string) (string, taskGroup, error) {
	if g == nil {
		return "none", taskGroups["none"], nil
	}
	G, found := taskGroups[*g]
	if !found {
		return "", G, fail(400, "Invalid group")
	}
	return *g, G, nil
}

// Task columns of the search syntax for task_page (taskWhere); agent and host are subqueries, so every task query can
// use them without a join. agent: the harness of the task's latest execution (task_derived.last_agent;
// task_derived.agent is set only while one runs). The search queries (queries/entities.sql) mirror them.
var taskSearchText = []string{"t.title", "t.id", "t.code"}
var taskSearchFields = map[string]string{"agent": "(SELECT last_agent FROM task_derived WHERE task_id=t.id)", "host": "(SELECT host FROM task_derived WHERE task_id=t.id)",
	"project": "t.project_id", "state": sqlTaskState}

func taskWhere(f rowFilter, p *[]any, withState bool) ([]string, error) {
	scope := f.projectConds(p, "t.project_id", "", []string{})
	c := []string{}
	if f.ChangedSince != nil {
		*p = append(*p, *f.ChangedSince)
		c = append(c, fmt.Sprintf("t.state_at >= $%d", len(*p)))
	}
	if f.Untriaged {
		c = append(c, `t.state='failed' AND EXISTS (SELECT 1 FROM question triage WHERE
			triage.task_id=t.id AND triage.state='open' AND triage.tombstoned_at IS NULL AND triage.data ? 'taskFailureTriage')`)
	}
	if withState {
		var err error
		if c, err = f.stateConds(p, sqlTaskState, listStates, c); err != nil {
			return nil, err
		}
	}
	if f.Search != nil {
		c = append(c, searchWhere(*f.Search, p, taskSearchText, taskSearchFields, withState)...)
	}
	// A pinned row joins the view inside its project scope (OR-12): one condition for the rows and every count.
	if len(f.Pins) > 0 && len(c) > 0 {
		*p = append(*p, f.Pins)
		c = []string{fmt.Sprintf("((%s) OR t.id=ANY($%d))", strings.Join(c, " AND "), len(*p))}
	}
	return append(scope, c...), nil
}

// sqlActiveExec: latest preparing/running execution for task t with its start time, observation, last contact, and stuck problem flag.
var sqlActiveExec = `(SELECT e.state::text AS active_state,` + sqlJSONTime("e.started_at") + ` AS active_started_at,e.observation::text AS active_observation,` +
	sqlJSONTime("e.last_seen_at") + ` AS active_last_seen_at,` +
	`EXISTS (SELECT 1 FROM problem pb WHERE pb.cause='problem:execution:'||e.id||':stuck' AND pb.state='open') AS active_stalled ` +
	`FROM execution e WHERE e.task_id=t.id AND e.kind<>'tool_run' AND e.state IN ('preparing','running') ORDER BY e.seq DESC LIMIT 1)`

// sqlRunBudgetRuns: for an open task t (openTask), the run count of its open run-budget Problem while no live non-tool
// run of the task (a pipeline run or step included), nor a live reviewer run attributed to it by review_task_id, is
// preparing or running; NULL otherwise (TaskRunBudgetRuns, queries/executions.sql, is the task_get read).
var sqlRunBudgetRuns = `(SELECT (pb.data->>'count')::bigint FROM problem pb WHERE t.state::text IN ('queued','in_progress','waiting','paused') ` +
	`AND pb.cause='task-run-budget:'||t.id AND pb.state='open' AND pb.tombstoned_at IS NULL ` +
	`AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.task_id=t.id AND e.kind<>'tool_run' AND e.state IN ('preparing','running') AND e.tombstoned_at IS NULL) ` +
	`AND NOT EXISTS (SELECT 1 FROM execution e WHERE e.review_task_id=t.id AND e.state IN ('preparing','running') AND e.tombstoned_at IS NULL) LIMIT 1) AS run_budget_runs`

// sqlScheduledWait: scheduledWait (tasks.go) for a task row t.
const sqlScheduledWait = `CASE WHEN task_scheduled(t.state, t.not_before, now()) THEN 'scheduled until ' || to_char(t.not_before AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI') || ' UTC' ELSE t.wait_reason END`

// sqlTaskListCols: the columns of taskListDBRow (tasks.go), then its group key g and sort key sk. last_started_at: the
// latest agent turn's start (index execution_task_seq), so a row shows the time since the latest attempt.
// run_work: of an unfinished task only (no page shows it after the end). The latest run is picked before its data is
// opened: in one step, a plan that sorts opens the data (about 40 KB) of every run of the task.
var sqlTaskListCols = "t.id,t.code,t.project_id,t.title,t.state::text AS state,t.pause_reason,t.held_by,t.held_by_name,t.hold_reason," + sqlScheduledWait + " AS wait_reason,t.priority,t.placement," +
	sqlJSONTime("t.created_at") + " AS created_at," + sqlJSONTime("t.updated_at") + " AS updated_at,d.agent,d.host," +
	sqlJSONTime("d.started_at") + " AS started_at,(SELECT count(*) FROM question oq WHERE oq.task_id=t.id AND oq.state='open' AND question_subject_live(oq.id, oq.task_id, oq.data))::bigint AS open_questions," +
	"EXISTS (SELECT 1 FROM question oq WHERE oq.task_id=t.id AND oq.state='open' AND question_asks_person(oq) AND NOT (oq.data ? 'taskFailureTriage') AND question_subject_live(oq.id, oq.task_id, oq.data)) AS asks_you," + sqlJSONTime("t.state_at") +
	" AS state_at,coalesce(d.executions,0)::bigint AS executions,d.last_agent," +
	"(SELECT " + sqlJSONTime("le.started_at") + " FROM execution le WHERE le.task_id=t.id AND le.kind='agent_run' AND le.started_at IS NOT NULL ORDER BY le.seq DESC LIMIT 1) AS last_started_at," +
	"CASE WHEN t.state NOT IN ('completed','cancelled') THEN (SELECT le.data#>'{runHealth,work}' FROM (SELECT data FROM execution WHERE task_id=t.id AND kind='agent_run' ORDER BY seq DESC LIMIT 1) le) END AS run_work," +
	"ae.active_state,ae.active_started_at,ae.active_observation,ae.active_last_seen_at,coalesce(ae.active_stalled,false) AS active_stalled," + sqlRunBudgetRuns

// sqlTaskPage: one task_page page of at most limit rows after the sort key after (nil: the first page).
func sqlTaskPage(f rowFilter, G taskGroup, S string, after []any, limit int) (string, []any, error) {
	p := []any{}
	c, err := taskWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	// No grouping orders by the sort key alone, so the sort's own index serves it (a constant group key would not).
	none := G.sql == taskGroups["none"].sql
	if after != nil {
		if none {
			p = append(p, num(after[1]), fmt.Sprint(after[2]))
			c = append(c, fmt.Sprintf("(%s,t.id) > ($%d::float8,$%d)", S, len(p)-1, len(p)))
		} else {
			p = append(p, fmt.Sprint(after[0]), num(after[1]), fmt.Sprint(after[2]))
			c = append(c, fmt.Sprintf("(%s,%s,t.id) > ($%d,$%d::float8,$%d)", G.sql, S, len(p)-2, len(p)-1, len(p)))
		}
	}
	g, lim := G.sql, "ALL"
	if limit > 0 {
		lim = strconv.Itoa(limit)
	}
	order, outer := g+",", "t.g,"
	if none {
		order, outer = "", ""
	}
	if G.derived {
		return "SELECT " + sqlTaskListCols + ",t.g,t.sk FROM (SELECT t.*," + g + " AS g," + S + " AS sk FROM task t LEFT JOIN task_derived d ON d.task_id=t.id" + where(c) +
			" ORDER BY " + order + S + ",t.id LIMIT " + lim + ") t LEFT JOIN task_derived d ON d.task_id=t.id LEFT JOIN LATERAL " + sqlActiveExec + " ae ON true ORDER BY t.g,t.sk,t.id", p, nil
	}
	return "SELECT " + sqlTaskListCols + ",t.g," + S + " AS sk FROM (SELECT t.*," + g + " AS g FROM task t" + where(c) + " ORDER BY " + order + S +
		",t.id LIMIT " + lim + ") t LEFT JOIN task_derived d ON d.task_id=t.id LEFT JOIN LATERAL " + sqlActiveExec + " ae ON true ORDER BY " + outer + S + ",t.id", p, nil
}

// sqlTaskRows: the rows of ids that the filtered list holds (list_membership), with their group and sort keys.
func sqlTaskRows(f rowFilter, G taskGroup, S string, ids []string) (string, []any, error) {
	p := []any{}
	c, err := taskWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	p = append(p, ids)
	c = append(c, fmt.Sprintf("t.id=ANY($%d)", len(p)))
	return "SELECT " + sqlTaskListCols + "," + G.sql + " AS g," + S + " AS sk FROM task t LEFT JOIN task_derived d ON d.task_id=t.id LEFT JOIN LATERAL " + sqlActiveExec + " ae ON true" + where(c), p, nil
}

// sqlProjectTaskCounts counts the Running view's tasks (with the caller's pins, as the view opens) by project in and out of
// the focus.
func sqlProjectTaskCounts(f rowFilter, pins []string) (string, []any) {
	var args []any
	conditions, _ := taskWhere(rowFilter{States: projectsRunningTasks(), Pins: pins}, &args, true)
	focus := f.projectConds(&args, "t.project_id", "", []string{"true"})
	return "SELECT t.project_id,count(*) AS n,count(*) FILTER (WHERE " + strings.Join(focus, " AND ") +
		") AS focused FROM task t" + where(conditions) + " GROUP BY t.project_id", args
}

// sqlTaskStateCounts: the filtered tasks per state, with the state filter, so each count is the rows task_page returns for
// that state (counts-are-views; listCount rows, g empty); by group too with G.
func sqlTaskStateCounts(f rowFilter, G *taskGroup) (string, []any, error) {
	p := []any{}
	c, err := taskWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	if G == nil {
		return "SELECT ''::text AS g," + sqlTaskState + " AS state,count(*) AS n,NULL::text AS label FROM task t" + where(c) + " GROUP BY 2", p, nil
	}
	return "SELECT " + G.sql + " AS g," + sqlTaskState + " AS state,count(*) AS n,NULL::text AS label " + taskFrom(*G) + where(c) + " GROUP BY 1,2", p, nil
}

// sqlTaskGroups: the groups of the filtered list (with the state filter) in key order, with their labels.
func sqlTaskGroups(f rowFilter, name string, G taskGroup) (string, []any) {
	p := []any{}
	c, _ := taskWhere(f, &p, true)
	return "SELECT " + G.sql + " AS g,''::text AS state,count(*) AS n,min(" + taskLabels[name] + ")::text AS label " + taskFrom(G) + where(c) + " GROUP BY 1 ORDER BY 1", p
}

func taskFrom(G taskGroup) string {
	if G.derived {
		return "FROM task t LEFT JOIN task_derived d ON d.task_id=t.id"
	}
	return "FROM task t"
}

// sqlTaskCount: the counter of the nav: the filtered tasks in the focus (focus: the condition on t.project_id, which
// adds its parameters to p) and in all.
func sqlTaskCount(f rowFilter, focus func(p *[]any, col string) string) (string, []any, error) {
	p := []any{}
	c, err := taskWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	return "SELECT count(*) FILTER (WHERE " + focus(&p, "t.project_id") + "),count(*) FROM task t" + where(c), p, nil
}

// Sessions (sessions.go sessions_list, list_membership; nav_counts.go).

var sessionStates = []string{"idle", "preparing", "running", "waiting", "succeeded", "failed", "cancelled"}

// sqlSessionSelect: every session as a list row. Its state, activity, run count and open questions come from
// session_summary (migration 116), which triggers keep in the same transaction as the writes; the first message is read
// per session by its indexed session_id (migration 77). activity_at is the latest change of the session, its messages
// and events, or the start or end of its executions (the default sort). Not execution.updated_at: host receipts touch it on every observation,
// which is not conversation activity. created_at and archived_at are the session record's (its columns, else its
// payload, matching sessions.go).
const sqlSessionSelect = `SELECT d.id, d.code, d.project_id, d.task_id, d.pipeline_run_id, d.bot_id, d.seq, nullif(d.title,'') AS title,` + sessionModelCols + `,
 d.archived_at, d.actor, d.host_id, d.payload->'agentConfig'->>'harness' AS agent_harness, d.payload->'agentConfig'->>'id' AS profile_id,
 CASE WHEN d.created_at IS NOT NULL THEN (extract(epoch FROM d.created_at)*1000)::bigint::float8 WHEN jsonb_typeof(d.payload->'createdAt')='number' THEN (d.payload->>'createdAt')::float8 END AS created_ms,
 CASE WHEN d.archived_at IS NOT NULL THEN (extract(epoch FROM d.archived_at)*1000)::bigint::float8 WHEN jsonb_typeof(d.payload->'archivedAt')='number' THEN (d.payload->>'archivedAt')::float8 END AS archived_ms,
 coalesce(ss.state,'idle') AS state, ss.harness,
 (SELECT m.text FROM message m WHERE m.session_id=d.id ORDER BY m.seq LIMIT 1) AS first_message,
 greatest(d.updated_at,ss.activity_at) AS activity_at, coalesce(ss.executions,0) AS executions, (SELECT count(*) FROM question oq WHERE oq.session_id=d.id AND oq.state='open' AND question_subject_live(oq.id, oq.task_id, oq.data))::int AS open_questions
 FROM session d LEFT JOIN session_summary ss ON ss.session_id=d.id WHERE d.tombstoned_at IS NULL`

const sqlSessionBase = "WITH x AS (" + sqlSessionSelect + ")"

// sqlSessionCountCols: the session fields that sessionWhere can use without a search, apart from state.
const sqlSessionCountCols = `d.id, d.code, d.project_id, d.pipeline_run_id, d.bot_id, d.payload->'agentConfig'->>'id' AS profile_id,` + sessionModelCols + `, d.archived_at, d.actor`

const sqlSessionCountSelect = `SELECT ` + sqlSessionCountCols + `, coalesce(ss.state,'idle') AS state
 FROM session d LEFT JOIN session_summary ss ON ss.session_id=d.id WHERE d.tombstoned_at IS NULL`

const sqlSessionCountBase = "WITH x AS (" + sqlSessionCountSelect + ")"

// sqlSessionNow: the source of a row's now line (sessions.go nowLine): the newest event of the session with an agent
// text block (one probe of the partial index event_agent_text, migration 101, whose predicate this repeats), its last
// such block, and the attached task's title. Only in the list columns: PostgreSQL evaluates them for the page's rows
// after ORDER BY and LIMIT, never for the counts.
const sqlSessionNow = `(SELECT (SELECT t.b->>'markdown' FROM jsonb_array_elements(CASE WHEN jsonb_typeof(v.payload->'data'->'fleetNormalized'->'blocks')='array' THEN v.payload->'data'->'fleetNormalized'->'blocks' ELSE '[]'::jsonb END) WITH ORDINALITY AS t(b,i)
  WHERE t.b->>'kind'='text' AND coalesce(t.b->>'role','agent')='agent' AND coalesce(t.b->>'markdown','')<>'' ORDER BY t.i DESC LIMIT 1)
 FROM event v WHERE v.session_id=x.id AND NOT v.delta AND jsonb_path_exists(v.payload,'` + agentTextPath + `') ORDER BY v.seq DESC LIMIT 1) AS now_text,
 (SELECT k.title FROM task k WHERE k.id=x.task_id) AS task_title`

// agentTextPath: an event that holds an agent text block, the predicate of the index event_agent_text (migration 101).
// Change both together: with a different predicate the list still answers, without the index.
const agentTextPath = `$.data.fleetNormalized.blocks[*] ? (@.kind == "text" && @.markdown != "" && (@.role == "agent" || !exists(@.role)))`

// sqlSessionListCols: the columns of sessionListDBRow (sessions.go) over x.
var sqlSessionListCols = "x.id,x.code,x.title,x.first_message,x.state,x.harness,x.agent_harness,x.profile_id,x.project_id,x.bot_id,x.origin,x.subject,(x.pipeline_run_id IS NULL) AS listed,x.created_ms,x.archived_ms," +
	sqlJSONTime("x.activity_at") + " AS activity_at,x.executions,x.open_questions," + sqlSessionNow + "," + sqlSessionWork

// sqlSessionWork: a row's work facts (controls/work-facts.md), for the page's rows only like sqlSessionNow: since when
// the oldest open question waits (question_session), the start of the current and of the latest run, and the failed
// runs after the latest run that did not fail (execution_session). Tool calls are not runs of the conversation.
var sqlSessionWork = sqlJSONTime("(SELECT min(q.asked_at) FROM question q WHERE q.session_id=x.id AND q.state='open' AND question_subject_live(q.id, q.task_id, q.data))") + ` AS waiting_since,` +
	sqlJSONTime("(SELECT e.started_at FROM execution e WHERE e.session_id=x.id AND e.kind<>'tool_run' AND e.state IN ('preparing','running') ORDER BY e.seq DESC LIMIT 1)") + ` AS run_started_at,` +
	sqlJSONTime("(SELECT e.started_at FROM execution e WHERE e.session_id=x.id AND e.kind<>'tool_run' ORDER BY e.seq DESC LIMIT 1)") + ` AS last_started_at,
 (SELECT count(*) FROM execution e WHERE e.session_id=x.id AND e.kind<>'tool_run' AND e.state='failed'
  AND e.seq>coalesce((SELECT max(o.seq) FROM execution o WHERE o.session_id=x.id AND o.kind<>'tool_run' AND o.state<>'failed'),-1)) AS failed_starts`

// sessionModelCols: a session's conversation model fields over d (fleet-conversations.md#entities), for sessionWhere
// in every session base: its subject, its origin and its project set. Only the subject is stored. The origin follows
// from the columns a start writes (sessionOrigin); the project set is the focus (focus_set, session_update), else the
// checkout project (sessionProjects in sessions.go reads the same). listed is pipeline_run_id IS NULL.
const sessionModelCols = ` d.subject, ` + sessionOrigin + ` AS origin,
 ` + sessionProjectIDs + ` AS project_ids`

const sessionProjectIDs = `(CASE WHEN jsonb_typeof(d.payload->'focus'->'projectIds')='array' THEN ARRAY(SELECT jsonb_array_elements_text(d.payload->'focus'->'projectIds'))
  WHEN d.project_id IS NOT NULL THEN ARRAY[d.project_id] ELSE '{}'::text[] END)`

// sessionOrigin: how a conversation began (contract SessionOrigin), first match: an agent step of a Lab trial (its
// pipeline run has an experiment) or of a pipeline run; a fork (forkOf, session_fork); a bot's conversation, trigger
// when it has a subject (a firing opens those, bots_runtime.go botConversation), direct for session_start, else bot; a start from a
// Telegram message (its start request is the update tg:<id>, telegram.go telegramDeliver); a start for a task by task
// autostart, by an agent (created_by_session_id) or a delegation child; else a person's start.
const sessionOrigin = `(CASE WHEN d.pipeline_run_id IS NOT NULL THEN CASE WHEN EXISTS (SELECT 1 FROM execution r WHERE r.id=d.pipeline_run_id AND r.experiment_id IS NOT NULL) THEN 'lab' ELSE 'pipeline' END
 WHEN jsonb_typeof(d.payload->'forkOf')='object' THEN 'fork'
 WHEN d.bot_id IS NOT NULL THEN CASE
   WHEN d.subject IS NOT NULL THEN 'trigger'
   WHEN nullif(d.start_request,'') IS NOT NULL THEN 'direct'
   ELSE 'bot' END
 WHEN d.payload->>'startRequest' LIKE '%:tg:%' THEN 'telegram'
 WHEN d.task_id IS NOT NULL AND (d.payload->>'startRequest' LIKE '%:autostart:%' OR d.created_by_session_id IS NOT NULL OR d.parent_execution_id IS NOT NULL) THEN 'task'
 ELSE 'person' END)`

// sessionOrigins: the values of sessionOrigin (contract SessionOrigin), the origin filter's allowlist.
var sessionOrigins = []string{"person", "trigger", "task", "telegram", "fork", "pipeline", "lab", "bot", "direct"}

// sessionAgent: the harness of the last execution, else the configured one (the row's harness mark and the agent group).
const sessionAgent = "coalesce(x.harness,x.agent_harness)"

// sessionGroups: the first sort key (sessions_list group). Byte order (COLLATE "C") so the client's key comparison
// (app/src/lists.ts compareKeys) places a live row where the server would. State groups follow attention order. The
// project grouping puts the sessions waiting for an answer first, as one group with the empty key and the label
// "waiting" (pages/conversations.md, owner 2026-11-25: Waiting for you first, then by project).
const sessionAttentionGroup = `(CASE WHEN x.open_questions>0 THEN '1' WHEN x.state='failed' THEN '2' WHEN x.state IN ('preparing','running','waiting') THEN '3' ELSE '4' END)`

var sessionGroups = map[string]string{
	"attention": sessionAttentionGroup,
	"none":      `left(x.id,0)`,
	"project":   `(CASE WHEN x.state='waiting' THEN '' ELSE coalesce(x.project_id,'~') END COLLATE "C")`,
	"agent":     `(` + sessionLine + ` COLLATE "C")`,
	"room":      `(coalesce('r:' || (` + sessionRoom + `),'~') COLLATE "C")`,
	"state":     `(CASE x.state WHEN 'waiting' THEN '1' WHEN 'failed' THEN '2' WHEN 'running' THEN '3' WHEN 'preparing' THEN '4' WHEN 'idle' THEN '5' WHEN 'succeeded' THEN '6' ELSE '7' END)`,
}
var sessionGroupLabels = map[string]string{"project": "CASE WHEN x.state='waiting' THEN 'waiting' ELSE x.project_id END", "agent": sessionLineLabel, "room": sessionRoomLabel, "state": "x.state"}

// sessionRoom: the Telegram room a conversation is bound to: its open work item, else its newest closed one. A private
// chat is a room too, and its current conversation one of its work items (conversation model step 5).
const sessionRoom = `(SELECT w.room_id FROM telegram_work w WHERE w.session_id=x.id ORDER BY w.closed_at DESC NULLS FIRST LIMIT 1)`

// sessionLine: the agent grouping of the conversation model (fleet-conversations.md#entities; board D1): the bot, else
// the Telegram room, else the PM of the project, else none. Keys sort bots, PMs, rooms, none (b:, p:, r:, ~).
const sessionLine = `(CASE WHEN x.bot_id IS NOT NULL THEN 'b:' || x.bot_id WHEN (` + sessionRoom + `) IS NOT NULL THEN 'r:' || (` + sessionRoom + `)
 WHEN x.profile_id='pm' THEN 'p:' || coalesce(x.project_id,'') ELSE '~' END)`

// sessionRoomLabel: one label per room (chat and topic): a group's general chat "Telegram · <group>", a forum topic
// "Telegram · <group> › <topic>" (the topic alone while the group's title is unknown), a private chat "Telegram · private
// chat"; null without a room ("No room"). The group's title is the room's chat_title, else its general room's title.
const sessionRoomLabel = `(SELECT 'Telegram · ' || CASE WHEN r.kind='private' THEN 'private chat'
   WHEN r.thread_id=0 THEN coalesce(nullif(r.title,''),nullif(r.chat_title,''),'group')
   ELSE coalesce(coalesce(nullif(r.chat_title,''),(SELECT nullif(g.title,'') FROM telegram_room g WHERE g.chat_id=r.chat_id AND g.thread_id=0)) || ' › ','')
     || coalesce(nullif(r.title,''),'topic ' || r.thread_id) END
 FROM telegram_room r WHERE r.id=(` + sessionRoom + `))`

const sessionLineLabel = `(CASE WHEN x.bot_id IS NOT NULL THEN (SELECT r.name FROM bot_revision r WHERE r.bot_id=x.bot_id ORDER BY r.revision DESC LIMIT 1)
 WHEN (` + sessionRoom + `) IS NOT NULL THEN ` + sessionRoomLabel + `
 WHEN x.profile_id='pm' THEN 'PM · ' || coalesce(x.project_id,'outside projects') END)`

// sessionSorts: the second sort key inside a group, ascending numbers; "-" before a name is descending.
var sessionSorts = map[string]string{"activity": "(extract(epoch FROM x.activity_at)*1000)::float8", "created": "(x.seq::float8)"}

const defaultSessionGroup, defaultSessionSort = "project", "-activity"

// sessionOrder: a sessions list's group and sort (name and expressions); an unknown one is a 400, never a silent default.
type sessionOrder struct{ name, g, s string }

func sessionOrderOf(group, sort *string) (sessionOrder, error) {
	g := defaultSessionGroup
	if group != nil {
		g = *group
	}
	G, found := sessionGroups[g]
	if !found {
		return sessionOrder{}, fail(400, "group must be project, state, agent, room, attention or none")
	}
	s := defaultSessionSort
	if sort != nil {
		s = *sort
	}
	S, found := sessionSorts[strings.TrimPrefix(s, "-")]
	if !found {
		return sessionOrder{}, fail(400, "sort must be activity, created, -activity or -created")
	}
	if strings.HasPrefix(s, "-") {
		S = "(-" + S + ")"
	}
	return sessionOrder{g, G, S}, nil
}

// cols: the group and sort keys of each row; by: the row order (ids in byte order too, like the client).
func (o sessionOrder) cols() string { return o.g + " AS g," + o.s + " AS sk" }
func (o sessionOrder) by() string   { return o.g + "," + o.s + `,x.id COLLATE "C"` }

func sessionScopeWhere(f rowFilter, p *[]any) []string {
	// Host command sessions (program-worker: pipeline script steps, readiness checks, host tools) hold one host job and
	// no conversation; Runners and executions list them, the Conversations list does not. Pipeline and Lab agent steps
	// are hidden conversations (fleet-conversations.md#entities, listed false): their run and trial pages open them.
	c := []string{"x.archived_at IS NULL", "coalesce(x.actor,'')<>'program-worker'", "x.pipeline_run_id IS NULL"}
	if f.Archived {
		c[0] = "x.archived_at IS NOT NULL"
	}
	if f.Listed != nil && !*f.Listed {
		c[2] = "x.pipeline_run_id IS NOT NULL"
	}
	return f.projectConds(p, "x.project_id", "x.project_ids", c)
}

func sessionWhere(f rowFilter, p *[]any, withState bool) ([]string, error) {
	c := sessionScopeWhere(f, p)
	if f.FoldQuiet {
		// Use the same stored verdict as bot_runs. Keep active, failed and questioning conversations visible.
		c = append(c, `(`+sessionAttentionGroup+` <> '4' OR x.origin NOT IN ('bot','trigger') OR NOT coalesce((
		 SELECT coalesce((e.data->>'automationQuiet')::boolean, (e.data->'botContext'->>'quiet')::boolean)
		 FROM execution e WHERE e.session_id=x.id AND e.bot_id=x.bot_id AND e.kind='agent_run' AND e.tombstoned_at IS NULL
		 ORDER BY e.seq DESC LIMIT 1), false))`)
	}
	if f.PMProject != "" {
		*p = append(*p, f.PMProject)
		c = append(c, fmt.Sprintf("x.project_id=$%d AND x.profile_id='pm' AND x.bot_id IS NULL", len(*p)))
	}
	for _, m := range []struct {
		expr string
		vals []string
	}{{"x.bot_id", f.BotIDs}, {"x.subject", f.Subjects}, {sessionRoom, f.Rooms}, {"x.origin", f.Origins}} {
		if len(m.vals) > 0 {
			*p = append(*p, m.vals)
			c = append(c, fmt.Sprintf("%s=ANY($%d)", m.expr, len(*p)))
		}
	}
	if withState {
		var err error
		if c, err = f.stateConds(p, "x.state", sessionStates, c); err != nil {
			return nil, err
		}
	}
	if f.Search != nil { // the list search syntax (searchWhere)
		c = append(c, searchWhere(*f.Search, p, []string{"x.title", "x.first_message", "x.id", "x.code"}, map[string]string{"agent": sessionAgent, "host": "coalesce((SELECT e.host_id FROM execution e WHERE e.session_id=x.id ORDER BY e.seq DESC LIMIT 1),x.host_id)", "project": "x.project_id", "state": "x.state"}, withState)...)
	}
	return c, nil
}

// sqlSessionPage: one sessions_list page of at most limit rows after the sort key after (nil: the first page).
func sqlSessionPage(f rowFilter, o sessionOrder, after []any, limit int) (string, []any, error) {
	p := []any{}
	c, err := sessionWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	if after != nil {
		p = append(p, fmt.Sprint(after[0]), num(after[1]), fmt.Sprint(after[2]))
		c = append(c, fmt.Sprintf(`(%s,%s,x.id COLLATE "C") > ($%d,$%d::float8,$%d)`, o.g, o.s, len(p)-2, len(p)-1, len(p)))
	}
	// A derived table lets PostgreSQL push down page filters and defer the first-message
	// and origin subqueries until after sorting and limiting, unless the filter needs them.
	return fmt.Sprintf("-- name: SessionPage :many\nSELECT %s,%s FROM (%s) x WHERE %s ORDER BY %s LIMIT %d", sqlSessionListCols, o.cols(), sqlSessionSelect, strings.Join(c, " AND "), o.by(), limit), p, nil
}

// sqlProjectConversationCandidates counts the visible project conversations and finds the recent IDs in list order.
func sqlProjectConversationCandidates(f rowFilter, o sessionOrder, limit int) (string, []any) {
	var p []any
	c := sessionScopeWhere(f, &p)
	return fmt.Sprintf("SELECT x.id,x.profile_id,count(*) OVER () AS total FROM (%s) x WHERE %s ORDER BY %s LIMIT %d",
		sqlSessionSelect, strings.Join(c, " AND "), o.by(), limit), p
}

// sqlSessionRows: the rows of ids that the filtered list holds (list_membership), in list order.
func sqlSessionRows(f rowFilter, o sessionOrder, ids []string) (string, []any, error) {
	p := []any{}
	c, err := sessionWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	p = append(p, ids)
	c = append(c, fmt.Sprintf("x.id=ANY($%d)", len(p)))
	return sqlSessionBase + " SELECT " + sqlSessionListCols + "," + o.cols() + " FROM x WHERE " + strings.Join(c, " AND ") + " ORDER BY " + o.by(), p, nil
}

// sqlSessionSummary: per state and group key the rows matching the filter without states (n) and those that also match
// the states (ng), in group key order, with the group's label.
func sqlSessionSummary(f rowFilter, o sessionOrder) (string, []any, error) {
	p := []any{}
	cc, err := sessionWhere(f, &p, false)
	if err != nil {
		return "", nil, err
	}
	gc, err := sessionWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	label := "NULL::text"
	if l, ok := sessionGroupLabels[o.name]; ok {
		label = l
	}
	return sqlSessionBase + " SELECT x.state," + o.g + " AS g,min(" + label + ") AS label,count(*) AS n,count(*) FILTER (WHERE " +
		strings.Join(gc, " AND ") + ") AS ng FROM x WHERE " + strings.Join(cc, " AND ") + " GROUP BY 1,2 ORDER BY 2", p, nil
}

// sqlProjectWorkingCounts: the working conversations per checkout project, with the same visibility and
// focus predicates as the conversations list. Only active summary rows join the sessions.
func sqlProjectWorkingCounts(f rowFilter) (string, []any) {
	var args []any
	conditions, _ := sessionWhere(rowFilter{}, &args, false)
	focus := f.projectConds(&args, "x.project_id", "x.project_ids", []string{"true"})
	return `WITH x AS (SELECT d.project_id, d.archived_at, d.actor, d.pipeline_run_id,` + sessionModelCols + `
 FROM session_summary ss JOIN session d ON d.id=ss.session_id WHERE ss.state IN ('preparing','running'))
 SELECT x.project_id,count(*) AS n,count(*) FILTER (WHERE ` + strings.Join(focus, " AND ") + `) AS focused
 FROM x` + where(conditions) + " GROUP BY x.project_id", args
}

// sqlSessionDone counts the scope's succeeded sessions from each of Home's two cutoffs.
func sqlSessionDone(f rowFilter, today, since time.Time) (string, []any) {
	p := []any{today, since}
	c := sessionScopeWhere(f, &p)
	c = append(c, "x.activity_at >= least($1::timestamptz,$2::timestamptz)")
	// A missing summary means idle, so it cannot contribute to either count.
	return `-- name: SessionDone :one
 SELECT count(*) FILTER (WHERE x.activity_at >= $1::timestamptz) AS today,
 count(*) FILTER (WHERE x.activity_at >= $2::timestamptz) AS since
 FROM (SELECT d.project_id, d.archived_at, d.actor, d.pipeline_run_id, ` + sessionProjectIDs + ` AS project_ids,
 greatest(d.updated_at,ss.activity_at) AS activity_at
 FROM session_summary ss JOIN session d ON d.id=ss.session_id WHERE ss.state='succeeded') x` + where(c), p
}

// sqlSessionModel: one conversation's subject and origin (session_view's head), over the same origin rule as the list.
func sqlSessionModel(id string) (string, []any) {
	return "SELECT d.subject, " + sessionOrigin + " AS origin FROM session d WHERE d.id = $1", []any{id}
}

// sqlSessionOrigins: the filtered conversations by origin, the origin filter left out (the Started by chips), and the
// hidden ones of the same filter, the origin and listed filters left out (the Steps toggle): rows (origin, n), the hidden count as
// origin ”. One statement over the count base.
func sqlSessionOrigins(f rowFilter) (string, []any, error) {
	g := f
	g.Origins = nil
	p := []any{}
	c, err := sessionWhere(g, &p, true)
	if err != nil {
		return "", nil, err
	}
	h := g
	h.Listed = new(bool)
	hc, err := sessionWhere(h, &p, true)
	if err != nil {
		return "", nil, err
	}
	base := sqlSessionBase
	if f.Search == nil && !f.FoldQuiet {
		base = sqlSessionCountBase
	}
	// Two reads of the base. PostgreSQL would otherwise work out the origin of every conversation, archived ones too, and
	// open each stored payload for it.
	base = strings.Replace(base, "WITH x AS (", "WITH x AS NOT MATERIALIZED (", 1)
	return base + " SELECT x.origin AS origin, count(*) AS n FROM x" + where(c) + " GROUP BY x.origin" +
		" UNION ALL SELECT '' AS origin, count(*) AS n FROM x" + where(hc), p, nil
}

// sqlSessionCount counts the filtered sessions in focus and in all. A derived table lets PostgreSQL push down
// filters and prune unused columns, even when a list row includes subqueries for its origin and project set.
func sqlSessionCount(f rowFilter, focus func(p *[]any, col string) string) (string, []any, error) {
	p := []any{}
	c, err := sessionWhere(f, &p, true)
	if err != nil {
		return "", nil, err
	}
	base := sqlSessionSelect
	if f.Search == nil {
		base = sqlSessionCountSelect
		if len(f.States) > 0 && !slices.Contains(f.States, "idle") {
			// A missing summary means idle. For views that exclude idle, let the state filter reach session_summary
			// before RLS and the join look up its session.
			base = `SELECT ` + sqlSessionCountCols + `, ss.state
 FROM session_summary ss JOIN session d ON d.id=ss.session_id`
		}
	}
	return "SELECT count(*) FILTER (WHERE " + focus(&p, "x.project_id") + "),count(*) FROM (" + base + ") x" + where(c), p, nil
}

// Delete and purge (cleanup.go): a cascade's statements over the tables and columns of referenceMap, objectTables,
// tombstoned and purgeOrder (and the foreign keys referenceKeys reads from the schema); the ids are bind parameters,
// one text[] per kind (args).

// sql: the reference over the row: its column, or its expression.
func (r objectRef) sql() string {
	if r.expr != "" {
		return r.expr
	}
	return r.column
}

// match: the reference names one of the ids param holds.
func (r objectRef) match(param string) string {
	m := r.sql() + " = ANY(" + param + ")"
	if r.array {
		m = r.sql() + " && " + param
	}
	if r.predicate != "" {
		m = "(" + m + " AND (" + r.predicate + "))"
	}
	return m
}

// args builds one SQL predicate's parameters: one text[] per kind.
type args struct {
	c    *cascade
	vals []any
	at   map[string]int
}

func (a *args) of(kind string) string {
	if a.at == nil {
		a.at = map[string]int{}
	}
	n, ok := a.at[kind]
	if !ok {
		a.vals = append(a.vals, a.c.sets[kind])
		n = len(a.vals)
		a.at[kind] = n
	}
	return fmt.Sprintf("$%d::text[]", n)
}

// goesWith: the predicate of rows of table that belong to the cascade, "false" when none can.
func (c *cascade) goesWith(table string, a *args) string {
	conds := []string{}
	for _, r := range c.refs {
		if r.table == table && (r.mode == refOwn || (r.mode == refWithProject && c.kind == "project")) && len(c.sets[r.kind]) > 0 {
			conds = append(conds, r.match(a.of(r.kind)))
		}
	}
	if len(conds) == 0 {
		return "false"
	}
	return "(" + strings.Join(conds, " OR ") + ")"
}

func andFilter(filter, where string) string {
	if filter == "" {
		return where
	}
	return filter + " AND " + where
}

// sqlCascadeIDs: the ids of table's rows that go with the cascade (where: goesWith).
func sqlCascadeIDs(table, filter, where string) string {
	return "SELECT id FROM " + table + " WHERE " + andFilter(filter, where) + " ORDER BY id"
}

// sqlKeptBy: the first row of table that keeps an object of the cascade (where), with the index of its reference
// (label: CASE WHEN <match> THEN <i> ...) and its id.
func sqlKeptBy(table, label, where, kept string) string {
	return "SELECT (" + label + " END)::int AS ref, coalesce(to_jsonb(x)->>'id', to_jsonb(x)->>'task_id', '') AS rid FROM " + table +
		" x WHERE " + andFilter(kept, where) + " LIMIT 1"
}

// sqlTombstoneObjects: the objects of table whose ids are $1 get their tombstone.
func sqlTombstoneObjects(table, filter string) string {
	return "UPDATE " + table + " SET tombstoned_at=now() WHERE " + andFilter(filter, "id=ANY($1) AND tombstoned_at IS NULL")
}

// sqlTombstoneRows: the rows of table that go with the cascade (where) get their tombstone.
func sqlTombstoneRows(table, where, kept string) string {
	return "UPDATE " + table + " SET tombstoned_at=now() WHERE " + andFilter(kept, where+" AND tombstoned_at IS NULL")
}

// sqlPurgeRows: the rows of table that go with the cascade (where) are deleted.
func sqlPurgeRows(table, where, kept string) string {
	return "DELETE FROM " + table + " WHERE " + andFilter(kept, where)
}

// has: whether the statement sql (built here: a resource item page's next row) returns a row.
func has(q *Request, sql string, args ...any) (bool, error) {
	var ok bool
	err := q.tx.QueryRow(q.ctx(), "SELECT EXISTS("+sql+")", args...).Scan(&ok)
	return ok, err
}

// historyCall: a stored run entry that is an outside agent's call. History answers it as a kind of its own, call, which no
// row stores; the entry's detail decides, so entries of any age read the same.
const historyCall = "coalesce(detail ? 'agentConnectionId', false)"

const historyMessage = "FROM message m WHERE m.id = (SELECT substr(activity.subject, length('message:') + 1))"

// sqlHistoryPage: a page of activity (history_view) under the request's scope, newest first, below seq before (0: from
// the newest). Every condition is a plain comparison of a column the indexes of migration 122 lead with, so under RLS a
// scoped page starts from its index.
func sqlHistoryPage(r *contract.HistoryViewRequest, before int64, limit int, owner, roster, releases bool, groups, actors []string) (string, []any) {
	c, p := sqlHistoryFilters(r, owner, roster, releases, groups, actors)
	if before > 0 {
		p = append(p, before)
		c = append(c, "seq < $"+strconv.Itoa(len(p)))
	}
	return sqlHistoryRows(c, p, limit, "seq DESC")
}

func sqlHistorySearchPage(r *contract.HistoryViewRequest, before int64, limit int, access historyAccess, releases bool) (string, []any) {
	c, p := sqlHistoryFilters(r, access.owner, access.roster, releases, access.groups, access.actors)
	if before > 0 {
		p = append(p, before)
		// An arbitrary cursor must not disclose the time of an entry the reader
		// cannot see, including an activity whose underlying message is hidden.
		anchor := "SELECT at, seq FROM activity" + where(c) + " AND seq = $" + strconv.Itoa(len(p))
		c = append(c, "(at, seq) < ("+anchor+")")
	}
	return sqlHistoryRows(c, p, limit, "at DESC, seq DESC")
}

func sqlHistoryRows(c []string, p []any, limit int, order string) (string, []any) {
	p = append(p, limit)
	return `SELECT seq, (extract(epoch FROM at) * 1000)::float8, CASE WHEN kind = 'run' AND ` + historyCall + ` THEN 'call' ELSE kind END, verb, outcome, section, subject, title, actor, project_id, task_id,
	 session_id, host_id, bot_id, experiment_id, group_key, detail,
	 CASE WHEN subject LIKE 'message:%' THEN (SELECT left(m.text, 1000) ` + historyMessage + `) END FROM activity` + where(c) + " ORDER BY " + order + " LIMIT $" + strconv.Itoa(len(p)), p
}

// sqlAtlasHistory selects only the activity fields atlasHistory uses, keeping sqlHistoryFilters's access rules.
func sqlAtlasHistory(r *contract.HistoryViewRequest, limit int, owner, roster, releases bool, groups []string) (string, []any) {
	c, p := sqlHistoryFilters(r, owner, roster, releases, groups, nil)
	sql := `SELECT seq, (extract(epoch FROM at) * 1000)::float8, CASE WHEN kind = 'run' AND ` + historyCall + ` THEN 'call' ELSE kind END,
	 verb, outcome, subject, actor, project_id, task_id, session_id, host_id, bot_id, experiment_id,
	 CASE WHEN jsonb_typeof(detail->'tool') = 'string' THEN detail->>'tool' END,
	 CASE WHEN jsonb_typeof(detail->'startedAt') = 'string' THEN detail->>'startedAt' END,
	 CASE WHEN jsonb_typeof(detail->'reads') = 'boolean' THEN (detail->>'reads')::boolean END,
	 CASE WHEN kind = 'task' AND verb IN ('paused', 'cancelled') AND jsonb_typeof(detail->'reason') = 'string' THEN detail->>'reason' END,
	 CASE WHEN detail ? 'agentConnectionId' AND detail->'agentConnectionId' <> 'null'::jsonb THEN CASE WHEN jsonb_typeof(detail->'agentConnectionId') = 'string' THEN detail->>'agentConnectionId' ELSE '' END END,
	 CASE WHEN jsonb_typeof(detail->'mcpSessionId') = 'string' THEN detail->>'mcpSessionId' END,
	 CASE WHEN jsonb_typeof(detail->'clientClaim') = 'string' THEN detail->>'clientClaim' END,
	 CASE WHEN jsonb_typeof(detail->'executionKind') = 'string' THEN detail->>'executionKind' END,
	 CASE WHEN jsonb_typeof(detail->'harness') = 'string' THEN detail->>'harness' END,
	 CASE WHEN kind IN ('settings', 'access', 'release', 'delivery') AND jsonb_typeof(detail->'field') = 'string' AND detail->>'field' NOT IN ('', 'update') AND subject NOT LIKE 'publishing-merge:%' THEN detail END
	 FROM activity` + where(c) + " ORDER BY at DESC, seq DESC"
	if limit > 0 {
		p = append(p, limit)
		sql += " LIMIT $" + strconv.Itoa(len(p))
	}
	return sql, p
}

// sqlHistoryFilters describes the accessible matching rows before page or aggregate processing.
func sqlHistoryFilters(r *contract.HistoryViewRequest, owner, roster, releases bool, groups, actors []string) ([]string, []any) {
	// A message is an entry only for a reader who can read the message itself now. A subquery and no EXISTS: the planner may
	// answer an EXISTS by reading every message. The id is a finished value (SELECT substr): under row security substr() in
	// the condition itself is not leakproof, and each message entry read every message.
	c := []string{"(subject NOT LIKE 'message:%' OR (SELECT true " + historyMessage + "))"}
	var p []any
	arg := func(v any) string { p = append(p, v); return "$" + strconv.Itoa(len(p)) }
	if !roster { // the people list's changes hold roles and grants: whoever may read the roster (people_list) reads them
		c = append(c, "subject <> 'people'")
	}
	if !owner { // a person group has no row security: only the groups that person_groups gives, as in setting_changes
		c = append(c, "(subject NOT LIKE 'person-group:%' OR subject = ANY("+arg(groups)+"::text[]))")
	}
	kind := func(k contract.HistoryKind) string {
		switch k {
		case contract.HistoryKindCall:
			return "kind = 'run' AND " + historyCall
		case contract.HistoryKindRun:
			return "kind = 'run' AND NOT " + historyCall
		}
		return "kind = " + arg(string(k))
	}
	eq := map[string]*string{"task_id": r.TaskId, "session_id": r.SessionId, "host_id": r.HostId, "bot_id": r.BotId, "experiment_id": r.ExperimentId}
	for _, col := range []string{"task_id", "session_id", "host_id", "bot_id", "experiment_id"} {
		if v := eq[col]; v != nil {
			c = append(c, col+" = "+arg(*v))
		}
	}
	if len(actors) > 0 {
		by := make([]string, len(actors))
		for i, actor := range actors { // equalities, as for the kinds below
			by[i] = "actor = " + arg(actor)
		}
		c = append(c, "("+strings.Join(by, " OR ")+")")
	}
	if r.Section != nil {
		c = append(c, "section = "+arg(string(*r.Section)))
	}
	if r.Outcome != nil {
		c = append(c, "outcome = "+arg(string(*r.Outcome)))
	}
	if len(r.Kinds) > 0 {
		ks := make([]string, len(r.Kinds))
		for i, k := range r.Kinds { // an equality reads its newest rows from the end of (kind, seq); an array reads them all and sorts
			ks[i] = kind(k)
		}
		c = append(c, "("+strings.Join(ks, " OR ")+")")
	}
	for _, k := range r.ExcludeKinds {
		c = append(c, "NOT ("+kind(k)+")")
	}
	// Typed chips intersect with the legacy filters. A field's positive chips
	// are alternatives. Exclusions still allow entries without a project.
	var includeKinds, includeProjects []string
	for _, condition := range r.Conditions {
		var predicate string
		switch condition.Field {
		case contract.HistoryFieldKind:
			predicate = kind(contract.HistoryKind(condition.Value))
			if !valueOr(condition.Exclude) {
				includeKinds = append(includeKinds, "("+predicate+")")
				continue
			}
		case contract.HistoryFieldProject:
			switch {
			case condition.Value == "-":
				predicate = "project_id IS NULL"
			case valueOr(condition.Exclude):
				predicate = "project_id IS NOT NULL AND project_id = " + arg(condition.Value)
			default:
				predicate = "project_id = " + arg(condition.Value)
			}
			if !valueOr(condition.Exclude) {
				includeProjects = append(includeProjects, predicate)
				continue
			}
		default:
			continue
		}
		c = append(c, "NOT ("+predicate+")")
	}
	for _, includes := range [][]string{includeKinds, includeProjects} {
		if len(includes) > 0 {
			c = append(c, "("+strings.Join(includes, " OR ")+")")
		}
	}
	if len(r.Verbs) > 0 {
		c = append(c, "verb = ANY("+arg(r.Verbs)+"::text[])")
	}
	for _, v := range r.ExcludeVerbs {
		c = append(c, "verb <> "+arg(v))
	}
	if len(r.ProjectIds) > 0 {
		ids, none := projectSplit(r.ProjectIds)
		var or []string
		if len(ids) > 0 {
			or = append(or, "project_id = ANY("+arg(ids)+"::text[])")
		}
		if none {
			or = append(or, "project_id IS NULL")
		}
		if releases { // a host belongs to no project; the hub reads its releases under project fleet
			or = append(or, "project_id IS NULL AND kind = 'release'")
		}
		c = append(c, "("+strings.Join(or, " OR ")+")")
	}
	if len(r.ExcludeProjectIds) > 0 {
		ids, none := projectSplit(r.ExcludeProjectIds)
		if len(ids) > 0 {
			c = append(c, "(project_id IS NULL OR NOT (project_id = ANY("+arg(ids)+"::text[])))")
		}
		if none {
			c = append(c, "project_id IS NOT NULL")
		}
	}
	if r.Since != nil {
		c = append(c, "at >= "+arg(time.UnixMilli(*r.Since)))
	}
	if r.Until != nil {
		c = append(c, "at < "+arg(time.UnixMilli(*r.Until)))
	}
	return c, p
}

func sqlHistorySummary(r *contract.HistoryViewRequest, owner, roster, releases bool, groups, actors []string, matched []int64) (string, []any) {
	c, p := sqlHistoryFilters(r, owner, roster, releases, groups, actors)
	if matched != nil {
		p = append(p, matched)
		c = append(c, "seq = ANY($"+strconv.Itoa(len(p))+"::bigint[])")
	}
	bucket := "-1::integer"
	group := ""
	if r.Since != nil && r.Until != nil {
		bucket = fmt.Sprintf("width_bucket(floor(extract(epoch FROM at) * 1000), $%d::numeric, $%d::numeric, %d) - 1",
			len(p)+1, len(p)+2, historyIntervals)
		p = append(p, *r.Since, *r.Until)
		group = " GROUP BY 1"
	}
	return "SELECT " + bucket + ", count(*), count(*) FILTER (WHERE outcome = 'failed') FROM activity" + where(c) + group, p
}

type purgedEventArchive struct {
	Store  string `db:"store"`
	Digest string `db:"digest"`
}

func purgeEventArchives(q *Request, c *cascade) ([]purgedEventArchive, error) {
	a := &args{c: c}
	where := c.goesWith("event", a)
	if where == "false" {
		return nil, nil
	}
	return typedRows[purgedEventArchive](q, `SELECT DISTINCT archive_store AS store, archive_sha256 AS digest FROM event WHERE archive_store IS NOT NULL AND archive_sha256 IS NOT NULL AND (`+where+`)`, a.vals)
}
