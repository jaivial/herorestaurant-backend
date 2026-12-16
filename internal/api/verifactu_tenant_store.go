package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/google/uuid"

	"preactvillacarmen/internal/sqldb"
	"preactvillacarmen/internal/vault"
	"preactvillacarmen/internal/verifactu"
)

// =============================================================================
// VERI*FACTU per tenant: storage. One verifactu_tenant_config row per
// restaurant, the signed collaborator authorisations and one hash chain per
// environment + issuer NIF + installation number.
//
// Secrets: the tenant's .p12 and its password are sealed together with
// VERIFACTU_VAULT_KEY, bound to the restaurant id (AAD), and only decrypted
// right before a send. They are never logged nor returned.
// Coordination id: verifactu_multitenant_v1
// =============================================================================

type verifactuTenantRow struct {
	RestaurantID       int
	IssuerNIF          string
	IssuerName         string
	Mode               verifactu.SubmissionMode
	InstallationNumber string
	Environment        string
	Enabled            bool
	CertEncrypted      string
	CertInfo           verifactu.CertificateInfo
	CertSHA256         string
	CertUploadedAt     sql.NullTime
}

func (r *verifactuTenantRow) hasCert() bool { return r != nil && r.CertEncrypted != "" }

func (r *verifactuTenantRow) tenant() verifactu.Tenant {
	return verifactu.Tenant{
		Issuer:             verifactu.Party{NIF: r.IssuerNIF, Name: r.IssuerName},
		Mode:               r.Mode,
		InstallationNumber: r.InstallationNumber,
	}
}

func verifactuCertAAD(restaurantID int) string {
	return fmt.Sprintf("restaurant:%d:verifactu_cert", restaurantID)
}

func (s *Server) loadVerifactuTenant(ctx context.Context, restaurantID int) (*verifactuTenantRow, error) {
	var (
		row                           verifactuTenantRow
		mode                          string
		enabled, seal                 int
		enc                           sql.NullString
		notBefore, notAfter, uploaded sql.NullTime
	)
	err := s.db.QueryRowContext(ctx, portableSQL(`
		SELECT issuer_nif, issuer_name, submission_mode, installation_number, environment, enabled,
			cert_encrypted, cert_subject, cert_issuer, cert_holder_nif, cert_entity_nif, cert_seal,
			cert_not_before, cert_not_after, cert_sha256, cert_uploaded_at
		FROM verifactu_tenant_config WHERE restaurant_id = ?`), restaurantID).
		Scan(&row.IssuerNIF, &row.IssuerName, &mode, &row.InstallationNumber, &row.Environment, &enabled,
			&enc, &row.CertInfo.Subject, &row.CertInfo.Issuer, &row.CertInfo.HolderNIF, &row.CertInfo.EntityNIF, &seal,
			&notBefore, &notAfter, &row.CertSHA256, &uploaded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.RestaurantID, row.Mode, row.Enabled = restaurantID, verifactu.SubmissionMode(mode), enabled != 0
	row.CertEncrypted, row.CertInfo.SealLikely = enc.String, seal != 0
	row.CertInfo.NotBefore, row.CertInfo.NotAfter, row.CertUploadedAt = notBefore.Time, notAfter.Time, uploaded
	return &row, nil
}

// ensureVerifactuTenant creates the row on first use with a fresh UUID as
// NumeroInstalacion. The number is never regenerated afterwards.
func (s *Server) ensureVerifactuTenant(ctx context.Context, restaurantID int) (*verifactuTenantRow, error) {
	if _, err := s.db.ExecContext(ctx, nativeSQL(
		`INSERT IGNORE INTO verifactu_tenant_config (restaurant_id, installation_number) VALUES (?, ?)`,
		`INSERT INTO verifactu_tenant_config (restaurant_id, installation_number) VALUES (?, ?) ON CONFLICT DO NOTHING`),
		restaurantID, uuid.NewString()); err != nil {
		return nil, err
	}
	return s.loadVerifactuTenant(ctx, restaurantID)
}

func (s *Server) saveVerifactuTenantSettings(ctx context.Context, row *verifactuTenantRow) error {
	_, err := s.db.ExecContext(ctx, portableSQL(`
		UPDATE verifactu_tenant_config SET issuer_nif = ?, issuer_name = ?, submission_mode = ?, enabled = ?
		WHERE restaurant_id = ?`),
		row.IssuerNIF, row.IssuerName, string(row.Mode), boolToTinyint(row.Enabled), row.RestaurantID)
	return err
}

// saveVerifactuCertificate seals the uploaded .p12 + password and stores the
// public metadata next to it.
func (s *Server) saveVerifactuCertificate(ctx context.Context, restaurantID, userID int, p12 []byte, password string, info verifactu.CertificateInfo, fingerprint string) error {
	if s.cfg.VerifactuVaultKey == "" {
		return errVerifactuVaultMissing
	}
	payload, _ := json.Marshal(map[string]string{"p12": base64.StdEncoding.EncodeToString(p12), "password": password})
	enc, err := vault.EncryptBound(s.cfg.VerifactuVaultKey, verifactuCertAAD(restaurantID), string(payload))
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, portableSQL(`
		UPDATE verifactu_tenant_config SET cert_encrypted = ?, cert_subject = ?, cert_issuer = ?, cert_holder_nif = ?,
			cert_entity_nif = ?, cert_seal = ?, cert_not_before = ?, cert_not_after = ?, cert_sha256 = ?,
			cert_uploaded_at = ?, cert_uploaded_by = ?
		WHERE restaurant_id = ?`),
		enc, truncateRunes(info.Subject, 512), truncateRunes(info.Issuer, 512), truncateRunes(info.HolderNIF, 16), truncateRunes(info.EntityNIF, 16),
		boolToTinyint(info.SealLikely), info.NotBefore.UTC(), info.NotAfter.UTC(), fingerprint, time.Now().UTC(), userID, restaurantID)
	return err
}

