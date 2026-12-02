CREATE TABLE telegram_menu_missing (
  bot_id bigint NOT NULL,
  chat_id bigint NOT NULL,
  linked_at timestamptz,
  rejected_at timestamptz NOT NULL,
  confirmed boolean NOT NULL DEFAULT false,
  PRIMARY KEY (bot_id, chat_id)
);
