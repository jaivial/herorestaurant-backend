-- Coordination id: webmail_provider_v1. Keep SMTP-only rows intact; the
-- application supplies IMAP defaults only for known Titan / Google endpoints.
-- Ciphertexts need room for the vault envelope and base64 expansion.
SET @has_imap := (SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'email_provider_config' AND COLUMN_NAME = 'imap_host');
SET @sql := IF(@has_imap = 0, 'ALTER TABLE email_provider_config
  MODIFY COLUMN smtp_password TEXT NULL,
  MODIFY COLUMN gmail_app_password TEXT NULL,
  ADD COLUMN imap_host VARCHAR(255) NOT NULL DEFAULT '''',
  ADD COLUMN imap_port INT NOT NULL DEFAULT 993,
  ADD COLUMN imap_use_smtp TINYINT NOT NULL DEFAULT 1,
  ADD COLUMN imap_username VARCHAR(255) NOT NULL DEFAULT '''',
  ADD COLUMN imap_password TEXT NULL', 'DO 0');
PREPARE stmt FROM @sql; EXECUTE stmt; DEALLOCATE PREPARE stmt;
