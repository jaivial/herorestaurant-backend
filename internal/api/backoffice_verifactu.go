package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"preactvillacarmen/internal/config"
	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/verifactu"
)

// =============================================================================
// VERI*FACTU per tenant: backoffice API (root only, active restaurant) and
// the public responsible declaration.
//
//	GET    /api/admin/verifactu/config                     settings, certificate metadata, authorisation, chain, readiness
//	PUT    /api/admin/verifactu/config                     issuer NIF/name, submission mode, enabled
//	POST   /api/admin/verifactu/certificate                upload + validate the tenant's .p12/.pfx
//	POST   /api/admin/verifactu/collaborator-authorization record the signed Anexo I authorisation
//	DELETE /api/admin/verifactu/collaborator-authorization revoke it
//	POST   /api/admin/verifactu/test-send                  send (or dryRun) one test record to AEAT pruebas
//	GET    /api/verifactu/declaracion-responsable          producer declaration (public)
//
// Coordination id: verifactu_multitenant_v1
// =============================================================================

const verifactuMaxCertBytes = 256 << 10

type verifactuCertDTO struct {
	Subject    string     `json:"subject"`
	Issuer     string     `json:"issuer"`
	HolderNIF  string     `json:"holderNif"`
	EntityNIF  string     `json:"entityNif"`
	Seal       bool       `json:"seal"`
	NotBefore  time.Time  `json:"notBefore"`
	NotAfter   time.Time  `json:"notAfter"`
	SHA256     string     `json:"sha256"`
	UploadedAt *time.Time `json:"uploadedAt,omitempty"`
	Problem    string     `json:"problem"` // why it cannot submit for the issuer now ("" = usable)
}

func verifactuCertView(info verifactu.CertificateInfo, fingerprint string, uploaded *time.Time, issuerNIF string, now time.Time) *verifactuCertDTO {
	out := &verifactuCertDTO{Subject: info.Subject, Issuer: info.Issuer, HolderNIF: info.HolderNIF, EntityNIF: info.EntityNIF,
		Seal: info.SealLikely, NotBefore: info.NotBefore, NotAfter: info.NotAfter, SHA256: fingerprint, UploadedAt: uploaded}
	if err := info.CheckFor(issuerNIF, now); err != nil {
		out.Problem = err.Error()
	}
	return out
}

type verifactuAuthDTO struct {
	ID int64 `json:"id"`
	verifactu.CollaboratorAuthorization
	Problem string `json:"problem"`
}

// verifactuReadiness lists what stops the tenant from sending in its mode.
func verifactuReadiness(row *verifactuTenantRow, auth *verifactuAuthRow, platform verifactu.Platform, now time.Time) []string {
	problems := []string{}
	if row == nil || row.IssuerNIF == "" || row.IssuerName == "" {
		return append(problems, "faltan el NIF y la razón social del emisor")
	}
	if _, err := platform.TenantConfig(row.tenant(), false, false); err != nil {
		problems = append(problems, err.Error())
	}
	switch row.Mode {
	case verifactu.ModeClientCertificate:
		if !row.hasCert() {
			problems = append(problems, "falta subir el certificado del cliente")
		} else if err := row.CertInfo.CheckFor(row.IssuerNIF, now); err != nil {
			problems = append(problems, err.Error())
		}
	case verifactu.ModeSocialCollaborator:
		var a *verifactu.CollaboratorAuthorization
		if auth != nil {
			a = &auth.CollaboratorAuthorization
		}
		if err := platform.CheckCollaborator(row.tenant(), a, now); err != nil {
			problems = append(problems, err.Error())
		}
		if !platform.CollaboratorReady() {
			problems = append(problems, verifactu.ErrCollaboratorNotConfigured.Error())
		}
	}
	return problems
}

func (s *Server) verifactuPlatform(w http.ResponseWriter) (verifactu.Platform, bool) {
	p, err := verifactu.LoadPlatformFromEnv()
	if err != nil {
		log.Printf("[verifactu_multitenant_v1] platform config: %v", err)
		boJSONError(w, http.StatusServiceUnavailable, "Configuración VERI*FACTU del servidor no válida")
		return p, false
	}
	return p, true
}

