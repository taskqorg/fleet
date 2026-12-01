ALTER TABLE telegram_outbox DROP CONSTRAINT telegram_outbox_kind_check;
ALTER TABLE telegram_outbox ADD CONSTRAINT telegram_outbox_kind_check CHECK (kind IN ('text', 'edit', 'reaction', 'callback', 'photo'));