var errVerifactuVaultMissing = errors.New("VERIFACTU_VAULT_KEY no configurado en el servidor")

// decryptVerifactuCertificate opens the tenant's sealed upload.
func (s *Server) decryptVerifactuCertificate(row *verifactuTenantRow) (*verifactu.ClientCertificate, error) {
	if !row.hasCert() {
		return nil, nil
	}
	if s.cfg.VerifactuVaultKey == "" {
		return nil, errVerifactuVaultMissing
	}
	plain, err := vault.DecryptBound(s.cfg.VerifactuVaultKey, verifactuCertAAD(row.RestaurantID), row.CertEncrypted)
	if err != nil {
		log.Printf("[verifactu_multitenant_v1] restaurant=%d certificate decrypt failed", row.RestaurantID)
		return nil, errors.New("no se pudo descifrar el certificado guardado; súbelo de nuevo")
	}
	var payload struct {
		P12      string `json:"p12"`
		Password string `json:"password"`
	}
	if json.Unmarshal([]byte(plain), &payload) != nil {
		return nil, errors.New("certificado guardado corrupto; súbelo de nuevo")
	}
	raw, err := base64.StdEncoding.DecodeString(payload.P12)
	if err != nil {
		return nil, errors.New("certificado guardado corrupto; súbelo de nuevo")
	}
	return &verifactu.ClientCertificate{P12: raw, Password: payload.Password}, nil
}