func (s *Server) handleBOVerifactuConfigGet(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		boJSONError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	platform, ok := s.verifactuPlatform(w)
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := s.loadVerifactuTenant(ctx, a.ActiveRestaurantID)
	if err != nil {
		boJSONError(w, http.StatusInternalServerError, "Error leyendo la configuración VERI*FACTU")
		return
	}
	auth, err := s.loadActiveVerifactuAuthorization(ctx, a.ActiveRestaurantID)
	if err != nil {
		boJSONError(w, http.StatusInternalServerError, "Error leyendo la autorización de colaborador")
		return
	}
	now := time.Now()
	resp := map[string]any{
		"success":              true,
		"configured":           row != nil,
		"config":               nil,
		"certificate":          nil,
		"collaboratorAuth":     nil,
		"chain":                nil,
		"indicadorMultiplesOT": yesNoSN(s.verifactuMultipleOT(ctx, a.User.ID)),
		"signatureMethods":     verifactu.SignatureMethods,
		"platform": map[string]any{
			"environment":       platform.Env,
			"producerNif":       platform.System.Producer.NIF,
			"producerName":      platform.System.Producer.Name,
			"systemName":        platform.System.SystemName,
			"systemId":          platform.System.SystemID,
			"version":           platform.System.Version,
			"collaboratorNif":   platform.CollaboratorNIF,
			"collaboratorReady": platform.CollaboratorReady(),
			"vaultReady":        s.cfg.VerifactuVaultKey != "",
		},
	}
	if row != nil {
		resp["config"] = map[string]any{
			"issuerNif": row.IssuerNIF, "issuerName": row.IssuerName, "submissionMode": row.Mode,
			"installationNumber": row.InstallationNumber, "environment": row.Environment, "enabled": row.Enabled,
		}
		if row.hasCert() {
			var uploaded *time.Time
			if row.CertUploadedAt.Valid {
				uploaded = &row.CertUploadedAt.Time
			}
			resp["certificate"] = verifactuCertView(row.CertInfo, row.CertSHA256, uploaded, row.IssuerNIF, now)
		}
		if row.IssuerNIF != "" {
			chain, err := loadVerifactuChain(ctx, s.db, verifactuChainKey{string(platform.Env), row.IssuerNIF, row.InstallationNumber}, false)
			if err == nil && chain != nil {
				resp["chain"] = chain
			}
		}
	}
	if auth != nil {
		dto := verifactuAuthDTO{ID: auth.ID, CollaboratorAuthorization: auth.CollaboratorAuthorization}
		issuer := ""
		if row != nil {
			issuer = row.IssuerNIF
		}
		if err := auth.Validate(issuer, platform.CollaboratorNIF, now); err != nil {
			dto.Problem = err.Error()
		}
		resp["collaboratorAuth"] = dto
	}
	problems := verifactuReadiness(row, auth, platform, now)
	resp["readiness"] = map[string]any{"ready": len(problems) == 0, "problems": problems}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func yesNoSN(v bool) string {
	if v {
		return "S"
	}
	return "N"
}

type verifactuConfigRequest struct {
	IssuerNIF      *string `json:"issuerNif"`
	IssuerName     *string `json:"issuerName"`
	SubmissionMode *string `json:"submissionMode"`
	Enabled        *bool   `json:"enabled"`
}

func (s *Server) handleBOVerifactuConfigPut(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		boJSONError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req verifactuConfigRequest
	if err := readJSONBody(r, &req); err != nil {
		boJSONError(w, http.StatusBadRequest, "JSON no válido")
		return
	}
	platform, ok := s.verifactuPlatform(w)
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := s.ensureVerifactuTenant(ctx, a.ActiveRestaurantID)
	if err != nil || row == nil {
		boJSONError(w, http.StatusInternalServerError, "Error guardando la configuración VERI*FACTU")
		return
	}
	if req.IssuerNIF != nil {
		nif := verifactu.NormalizeNIF(*req.IssuerNIF)
		if !verifactuNIFPattern(nif) {
			boJSONError(w, http.StatusBadRequest, "NIF del emisor no válido (9 caracteres)")
			return
		}
		row.IssuerNIF = nif
	}
	if req.IssuerName != nil {
		name := strings.Join(strings.Fields(*req.IssuerName), " ")
		if name == "" || len([]rune(name)) > 120 {
			boJSONError(w, http.StatusBadRequest, "Razón social obligatoria (máximo 120 caracteres)")
			return
		}
		row.IssuerName = name
	}
	if req.SubmissionMode != nil {
		mode, err := verifactu.ParseSubmissionMode(*req.SubmissionMode)
		if err != nil {
			boJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		row.Mode = mode
	}
	if req.Enabled != nil {
		row.Enabled = *req.Enabled
	}
	if row.Enabled {
		auth, err := s.loadActiveVerifactuAuthorization(ctx, a.ActiveRestaurantID)
		if err != nil {
			boJSONError(w, http.StatusInternalServerError, "Error leyendo la autorización de colaborador")
			return
		}
		if problems := verifactuReadiness(row, auth, platform, time.Now()); len(problems) > 0 {
			httpx.WriteJSON(w, http.StatusConflict, map[string]any{"success": false, "message": "No se puede activar VERI*FACTU todavía", "problems": problems})
			return
		}
	}
	if err := s.saveVerifactuTenantSettings(ctx, row); err != nil {
		boJSONError(w, http.StatusInternalServerError, "Error guardando la configuración VERI*FACTU")
		return
	}
	log.Printf("[verifactu_multitenant_v1] restaurant=%d user=%d config saved mode=%s enabled=%t", a.ActiveRestaurantID, a.User.ID, row.Mode, row.Enabled)
	s.handleBOVerifactuConfigGet(w, r)
}

// verifactuNIFPattern: 9 alphanumerics (NIF/NIE/CIF shape; the AEAT checks
// the census itself).
func verifactuNIFPattern(nif string) bool {
	if len(nif) != 9 {
		return false
	}
	for _, c := range nif {
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

// handleBOVerifactuCertificateUpload accepts multipart (file "certificate",
// field "password") or JSON {certificateBase64, password}. The certificate
// must decode with the password, be valid now and belong to the issuer or
// its representative; then it is sealed and stored.
func (s *Server) handleBOVerifactuCertificateUpload(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		boJSONError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if s.cfg.VerifactuVaultKey == "" {
		boJSONError(w, http.StatusServiceUnavailable, errVerifactuVaultMissing.Error())
		return
	}
	ctx := r.Context()
	row, err := s.loadVerifactuTenant(ctx, a.ActiveRestaurantID)
	if err != nil {
		boJSONError(w, http.StatusInternalServerError, "Error leyendo la configuración VERI*FACTU")
		return
	}
	if row == nil || row.IssuerNIF == "" {
		boJSONError(w, http.StatusConflict, "Guarda primero el NIF y la razón social del emisor")
		return
	}
	p12, password, err := readVerifactuCertUpload(w, r)
	if err != nil {
		boJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	cert, info, err := verifactu.ParseClientCertificate(p12, password)
	if err != nil {
		boJSONError(w, http.StatusUnprocessableEntity, "No se pudo abrir el certificado: contraseña incorrecta o fichero sin clave privada (expórtalo como .p12/.pfx con clave privada)")
		return
	}
	now := time.Now()
	if err := info.CheckFor(row.IssuerNIF, now); err != nil {
		boJSONError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	fingerprint := certFingerprint(cert.Leaf.Raw)
	if err := s.saveVerifactuCertificate(ctx, a.ActiveRestaurantID, a.User.ID, p12, password, info, fingerprint); err != nil {
		log.Printf("[verifactu_multitenant_v1] restaurant=%d certificate save failed: %v", a.ActiveRestaurantID, err)
		boJSONError(w, http.StatusInternalServerError, "Error guardando el certificado")
		return
	}
	log.Printf("[verifactu_multitenant_v1] restaurant=%d user=%d certificate stored sha256=%s not_after=%s", a.ActiveRestaurantID, a.User.ID, fingerprint, info.NotAfter.Format(time.DateOnly))
	uploaded := now.UTC()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "certificate": verifactuCertView(info, fingerprint, &uploaded, row.IssuerNIF, now)})
}

func readVerifactuCertUpload(w http.ResponseWriter, r *http.Request) ([]byte, string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, verifactuMaxCertBytes+64<<10)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(verifactuMaxCertBytes); err != nil {
			return nil, "", errors.New("formulario no válido o certificado demasiado grande")
		}
		f, _, err := r.FormFile("certificate")
		if err != nil {
			return nil, "", errors.New("falta el fichero \"certificate\"")
		}
		defer f.Close()
		raw, err := io.ReadAll(io.LimitReader(f, verifactuMaxCertBytes+1))
		if err != nil || len(raw) == 0 || len(raw) > verifactuMaxCertBytes {
			return nil, "", errors.New("certificado vacío o demasiado grande")
		}
		return raw, r.FormValue("password"), nil
	}
	var body struct {
		CertificateBase64 string `json:"certificateBase64"`
		Password          string `json:"password"`
	}
	if err := readJSONBody(r, &body); err != nil {
		return nil, "", errors.New("JSON no válido")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body.CertificateBase64))
	if err != nil || len(raw) == 0 || len(raw) > verifactuMaxCertBytes {
		return nil, "", errors.New("certificateBase64 vacío, mal codificado o demasiado grande")
	}
	return raw, body.Password, nil
}

func (s *Server) handleBOVerifactuAuthorizationCreate(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		boJSONError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req verifactu.CollaboratorAuthorization
	if err := readJSONBody(r, &req); err != nil {
		boJSONError(w, http.StatusBadRequest, "JSON no válido (signedAt en formato RFC 3339)")
		return
	}
	platform, ok := s.verifactuPlatform(w)
	if !ok {
		return
	}
	ctx := r.Context()
	row, err := s.loadVerifactuTenant(ctx, a.ActiveRestaurantID)
	if err != nil {
		boJSONError(w, http.StatusInternalServerError, "Error leyendo la configuración VERI*FACTU")
		return
	}
	if row == nil || row.IssuerNIF == "" {
		boJSONError(w, http.StatusConflict, "Guarda primero el NIF y la razón social del emisor")
		return
	}
	req.RevokedAt = nil
	if req.IssuerNIF == "" {
		req.IssuerNIF = row.IssuerNIF
	}
	if req.CollaboratorNIF == "" {
		req.CollaboratorNIF = platform.CollaboratorNIF
	}
	if req.Model == "" {
		req.Model = verifactu.AuthorizationModelAnexoI
	}
	req.IssuerNIF, req.CollaboratorNIF, req.SignerNIF = verifactu.NormalizeNIF(req.IssuerNIF), verifactu.NormalizeNIF(req.CollaboratorNIF), verifactu.NormalizeNIF(req.SignerNIF)
	req.SignerName, req.Evidence, req.DocumentRef = strings.TrimSpace(req.SignerName), strings.TrimSpace(req.Evidence), strings.TrimSpace(req.DocumentRef)
	if err := req.Validate(row.IssuerNIF, platform.CollaboratorNIF, time.Now()); err != nil {
		boJSONError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	if len([]rune(req.SignerName)) > 160 || len(req.DocumentRef) > 512 || len(req.Evidence) > 8000 || len(req.Model) > 64 {
		boJSONError(w, http.StatusBadRequest, "Algún campo supera la longitud máxima")
		return
	}
	id, err := s.replaceVerifactuAuthorization(ctx, a.ActiveRestaurantID, a.User.ID, req)
	if err != nil {
		log.Printf("[verifactu_multitenant_v1] restaurant=%d authorisation save failed: %v", a.ActiveRestaurantID, err)
		boJSONError(w, http.StatusInternalServerError, "Error guardando la autorización")
		return
	}
	log.Printf("[verifactu_multitenant_v1] restaurant=%d user=%d collaborator authorisation id=%d method=%s", a.ActiveRestaurantID, a.User.ID, id, req.SignatureMethod)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "collaboratorAuth": verifactuAuthDTO{ID: id, CollaboratorAuthorization: req}})
}

