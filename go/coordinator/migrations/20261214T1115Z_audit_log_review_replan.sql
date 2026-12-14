-- Speed up TaskReviewReplanChanges (daily_summary_view) without scanning all of audit_log.
CREATE INDEX IF NOT EXISTS audit_log_review_replan_at
  ON audit_log (at DESC)
  WHERE field IN ('review-replan', 'review-replan-owner-amendment');
