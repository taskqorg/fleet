-- walkingIndex (planner.go): one statement planned with sorting off, the setting restored after it.

-- name: PlannerSort :one
SELECT current_setting('enable_sort')::text AS enable_sort;

-- name: PlannerSetSort :exec
SELECT set_config('enable_sort', sqlc.arg(enable_sort)::text, true);