func (s *Server) handleBOVerifactuAuthorizationRevoke(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		boJSONError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	n, err := s.revokeVerifactuAuthorization(r.Context(), a.ActiveRestaurantID, a.User.ID)
	if err != nil {
		boJSONError(w, http.StatusInternalServerError, "Error revocando la autorización")
		return
	}
	log.Printf("[verifactu_multitenant_v1] restaurant=%d user=%d collaborator authorisation revoked rows=%d", a.ActiveRestaurantID, a.User.ID, n)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "revoked": n})
}

// handleVerifactuDeclaration serves the producer's responsible declaration
// (public: it must be readable from the system and by anyone).
func (s *Server) handleVerifactuDeclaration(w http.ResponseWriter, r *http.Request) {
	platform, err := verifactu.LoadPlatformFromEnv()
	if err != nil {
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"success": false, "message": "Configuración VERI*FACTU no válida"})
		return
	}
	d := platform.ResponsibleDeclaration()
	if r.URL.Query().Get("format") == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, d.Text)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "declaration": d})
}

// --- test send ---

type verifactuSendPlan struct {
	Source   string // tenant | env
	Mode     verifactu.SubmissionMode
	Config   verifactu.Config
	Sub      *verifactu.Submission // nil when only the config could be built (dry run without certificate)
	Key      verifactuChainKey
	Warnings []string
}

