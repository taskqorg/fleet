-- name: ProviderPollBackoffGet :one
SELECT status, streak, skip_reason, retry_at FROM provider_poll_backoff WHERE id = $1;

-- name: ProviderPollBackoffPut :exec
INSERT INTO provider_poll_backoff (id, status, streak, skip_reason, retry_at)
VALUES (@id, @status, @streak, @skip_reason, @retry_at)
ON CONFLICT (id) DO UPDATE SET status = EXCLUDED.status, streak = EXCLUDED.streak,
  skip_reason = EXCLUDED.skip_reason, retry_at = EXCLUDED.retry_at;

-- name: ProviderPollBackoffDelete :exec
DELETE FROM provider_poll_backoff WHERE id = $1;
