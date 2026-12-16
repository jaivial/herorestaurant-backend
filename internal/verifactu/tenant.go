package verifactu

import (
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Multi-tenant (SaaS) model: one software company sells the billing system
// to many issuers (tenants). Each tenant sends its records either with its
// own certificate or through the company acting as social collaborator
// (Convenio de colaboración social, Resolución AEAT de 18/12/2024).
//
// Coordination id: verifactu_multitenant_v1
//
// Rules taken from the AEAT documentation:
//   - SistemaInformatico carries the PRODUCER (the software company, from the
//     platform config), never the tenant.
//   - NumeroInstalacion is per tenant, unique and never reused.
//   - IndicadorMultiplesOT is per user: "S" when the user operating the
//     system bills for more than one issuer.
//   - Cabecera.Representante is not filled with the software company; the
//     submitter is identified by the TLS certificate.
//   - The hash chain (RegistroAnterior) is independent per issuer and
//     installation number; callers keep that state.

// SubmissionMode is how a tenant's records reach the AEAT.
type SubmissionMode string

const (
	// ModeClientCertificate: the tenant uploaded its own .p12/.pfx.
	ModeClientCertificate SubmissionMode = "client_certificate"
	// ModeSocialCollaborator: sent with the software company's certificate,
	// only with a signed authorisation (Anexo I) on file.
	ModeSocialCollaborator SubmissionMode = "social_collaborator"
)

// ParseSubmissionMode accepts the canonical values plus short aliases.
func ParseSubmissionMode(s string) (SubmissionMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(ModeClientCertificate), "cliente", "client":
		return ModeClientCertificate, nil
	case string(ModeSocialCollaborator), "colaborador", "collaborator":
		return ModeSocialCollaborator, nil
	}
	return "", fmt.Errorf("modo de envío desconocido %q (client_certificate o social_collaborator)", s)
}

// ErrCollaboratorNotConfigured: the platform has no collaborator certificate
// yet (no convenio signed), so collaborator-mode tenants cannot send.
var ErrCollaboratorNotConfigured = errors.New("la empresa todavía no tiene configurado su certificado de colaborador social (VERIFACTU_COLABORADOR_CERT_P12_PATH)")

// Platform is the software company's side: producer data for
// SistemaInformatico, its collaborator certificate and the data of its
// responsible declaration. All of it comes from the environment.
type Platform struct {
	Env              Environment
	EndpointOverride string
	Timeout          time.Duration
	System           SystemInfo // InstallationNumber and IndicadorMultiplesOT are set per tenant
	CollaboratorNIF  string
	CollaboratorCert string // path to the .p12, outside the repository
	CollaboratorSeal bool
	Declaration      DeclarationInfo
}

// LoadPlatformFromEnv reads the shared VERIFACTU_ENV / VERIFACTU_SIF_* values
// plus the collaborator certificate (VERIFACTU_COLABORADOR_*) and the
// declaration fields (VERIFACTU_DR_*). Unlike the single-issuer mode, the
// producer never defaults to the issuer.
func LoadPlatformFromEnv() (Platform, error) {
	p := Platform{
		Env:              Environment(strings.ToLower(envOr("VERIFACTU_ENV", string(EnvTest)))),
		EndpointOverride: strings.TrimSpace(os.Getenv("VERIFACTU_ENDPOINT_URL")),
		Timeout:          30 * time.Second,
		// A SaaS serving several tenants supports several issuers by
		// construction (TipoUsoPosibleMultiOT = S).
		System:           systemFromEnv(true),
		CollaboratorCert: strings.TrimSpace(os.Getenv("VERIFACTU_COLABORADOR_CERT_P12_PATH")),
		CollaboratorSeal: envBool("VERIFACTU_COLABORADOR_SEAL_CERT", false),
		Declaration:      declarationFromEnv(),
	}
	p.CollaboratorNIF = NormalizeNIF(envOr("VERIFACTU_COLABORADOR_NIF", p.System.Producer.NIF))
	if raw := strings.TrimSpace(os.Getenv("VERIFACTU_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return p, fmt.Errorf("VERIFACTU_TIMEOUT: %w", err)
		}
		p.Timeout = d
	}
	cfg := Config{Env: p.Env}
	if err := cfg.resolveEndpoint(); err != nil {
		return p, err
	}
	p.Env = cfg.Env
	return p, nil
}