// planVerifactuSend resolves who sends and with which certificate: the
// tenant's config, or, for local development only, the VERIFACTU_* single
// issuer from the environment.
func (s *Server) planVerifactuSend(ctx context.Context, a boAuth, dryRun bool) (*verifactuSendPlan, int, error) {
	platform, err := verifactu.LoadPlatformFromEnv()
	if err != nil {
		return nil, http.StatusServiceUnavailable, err
	}
	row, err := s.loadVerifactuTenant(ctx, a.ActiveRestaurantID)
	if err != nil {
		return nil, http.StatusInternalServerError, errors.New("error leyendo la configuración VERI*FACTU")
	}
	if row == nil || row.IssuerNIF == "" {
		if config.IsProduction() {
			return nil, http.StatusConflict, errors.New("guarda primero la configuración VERI*FACTU del cliente")
		}
		return planVerifactuEnvFallback(dryRun)
	}
	if platform.Env != verifactu.EnvTest || row.Environment != string(verifactu.EnvTest) {
		return nil, http.StatusConflict, errors.New("el envío de prueba solo funciona contra el entorno de pruebas de la AEAT")
	}
	var (
		client *verifactu.ClientCertificate
		auth   *verifactu.CollaboratorAuthorization
	)
	switch row.Mode {
	case verifactu.ModeClientCertificate:
		if client, err = s.decryptVerifactuCertificate(row); err != nil {
			return nil, http.StatusConflict, err
		}
	case verifactu.ModeSocialCollaborator:
		authRow, err := s.loadActiveVerifactuAuthorization(ctx, a.ActiveRestaurantID)
		if err != nil {
			return nil, http.StatusInternalServerError, errors.New("error leyendo la autorización de colaborador")
		}
		if authRow != nil {
			auth = &authRow.CollaboratorAuthorization
		}
	}
	plan := &verifactuSendPlan{Source: "tenant", Mode: row.Mode,
		Key: verifactuChainKey{string(platform.Env), row.IssuerNIF, row.InstallationNumber}}
	multipleOT := s.verifactuMultipleOT(ctx, a.User.ID)
	sub, err := platform.TenantSubmission(row.tenant(), multipleOT, client, auth, time.Now())
	if errors.Is(err, verifactu.ErrCollaboratorNotConfigured) && dryRun {
		// Authorisation and record fields are valid; only the company's
		// certificate is missing. Show the request without sending.
		cfg, cerr := platform.TenantConfig(row.tenant(), multipleOT, platform.CollaboratorSeal)
		if cerr != nil {
			return nil, http.StatusUnprocessableEntity, cerr
		}
		plan.Config, plan.Warnings = cfg, []string{err.Error()}
		return plan, 0, nil
	}
	if errors.Is(err, verifactu.ErrCollaboratorNotConfigured) {
		return nil, http.StatusConflict, err
	}
	if err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	plan.Config, plan.Sub = sub.Config, &sub
	return plan, 0, nil
}

