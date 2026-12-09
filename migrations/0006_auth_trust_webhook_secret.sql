-- 0006_auth_trust_webhook_secret.sql: Секрет верификации обратных вебхуков в Core
ALTER TABLE auth_trust ADD COLUMN IF NOT EXISTS webhook_secret TEXT NOT NULL DEFAULT '';
