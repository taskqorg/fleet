-- The board's session roster includes child agents as well as session turns.
CREATE INDEX execution_board_roster_session ON execution (session_id, seq DESC)
 WHERE session_id IS NOT NULL AND kind IN ('agent_run', 'host_job', 'child_agent');