func certFingerprint(leafRaw []byte) string {
	sum := sha256.Sum256(leafRaw)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// --- collaborator authorisations ---

type verifactuAuthRow struct {
	ID int64
	verifactu.CollaboratorAuthorization
}

func (s *Server) loadActiveVerifactuAuthorization(ctx context.Context, restaurantID int) (*verifactuAuthRow, error) {
	var a verifactuAuthRow
	err := s.db.QueryRowContext(ctx, portableSQL(`
		SELECT id, issuer_nif, collaborator_nif, model, signer_name, signer_nif, signer_capacity, signature_method,
			evidence, document_sha256, document_ref, signed_at
		FROM verifactu_collaborator_authorizations
		WHERE restaurant_id = ? AND revoked_at IS NULL
		ORDER BY id DESC LIMIT 1`), restaurantID).
		Scan(&a.ID, &a.IssuerNIF, &a.CollaboratorNIF, &a.Model, &a.SignerName, &a.SignerNIF, &a.SignerCapacity, &a.SignatureMethod,
			&a.Evidence, &a.DocumentSHA256, &a.DocumentRef, &a.SignedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// replaceVerifactuAuthorization revokes the active authorisation (if any)
// and records the new one, atomically. Old rows are kept as evidence.
func (s *Server) replaceVerifactuAuthorization(ctx context.Context, restaurantID, userID int, a verifactu.CollaboratorAuthorization) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, portableSQL(`
		UPDATE verifactu_collaborator_authorizations SET revoked_at = ?, revoked_by = ?
		WHERE restaurant_id = ? AND revoked_at IS NULL`), now, userID, restaurantID); err != nil {
		return 0, err
	}
	args := []any{restaurantID, a.IssuerNIF, a.CollaboratorNIF, a.Model, a.SignerName, a.SignerNIF, a.SignerCapacity,
		a.SignatureMethod, a.Evidence, strings.ToLower(a.DocumentSHA256), a.DocumentRef, a.SignedAt.UTC(), userID}
	const cols = `(restaurant_id, issuer_nif, collaborator_nif, model, signer_name, signer_nif, signer_capacity,
			signature_method, evidence, document_sha256, document_ref, signed_at, recorded_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	id, err := sqldb.InsertID(ctx, sqlDialect, tx, portableSQL(`INSERT INTO verifactu_collaborator_authorizations `+cols), "id", args...)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (s *Server) revokeVerifactuAuthorization(ctx context.Context, restaurantID, userID int) (int64, error) {
	res, err := s.db.ExecContext(ctx, portableSQL(`
		UPDATE verifactu_collaborator_authorizations SET revoked_at = ?, revoked_by = ?
		WHERE restaurant_id = ? AND revoked_at IS NULL`), time.Now().UTC(), userID, restaurantID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- hash chain ---

type verifactuChainKey struct {
	Env, IssuerNIF, InstallationNumber string
}

type verifactuChain struct {
	RecordsCount  int                      `json:"recordsCount"`
	Previous      verifactu.PreviousRecord `json:"-"`
	LastNumber    string                   `json:"lastNumber"`
	LastIssueDate string                   `json:"lastIssueDate"`
	LastHuella    string                   `json:"lastHuella"`
	LastStatus    string                   `json:"lastStatus"`
	LastCSV       string                   `json:"lastCsv"`
	LastError     string                   `json:"lastError"`
	NextSendAfter *time.Time               `json:"nextSendAfter"`
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadVerifactuChain(ctx context.Context, q rowQueryer, key verifactuChainKey, forUpdate bool) (*verifactuChain, error) {
	query := `SELECT records_count, last_number, last_issue_date, last_huella, last_status, last_csv, last_error, next_send_after
		FROM verifactu_chain_state WHERE environment = ? AND issuer_nif = ? AND installation_number = ?`
	if forUpdate {
		query += ` FOR UPDATE`
	}
	var (
		c          verifactuChain
		issue, nxt sql.NullTime
	)
	err := q.QueryRowContext(ctx, portableSQL(query), key.Env, key.IssuerNIF, key.InstallationNumber).
		Scan(&c.RecordsCount, &c.LastNumber, &issue, &c.LastHuella, &c.LastStatus, &c.LastCSV, &c.LastError, &nxt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if issue.Valid {
		c.LastIssueDate = issue.Time.Format(time.DateOnly)
	}
	if nxt.Valid {
		t := nxt.Time.UTC()
		c.NextSendAfter = &t
	}
	if c.LastHuella != "" {
		c.Previous = verifactu.PreviousRecord{IssuerNIF: key.IssuerNIF, Number: c.LastNumber, IssueDate: issue.Time, Huella: c.LastHuella}
	}
	return &c, nil
}

// verifactuMultipleOT is IndicadorMultiplesOT for a user: "S" when the user
// operates more than one billing (distinct issuer NIFs among the tenants
// they belong to), "N" otherwise.
func (s *Server) verifactuMultipleOT(ctx context.Context, userID int) bool {
	var n int
	if err := s.db.QueryRowContext(ctx, portableSQL(`
		SELECT COUNT(DISTINCT c.issuer_nif)
		FROM verifactu_tenant_config c
		JOIN bo_user_restaurants ur ON ur.restaurant_id = c.restaurant_id
		WHERE ur.user_id = ? AND c.issuer_nif <> ''`), userID).Scan(&n); err != nil {
		log.Printf("[verifactu_multitenant_v1] user=%d IndicadorMultiplesOT lookup failed: %v", userID, err)
	}
	return n > 1
}