// CollaboratorReady reports whether collaborator-mode sends are configured.
// The password is only read when a send needs it, so public paths (the
// declaration) never touch the secret.
func (p Platform) CollaboratorReady() bool {
	hasPass := strings.TrimSpace(os.Getenv("VERIFACTU_COLABORADOR_CERT_P12_PASSWORD_FILE")) != "" || os.Getenv("VERIFACTU_COLABORADOR_CERT_P12_PASSWORD") != ""
	return p.CollaboratorCert != "" && hasPass && looksLikeNIF(p.CollaboratorNIF)
}

// Tenant is one issuer (obligado a expedir) using the system.
type Tenant struct {
	Issuer             Party
	Mode               SubmissionMode
	InstallationNumber string
}

// TenantConfig builds the client Config for a tenant: issuer from the
// tenant, SistemaInformatico from the platform with the tenant's own
// NumeroInstalacion and the per-user IndicadorMultiplesOT.
func (p Platform) TenantConfig(t Tenant, multipleOT, sealCert bool) (Config, error) {
	sys := p.System
	sys.InstallationNumber = strings.TrimSpace(t.InstallationNumber)
	sys.MultipleTaxpayers = multipleOT && sys.MultiTaxpayer
	cfg := Config{
		Env:         p.Env,
		SealCert:    sealCert,
		EndpointURL: p.EndpointOverride,
		Taxpayer:    Party{Name: strings.TrimSpace(t.Issuer.Name), NIF: NormalizeNIF(t.Issuer.NIF)},
		System:      sys,
		Timeout:     p.Timeout,
	}
	if err := cfg.resolveEndpoint(); err != nil {
		return cfg, err
	}
	return cfg, cfg.ValidateRecordFields()
}

// Submission is a tenant send ready to go: config plus the certificate the
// mode selected.
type Submission struct {
	Config   Config
	Cert     tls.Certificate
	CertInfo CertificateInfo
}

// ClientCertificate is the tenant's decrypted upload (never log it).
type ClientCertificate struct {
	P12      []byte
	Password string
}

// TenantSubmission selects the certificate for the tenant's mode and checks
// it may submit for the issuer:
//   - client_certificate: the uploaded certificate must belong to the issuer
//     or its representative and be valid now.
//   - social_collaborator: a valid signed authorisation must be on file and
//     the company's certificate must belong to the collaborator NIF.
func (p Platform) TenantSubmission(t Tenant, multipleOT bool, client *ClientCertificate, auth *CollaboratorAuthorization, now time.Time) (Submission, error) {
	var (
		cert tls.Certificate
		info CertificateInfo
		seal bool
		err  error
	)
	switch t.Mode {
	case ModeClientCertificate:
		if client == nil || len(client.P12) == 0 {
			return Submission{}, errors.New("el cliente no ha subido su certificado")
		}
		if cert, info, err = ParseClientCertificate(client.P12, client.Password); err != nil {
			return Submission{}, err
		}
		if err := info.CheckFor(t.Issuer.NIF, now); err != nil {
			return Submission{}, err
		}
		seal = info.SealLikely
	case ModeSocialCollaborator:
		if err := p.CheckCollaborator(t, auth, now); err != nil {
			return Submission{}, err
		}
		if !p.CollaboratorReady() {
			return Submission{}, ErrCollaboratorNotConfigured
		}
		pass, err := readSecret("VERIFACTU_COLABORADOR_CERT_P12_PASSWORD", "VERIFACTU_COLABORADOR_CERT_P12_PASSWORD_FILE")
		if err != nil {
			return Submission{}, fmt.Errorf("certificado de colaborador: %w", err)
		}
		if cert, info, err = LoadClientCertificate(p.CollaboratorCert, pass); err != nil {
			return Submission{}, fmt.Errorf("certificado de colaborador: %w", err)
		}
		if err := info.CheckFor(p.CollaboratorNIF, now); err != nil {
			return Submission{}, fmt.Errorf("certificado de colaborador: %w", err)
		}
		seal = p.CollaboratorSeal || info.SealLikely
	default:
		return Submission{}, fmt.Errorf("modo de envío desconocido %q", t.Mode)
	}
	cfg, err := p.TenantConfig(t, multipleOT, seal)
	if err != nil {
		return Submission{}, err
	}
	return Submission{Config: cfg, Cert: cert, CertInfo: info}, nil
}

