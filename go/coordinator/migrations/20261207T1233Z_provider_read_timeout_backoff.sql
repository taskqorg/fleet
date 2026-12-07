ALTER TABLE provider_poll_backoff
  DROP CONSTRAINT provider_poll_backoff_status_check,
  ADD CONSTRAINT provider_poll_backoff_status_check CHECK (status IN (0, 400, 403, 404, 504));