func planVerifactuEnvFallback(dryRun bool) (*verifactuSendPlan, int, error) {
	cfg, err := verifactu.LoadConfigFromEnv()
	if err != nil || cfg.Env != verifactu.EnvTest || cfg.CertP12Path == "" {
		return nil, http.StatusConflict, errors.New("guarda primero la configuración VERI*FACTU del cliente (no hay respaldo VERIFACTU_* de desarrollo)")
	}
	plan := &verifactuSendPlan{Source: "env", Mode: verifactu.ModeClientCertificate, Config: cfg,
		Key: verifactuChainKey{string(cfg.Env), cfg.Taxpayer.NIF, cfg.System.InstallationNumber}}
	if dryRun {
		if err := cfg.ValidateRecordFields(); err != nil {
			return nil, http.StatusConflict, err
		}
		return plan, 0, nil
	}
	if err := cfg.Validate(); err != nil {
		return nil, http.StatusConflict, err
	}
	cert, info, err := verifactu.LoadClientCertificate(cfg.CertP12Path, cfg.CertPassword)
	if err != nil {
		return nil, http.StatusConflict, err
	}
	plan.Sub = &verifactu.Submission{Config: cfg, Cert: cert, CertInfo: info}
	return plan, 0, nil
}

func (s *Server) handleBOVerifactuTestSend(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		boJSONError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	var req struct {
		DryRun bool `json:"dryRun"`
	}
	if r.ContentLength != 0 {
		if err := readJSONBody(r, &req); err != nil {
			boJSONError(w, http.StatusBadRequest, "JSON no válido")
			return
		}
	}
	ctx := r.Context()
	plan, status, err := s.planVerifactuSend(ctx, a, req.DryRun)
	if err != nil {
		boJSONError(w, status, err.Error())
		return
	}
	if req.DryRun {
		chain, err := loadVerifactuChain(ctx, s.db, plan.Key, false)
		if err != nil {
			boJSONError(w, http.StatusInternalServerError, "Error leyendo la cadena de huellas")
			return
		}
		record := verifactuTestRecord(plan.Config, chain, time.Now())
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": true, "dryRun": true, "source": plan.Source, "mode": plan.Mode, "number": record.Number,
			"warnings": plan.Warnings, "canSend": plan.Sub != nil,
			"envelope": string(verifactu.BuildRegFactuEnvelope(plan.Config.Taxpayer, plan.Config.System, []verifactu.AltaRecord{record})),
		})
		return
	}
	result, status, err := s.sendVerifactuTestRecord(ctx, a.ActiveRestaurantID, plan)
	if err != nil {
		resp := map[string]any{"success": false, "message": err.Error()}
		for k, v := range result {
			resp[k] = v
		}
		httpx.WriteJSON(w, status, resp)
		return
	}
	result["success"] = true
	httpx.WriteJSON(w, http.StatusOK, result)
}