// CheckCollaborator validates everything the collaborator path needs except
// the certificate itself, so it can be checked before the convenio exists.
func (p Platform) CheckCollaborator(t Tenant, auth *CollaboratorAuthorization, now time.Time) error {
	if auth == nil {
		return errors.New("no hay autorización firmada del cliente para el envío como colaborador social")
	}
	return auth.Validate(t.Issuer.NIF, p.CollaboratorNIF, now)
}

// AuthorizationModelAnexoI identifies the AEAT model the tenant signs.
const AuthorizationModelAnexoI = "AEAT-RES-2024-12-18-ANEXO-I"

// Signature methods accepted as a real signature of the authorisation. A
// plain "I accept the terms" checkbox is deliberately not one of them.
var SignatureMethods = map[string]string{
	"otp_sms":              "Firma con código de un solo uso (OTP) enviado por SMS",
	"electronic_signature": "Firma electrónica (certificado cualificado o avanzada)",
	"handwritten":          "Firma manuscrita en papel, digitalizada",
}

// CollaboratorAuthorization is the signed Anexo I authorisation that lets the
// software company submit records for the issuer as social collaborator.
type CollaboratorAuthorization struct {
	Model           string     `json:"model"`
	IssuerNIF       string     `json:"issuerNif"`
	CollaboratorNIF string     `json:"collaboratorNif"`
	SignerName      string     `json:"signerName"`
	SignerNIF       string     `json:"signerNif"`
	SignerCapacity  string     `json:"signerCapacity"` // titular | representante
	SignatureMethod string     `json:"signatureMethod"`
	Evidence        string     `json:"evidence"` // OTP transaction, masked phone, IP, signature report...
	DocumentSHA256  string     `json:"documentSha256"`
	DocumentRef     string     `json:"documentRef,omitempty"`
	SignedAt        time.Time  `json:"signedAt"`
	RevokedAt       *time.Time `json:"revokedAt,omitempty"`
}

// Validate reports every problem at once. collaboratorNIF may be empty when
// the platform is not configured yet; then only its format is checked.
func (a CollaboratorAuthorization) Validate(issuerNIF, collaboratorNIF string, now time.Time) error {
	var problems []string
	add := func(cond bool, msg string) {
		if cond {
			problems = append(problems, msg)
		}
	}
	issuerNIF = NormalizeNIF(issuerNIF)
	add(a.RevokedAt != nil, "la autorización está revocada")
	add(strings.TrimSpace(a.Model) == "", "falta el modelo de autorización (Anexo I)")
	add(issuerNIF == "" || NormalizeNIF(a.IssuerNIF) != issuerNIF, "la autorización no es del NIF del emisor")
	add(!looksLikeNIF(NormalizeNIF(a.CollaboratorNIF)), "falta el NIF del colaborador social autorizado")
	add(collaboratorNIF != "" && NormalizeNIF(a.CollaboratorNIF) != NormalizeNIF(collaboratorNIF), "la autorización es para otro colaborador social")
	add(strings.TrimSpace(a.SignerName) == "", "falta quién firma")
	add(!looksLikeNIF(NormalizeNIF(a.SignerNIF)), "falta el NIF de quien firma")
	switch a.SignerCapacity {
	case "titular":
		add(NormalizeNIF(a.SignerNIF) != issuerNIF, "si firma el titular, su NIF debe ser el del emisor")
	case "representante":
	default:
		problems = append(problems, "signerCapacity debe ser titular o representante")
	}
	_, okMethod := SignatureMethods[a.SignatureMethod]
	add(!okMethod, "método de firma no válido (otp_sms, electronic_signature o handwritten; aceptar condiciones no es una firma)")
	add(len(strings.TrimSpace(a.Evidence)) < 20, "falta la evidencia de la firma (p. ej. id de la transacción OTP, teléfono enmascarado, IP y hora)")
	if raw, err := hex.DecodeString(a.DocumentSHA256); err != nil || len(raw) != 32 {
		problems = append(problems, "documentSha256 debe ser el SHA-256 del documento firmado en hexadecimal")
	}
	add(a.SignedAt.IsZero() || a.SignedAt.After(now.Add(5*time.Minute)), "fecha de firma vacía o futura")
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}
