-- PostgreSQL counterpart of 217_email_provider_imap.sql (webmail_provider_v1).
ALTER TABLE email_provider_config
  ALTER COLUMN smtp_password TYPE text,
  ALTER COLUMN gmail_app_password TYPE text,
  ADD COLUMN IF NOT EXISTS imap_host varchar(255) NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS imap_port integer NOT NULL DEFAULT 993,
  ADD COLUMN IF NOT EXISTS imap_use_smtp smallint NOT NULL DEFAULT 1,
  ADD COLUMN IF NOT EXISTS imap_username varchar(255) NOT NULL DEFAULT '',
  ADD COLUMN IF NOT EXISTS imap_password text;
