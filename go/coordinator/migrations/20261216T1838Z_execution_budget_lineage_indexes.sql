-- The budget reconciler follows only these two lineage keys. Partial expression indexes
-- avoid scanning all executions for every released or rejected run.
CREATE INDEX IF NOT EXISTS execution_host_fault_ref ON execution ((data->>'hostFaultOf')) WHERE data ? 'hostFaultOf';
CREATE INDEX IF NOT EXISTS execution_native_resume_ref ON execution ((data->>'nativeResumeOf')) WHERE data ? 'nativeResumeOf';