func verifactuTestRecord(cfg verifactu.Config, chain *verifactuChain, now time.Time) verifactu.AltaRecord {
	seq, prev := 1, verifactu.PreviousRecord{}
	if chain != nil {
		seq, prev = chain.RecordsCount+1, chain.Previous
	}
	return verifactu.TestAltaRecord(cfg.Taxpayer, verifactu.TenantTestNumber(cfg.System.InstallationNumber, seq, now), prev, now)
}

// sendVerifactuTestRecord sends one record while holding the chain row lock,
// so two sends for the same issuer + installation can never fork the chain.
// The chain only advances when the AEAT accepts the record.
func (s *Server) sendVerifactuTestRecord(ctx context.Context, restaurantID int, plan *verifactuSendPlan) (map[string]any, int, error) {
	client, err := verifactu.NewClientWithCertificate(plan.Config, plan.Sub.Cert, plan.Sub.CertInfo)
	if err != nil {
		return nil, http.StatusUnprocessableEntity, err
	}
	ctx, cancel := context.WithTimeout(ctx, plan.Config.Timeout+15*time.Second)
	defer cancel()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, http.StatusInternalServerError, errors.New("error abriendo la transacción de la cadena")
	}
	defer tx.Rollback()
	k := plan.Key
	if _, err := tx.ExecContext(ctx, nativeSQL(
		`INSERT IGNORE INTO verifactu_chain_state (environment, issuer_nif, installation_number, restaurant_id) VALUES (?, ?, ?, ?)`,
		`INSERT INTO verifactu_chain_state (environment, issuer_nif, installation_number, restaurant_id) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`),
		k.Env, k.IssuerNIF, k.InstallationNumber, restaurantID); err != nil {
		return nil, http.StatusInternalServerError, errors.New("error preparando la cadena de huellas")
	}
	chain, err := loadVerifactuChain(ctx, tx, k, true)
	if err != nil || chain == nil {
		return nil, http.StatusInternalServerError, errors.New("error bloqueando la cadena de huellas")
	}
	now := time.Now()
	if chain.NextSendAfter != nil && now.Before(*chain.NextSendAfter) {
		wait := int(chain.NextSendAfter.Sub(now).Seconds()) + 1
		return map[string]any{"retryAfterSeconds": wait}, http.StatusTooManyRequests, fmt.Errorf("la AEAT pide esperar %d s entre envíos (TiempoEsperaEnvio)", wait)
	}
	record := verifactuTestRecord(plan.Config, chain, now)
	res, _, sendErr := client.SendAlta(ctx, []verifactu.AltaRecord{record})
	line, accepted := res.LineFor(record.Number)
	result := map[string]any{
		"source": plan.Source, "mode": plan.Mode, "number": record.Number, "huella": record.Huella,
		"estadoEnvio": res.Status, "estadoRegistro": line.Status, "codigoError": line.ErrorCode,
		"descripcionError": line.ErrorMessage, "csv": res.CSV, "tiempoEsperaEnvio": res.WaitSeconds,
		"qr": verifactu.QRURL(plan.Config.QRBaseURL, record), "installationNumber": plan.Config.System.InstallationNumber,
		"indicadorMultiplesOT": yesNoSN(plan.Config.System.MultipleTaxpayers),
	}
	lastErr := ""
	if sendErr != nil {
		lastErr = truncateRunes(sendErr.Error(), 512)
	} else if !accepted {
		lastErr = truncateRunes(strings.TrimSpace(line.ErrorCode+" "+line.ErrorMessage), 512)
	}
	var next any
	if res.WaitSeconds > 0 {
		next = now.Add(time.Duration(res.WaitSeconds) * time.Second).UTC()
	}
	update := `UPDATE verifactu_chain_state SET last_status = ?, last_csv = ?, last_error = ?, next_send_after = ?`
	args := []any{truncateRunes(firstNonEmpty(line.Status, res.Status), 32), truncateRunes(res.CSV, 64), lastErr, next}
	if accepted && sendErr == nil {
		update += `, records_count = records_count + 1, last_number = ?, last_issue_date = ?, last_huella = ?, last_generated_at = ?`
		args = append(args, record.Number, record.IssueDate.Format(time.DateOnly), record.Huella, record.GeneratedAt.UTC())
	}
	args = append(args, k.Env, k.IssuerNIF, k.InstallationNumber)
	if _, err := tx.ExecContext(ctx, portableSQL(update+` WHERE environment = ? AND issuer_nif = ? AND installation_number = ?`), args...); err != nil {
		log.Printf("[verifactu_multitenant_v1] restaurant=%d chain update failed after send: %v", restaurantID, err)
		return result, http.StatusInternalServerError, errors.New("la AEAT respondió pero no se pudo guardar la cadena")
	}
	if err := tx.Commit(); err != nil {
		return result, http.StatusInternalServerError, errors.New("la AEAT respondió pero no se pudo guardar la cadena")
	}
	log.Printf("[verifactu_multitenant_v1] restaurant=%d source=%s mode=%s number=%s estado_envio=%s estado_registro=%s csv=%s",
		restaurantID, plan.Source, plan.Mode, record.Number, res.Status, line.Status, res.CSV)
	if sendErr != nil {
		return result, http.StatusFailedDependency, sendErr
	}
	if !accepted {
		return result, http.StatusFailedDependency, errors.New("la AEAT no aceptó el registro de prueba")
	}
	return result, 0, nil
}
