-- Give publishing receipt joins a fixed-width, leakproof index key under RLS.
ALTER TABLE audit_log ADD COLUMN publishing_receipt_source_key text GENERATED ALWAYS AS (
    CASE WHEN target LIKE 'publishing:%'
        AND field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review')
        THEN md5(value->>'sourceExecutionId')
    END
) STORED;

CREATE INDEX audit_log_publishing_receipt_source
    ON audit_log (publishing_receipt_source_key, project_id)
    WHERE target LIKE 'publishing:%'
        AND field IN ('publish_draft', 'republish_draft', 'status', 'mark_ready', 'request_merge', 'record_code_review');
