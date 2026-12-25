-- connections_list reads each connection's spend of the last days on every call (ConnectionsSpend, P-4887): a few
-- percent of execution_spend. The predicate is the query's own.
CREATE INDEX execution_spend_connection_spend ON execution_spend (started_at)
 WHERE kind = 'tool_run' AND connection IS NOT NULL AND (has_conn_cost OR cost_unpriced > 0);
