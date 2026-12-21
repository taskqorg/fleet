-- ThreadPublishingResults (acceptance contexts of questions_list) read every publishing audit row once per linked
-- execution: 14.6 s on 17k rows in production (P-4078). An index on value expressions cannot serve it under RLS (jsonb
-- operators are not leakproof), so, as for publishing_receipt_source_key, plain generated keys give leakproof index keys.
-- publishing_request_key is a coarse bucket (null and empty fields, 7 and 7.0 share one); the query rechecks the exact
-- request identity. Both are NULL unless the row is an observation of a request: a publishing target, no error, a positive number.
ALTER TABLE audit_log
    ADD COLUMN publishing_observed_source_key text GENERATED ALWAYS AS (
        CASE WHEN target LIKE 'publishing:%' AND coalesce(value->>'error','')=''
            AND jsonb_typeof(value->'number')='number' AND value->'number' > '0'::jsonb
        THEN md5(coalesce(value->>'sourceExecutionId','')) END
    ) STORED,
    ADD COLUMN publishing_request_key text GENERATED ALWAYS AS (
        CASE WHEN target LIKE 'publishing:%' AND coalesce(value->>'error','')=''
            AND jsonb_typeof(value->'number')='number' AND value->'number' > '0'::jsonb
        THEN md5(coalesce(value->>'provider','') || E'\x1f' || lower(coalesce(value->>'host','')) || E'\x1f' ||
            lower(coalesce(value->>'repo','')) || E'\x1f' || trim_scale((value->>'number')::numeric)::text)
        END
    ) STORED;

CREATE INDEX audit_log_publishing_observed_source ON audit_log (publishing_observed_source_key, project_id, seq DESC)
    WHERE publishing_observed_source_key IS NOT NULL;
CREATE INDEX audit_log_publishing_request ON audit_log (project_id, publishing_request_key, seq DESC)
    WHERE publishing_request_key IS NOT NULL;
