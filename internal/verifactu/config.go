// Package verifactu talks to the AEAT VERI*FACTU web service (Real Decreto
// 1007/2023, Orden HAC/1177/2024): it builds RegistroAlta records with the
// official chained hash (huella), wraps them in the RegFactuSistemaFacturacion
// SOAP envelope and sends them over mutual TLS with the taxpayer's qualified
// certificate.
//
// Coordination id: verifactu_aeat_sandbox_v1
//
// The default environment is the AEAT test environment ("pruebas"). Records
// sent there have no fiscal effect. Production must be selected explicitly
// (VERIFACTU_ENV=production) and every caller should add its own guard on top.
package verifactu

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// Environment selects which AEAT host receives the records.
type Environment string

const (
	EnvTest       Environment = "test"
	EnvProduction Environment = "production"
)

// Official VERI*FACTU SOAP endpoints (service sfVerifactu, port
// SistemaVerifactu). The "sello" hosts are for seal certificates (certificado
// de sello electrónico); personal and representative certificates use the
// plain hosts.
const (
	EndpointTest           = "https://prewww1.aeat.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP"
	EndpointTestSeal       = "https://prewww10.aeat.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP"
	EndpointProduction     = "https://www1.agenciatributaria.gob.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP"
	EndpointProductionSeal = "https://www10.agenciatributaria.gob.es/wlpl/TIKE-CONT/ws/SistemaFacturacion/VerifactuSOAP"

	// QR verification ("cotejo") pages printed on the invoice.
	QRBaseTest       = "https://prewww2.aeat.es/wlpl/TIKE-CONT/ValidarQR"
	QRBaseProduction = "https://www2.agenciatributaria.gob.es/wlpl/TIKE-CONT/ValidarQR"
)

// Party is a name + NIF pair as the AEAT schema uses it (ObligadoEmision,
// SistemaInformatico producer, ...).
type Party struct {
	Name string
	NIF  string
}

// SystemInfo describes the billing software (SistemaInformatico block). It
// identifies the producer of the software, not the restaurant.
type SystemInfo struct {
	Producer           Party
	SystemName         string // NombreSistemaInformatico
	SystemID           string // IdSistemaInformatico, 2 alphanumeric chars
	Version            string
	InstallationNumber string // NumeroInstalacion
	OnlyVerifactu      bool   // TipoUsoPosibleSoloVerifactu
	MultiTaxpayer      bool   // TipoUsoPosibleMultiOT
	MultipleTaxpayers  bool   // IndicadorMultiplesOT
}

// Config is everything the client needs. Secrets (certificate password) are
// only ever read from the environment or a file outside the repository.
type Config struct {
	Env          Environment
	SealCert     bool
	EndpointURL  string // resolved; VERIFACTU_ENDPOINT_URL overrides
	QRBaseURL    string
	CertP12Path  string
	CertPassword string `json:"-"`
	Taxpayer     Party  // ObligadoEmision: the restaurant's legal entity
	System       SystemInfo
	Timeout      time.Duration
}

// LoadConfigFromEnv reads the VERIFACTU_* variables. It does not validate;
// call Validate before using the result.
func LoadConfigFromEnv() (Config, error) {
	cfg := Config{
		Env:         Environment(strings.ToLower(envOr("VERIFACTU_ENV", string(EnvTest)))),
		SealCert:    envBool("VERIFACTU_SEAL_CERT", false),
		EndpointURL: strings.TrimSpace(os.Getenv("VERIFACTU_ENDPOINT_URL")),
		CertP12Path: strings.TrimSpace(os.Getenv("VERIFACTU_CERT_P12_PATH")),
		Taxpayer: Party{
			Name: strings.TrimSpace(os.Getenv("VERIFACTU_OBLIGADO_NOMBRE")),
			NIF:  strings.ToUpper(strings.TrimSpace(os.Getenv("VERIFACTU_OBLIGADO_NIF"))),
		},
		System:  systemFromEnv(false),
		Timeout: 30 * time.Second,
	}
	if raw := strings.TrimSpace(os.Getenv("VERIFACTU_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return cfg, fmt.Errorf("VERIFACTU_TIMEOUT: %w", err)
		}
		cfg.Timeout = d
	}
	// The producer defaults to the taxpayer: a restaurant running its own
	// in-house system is its own software producer.
	if cfg.System.Producer.NIF == "" {
		cfg.System.Producer = cfg.Taxpayer
	}

	password, err := readSecret("VERIFACTU_CERT_P12_PASSWORD", "VERIFACTU_CERT_P12_PASSWORD_FILE")
	if err != nil {
		return cfg, err
	}
	cfg.CertPassword = password
	return cfg, cfg.resolveEndpoint()
}

