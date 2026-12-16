-- Coordination id: verifactu_multitenant_v1
-- VERI*FACTU per tenant (restaurant). Two ways to reach the AEAT:
--   client_certificate: the tenant's own .p12, sealed with VERIFACTU_VAULT_KEY
--     (AES-256-GCM bound to the restaurant id); only non-secret metadata is
--     kept in clear (holder, NIFs, validity, fingerprint).
--   social_collaborator: the software company's certificate (from env), only
--     with a signed Anexo I authorisation on file (verifactu_collaborator_authorizations).
-- installation_number is the tenant's NumeroInstalacion: a UUID generated
-- once, unique and never edited or reused.
-- The hash chain lives in verifactu_chain_state, one row per environment +
-- issuer NIF + installation number, independent from every other tenant.

CREATE TABLE IF NOT EXISTS verifactu_tenant_config (
  restaurant_id INT NOT NULL,
  issuer_nif VARCHAR(9) NOT NULL DEFAULT '',
  issuer_name VARCHAR(120) NOT NULL DEFAULT '',
  submission_mode VARCHAR(24) NOT NULL DEFAULT 'client_certificate',
  installation_number CHAR(36) NOT NULL,
  environment VARCHAR(12) NOT NULL DEFAULT 'test',
  enabled TINYINT(1) NOT NULL DEFAULT 0,
  cert_encrypted MEDIUMTEXT NULL,
  cert_subject VARCHAR(512) NOT NULL DEFAULT '',
  cert_issuer VARCHAR(512) NOT NULL DEFAULT '',
  cert_holder_nif VARCHAR(16) NOT NULL DEFAULT '',
  cert_entity_nif VARCHAR(16) NOT NULL DEFAULT '',
  cert_seal TINYINT(1) NOT NULL DEFAULT 0,
  cert_not_before DATETIME NULL,
  cert_not_after DATETIME NULL,
  cert_sha256 CHAR(64) NOT NULL DEFAULT '',
  cert_uploaded_at DATETIME NULL,
  cert_uploaded_by INT NULL,
  created_at TIMESTAMP NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at TIMESTAMP NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (restaurant_id),
  UNIQUE KEY uq_verifactu_tenant_installation (installation_number),
  KEY idx_verifactu_tenant_nif (issuer_nif)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS verifactu_collaborator_authorizations (
  id BIGINT NOT NULL AUTO_INCREMENT,
  restaurant_id INT NOT NULL,
  issuer_nif VARCHAR(9) NOT NULL,
  collaborator_nif VARCHAR(9) NOT NULL,
  model VARCHAR(64) NOT NULL,
  signer_name VARCHAR(160) NOT NULL,
  signer_nif VARCHAR(16) NOT NULL,
  signer_capacity VARCHAR(16) NOT NULL,
  signature_method VARCHAR(32) NOT NULL,
  evidence TEXT NOT NULL,
  document_sha256 CHAR(64) NOT NULL,
  document_ref VARCHAR(512) NOT NULL DEFAULT '',
  signed_at DATETIME NOT NULL,
  recorded_by INT NULL,
  recorded_at TIMESTAMP NULL DEFAULT CURRENT_TIMESTAMP,
  revoked_at DATETIME NULL,
  revoked_by INT NULL,
  PRIMARY KEY (id),
  KEY idx_verifactu_auth_restaurant (restaurant_id, revoked_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS verifactu_chain_state (
  environment VARCHAR(12) NOT NULL,
  issuer_nif VARCHAR(9) NOT NULL,
  installation_number VARCHAR(100) NOT NULL,
  restaurant_id INT NOT NULL,
  records_count INT NOT NULL DEFAULT 0,
  last_number VARCHAR(60) NOT NULL DEFAULT '',
  last_issue_date DATE NULL,
  last_huella CHAR(64) NOT NULL DEFAULT '',
  last_generated_at DATETIME NULL,
  last_status VARCHAR(32) NOT NULL DEFAULT '',
  last_csv VARCHAR(64) NOT NULL DEFAULT '',
  last_error VARCHAR(512) NOT NULL DEFAULT '',
  next_send_after DATETIME NULL,
  updated_at TIMESTAMP NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
  PRIMARY KEY (environment, issuer_nif, installation_number),
  KEY idx_verifactu_chain_restaurant (restaurant_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
