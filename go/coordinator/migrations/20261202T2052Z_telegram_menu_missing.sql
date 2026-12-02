CREATE TABLE telegram_menu_missing (
  bot_id bigint NOT NULL,
  chat_id bigint NOT NULL,
  linked_at timestamptz,
  rejected_at timestamptz NOT NULL,
  confirmed boolean NOT NULL DEFAULT false,
  PRIMARY KEY (bot_id, chat_id)
);

ALTER TABLE telegram_update ADD COLUMN menu_bot_id bigint, ADD COLUMN menu_evidence_before timestamptz;
CREATE INDEX telegram_update_menu_evidence ON telegram_update (menu_bot_id, chat_id, menu_evidence_before)
  WHERE menu_bot_id IS NOT NULL;
