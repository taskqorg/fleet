-- PaidGaps runs under GLOBAL and keeps few rows of execution_spend; ClosedPublishingPacks runs on every placement
-- pass and reads the packs among all artifacts. Each predicate is the query's own.
CREATE INDEX execution_spend_gaps ON execution_spend (started_at)
 WHERE NOT has_direct_cost AND (stale OR cost_unpriced > 0);
CREATE INDEX artifact_publishing_pack ON artifact (seq) WHERE name ~ '^publishing-[0-9a-f]{40}\.pack$';