// systemFromEnv reads the SistemaInformatico block (VERIFACTU_SIF_*).
func systemFromEnv(defaultMultiOT bool) SystemInfo {
	return SystemInfo{
		Producer: Party{
			Name: strings.TrimSpace(os.Getenv("VERIFACTU_SIF_PRODUCTOR_NOMBRE")),
			NIF:  strings.ToUpper(strings.TrimSpace(os.Getenv("VERIFACTU_SIF_PRODUCTOR_NIF"))),
		},
		SystemName:         envOr("VERIFACTU_SIF_NOMBRE", "HeroRestaurant TPV"),
		SystemID:           strings.ToUpper(envOr("VERIFACTU_SIF_ID", "HR")),
		Version:            envOr("VERIFACTU_SIF_VERSION", "1.0"),
		InstallationNumber: envOr("VERIFACTU_SIF_NUM_INSTALACION", "1"),
		OnlyVerifactu:      envBool("VERIFACTU_SIF_SOLO_VERIFACTU", true),
		MultiTaxpayer:      envBool("VERIFACTU_SIF_MULTI_OT", defaultMultiOT),
		MultipleTaxpayers:  envBool("VERIFACTU_SIF_INDICADOR_MULTIPLES_OT", false),
	}
}

// resolveEndpoint normalises Env and fills EndpointURL (unless overridden)
// and QRBaseURL for the environment and certificate kind.
func (cfg *Config) resolveEndpoint() error {
	switch cfg.Env {
	case EnvTest, "pruebas", "sandbox", "pre":
		cfg.Env = EnvTest
		cfg.QRBaseURL = QRBaseTest
		if cfg.EndpointURL == "" {
			cfg.EndpointURL = pick(cfg.SealCert, EndpointTestSeal, EndpointTest)
		}
	case EnvProduction, "prod", "produccion":
		cfg.Env = EnvProduction
		cfg.QRBaseURL = QRBaseProduction
		if cfg.EndpointURL == "" {
			cfg.EndpointURL = pick(cfg.SealCert, EndpointProductionSeal, EndpointProduction)
		}
	default:
		return fmt.Errorf("VERIFACTU_ENV must be test or production, got %q", cfg.Env)
	}
	return nil
}

// Validate reports every missing or malformed setting at once so a first
// install does not need one run per mistake. It never echoes secret values.
func (c Config) Validate() error {
	var problems []string
	if c.CertP12Path == "" {
		problems = append(problems, "VERIFACTU_CERT_P12_PATH is empty")
	} else if st, err := os.Stat(c.CertP12Path); err != nil {
		problems = append(problems, "VERIFACTU_CERT_P12_PATH is not readable: "+err.Error())
	} else if st.Mode().Perm()&0o077 != 0 {
		problems = append(problems, fmt.Sprintf("certificate file permissions are %o; run chmod 600 on it", st.Mode().Perm()))
	}
	if c.CertPassword == "" {
		problems = append(problems, "certificate password missing (VERIFACTU_CERT_P12_PASSWORD or VERIFACTU_CERT_P12_PASSWORD_FILE)")
	}
	if err := c.ValidateRecordFields(); err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// ValidateRecordFields checks what goes into every record (issuer, producer,
// system id), independent of where the certificate comes from.
func (c Config) ValidateRecordFields() error {
	var problems []string
	if c.Taxpayer.Name == "" {
		problems = append(problems, "issuer name is empty (VERIFACTU_OBLIGADO_NOMBRE or the tenant's razon social)")
	}
	if !looksLikeNIF(c.Taxpayer.NIF) {
		problems = append(problems, "issuer NIF is empty or not a 9-character NIF (VERIFACTU_OBLIGADO_NIF or the tenant's NIF)")
	}
	if c.System.Producer.Name == "" || !looksLikeNIF(c.System.Producer.NIF) {
		problems = append(problems, "software producer name/NIF missing (VERIFACTU_SIF_PRODUCTOR_NOMBRE / VERIFACTU_SIF_PRODUCTOR_NIF, defaults to the taxpayer)")
	}
	if len(c.System.SystemID) != 2 {
		problems = append(problems, "VERIFACTU_SIF_ID must be exactly 2 characters")
	}
	if n := len(c.System.InstallationNumber); n == 0 || n > 100 {
		problems = append(problems, "NumeroInstalacion must have 1 to 100 characters")
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func looksLikeNIF(nif string) bool { return len(nif) == 9 }

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envBool(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "s", "si", "sí":
		return true
	case "0", "false", "no", "n":
		return false
	}
	return def
}

func pick(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// readSecret prefers the *_FILE variant (docker/systemd secrets) so the
// password does not have to live in the process environment.
func readSecret(valueKey, fileKey string) (string, error) {
	if path := strings.TrimSpace(os.Getenv(fileKey)); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", fileKey, err)
		}
		return strings.TrimRight(string(raw), "\r\n"), nil
	}
	return os.Getenv(valueKey), nil
}
