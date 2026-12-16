package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
	"preactvillacarmen/internal/verifactu"
)

// runTenant drives the multi-tenant path (verifactu_multitenant_v1) with the
// same verifactu.Platform.TenantSubmission the backoffice uses. The tenant is
// the VERIFACTU_OBLIGADO_* issuer; its certificate file is read into memory
// as an upload would be. Nothing secret is printed.
func runTenant(cmd, configDir string) {
	platform, err := verifactu.LoadPlatformFromEnv()
	if err != nil {
		fail("%v", err)
	}
	if platform.Env != verifactu.EnvTest {
		fail("VERIFACTU_ENV=%s: this tool only talks to the AEAT test environment", platform.Env)
	}
	mode, err := verifactu.ParseSubmissionMode(envDefault("VERIFACTU_TENANT_MODE", string(verifactu.ModeClientCertificate)))
	if err != nil {
		fail("%v", err)
	}
	statePath := envDefault("VERIFACTU_TENANT_STATE_FILE", filepath.Join(configDir, "tenant-state.json"))
	state := loadState(statePath)
	if state.InstallationNumber == "" {
		state.InstallationNumber = uuid.NewString()
		saveState(statePath, state)
	}
	tenant := verifactu.Tenant{
		Issuer:             verifactu.Party{Name: os.Getenv("VERIFACTU_OBLIGADO_NOMBRE"), NIF: os.Getenv("VERIFACTU_OBLIGADO_NIF")},
		Mode:               mode,
		InstallationNumber: state.InstallationNumber,
	}
	multipleOT := platform.System.MultipleTaxpayers // VERIFACTU_SIF_INDICADOR_MULTIPLES_OT
	fmt.Println("mode:               ", mode)
	fmt.Println("issuer:             ", tenant.Issuer.NIF, tenant.Issuer.Name)
	fmt.Println("producer:           ", platform.System.Producer.NIF, platform.System.Producer.Name)
	fmt.Println("installation number:", tenant.InstallationNumber)

	var client *verifactu.ClientCertificate
	var auth *verifactu.CollaboratorAuthorization
	switch mode {
	case verifactu.ModeClientCertificate:
		raw, err := os.ReadFile(os.Getenv("VERIFACTU_CERT_P12_PATH"))
		if err != nil {
			fail("read tenant certificate (VERIFACTU_CERT_P12_PATH): %v", err)
		}
		pass, err := readPasswordFile(os.Getenv("VERIFACTU_CERT_P12_PASSWORD_FILE"))
		if err != nil {
			fail("%v", err)
		}
		client = &verifactu.ClientCertificate{P12: raw, Password: pass}
	case verifactu.ModeSocialCollaborator:
		auth = loadAuthorization(os.Getenv("VERIFACTU_TENANT_AUTHORIZATION_FILE"))
	}

	now := time.Now()
	sub, err := platform.TenantSubmission(tenant, multipleOT, client, auth, now)
	if errors.Is(err, verifactu.ErrCollaboratorNotConfigured) {
		// The authorisation and record fields are valid; only the company
		// certificate is missing, so nothing can be sent yet.
		cfg, cerr := platform.TenantConfig(tenant, multipleOT, platform.CollaboratorSeal)
		if cerr != nil {
			fail("%v", cerr)
		}
		fmt.Println("authorisation:       valid (", auth.SignatureMethod, "signed", auth.SignedAt.Format(time.DateOnly), "by", auth.SignerName, ")")
		fmt.Println("warning:", err)
		if cmd == "tenant-dry-run" {
			printEnvelope(cfg, state)
			return
		}
		if cmd == "tenant-send-test" {
			fail("collaborator mode is not ready to send: %v", err)
		}
		fmt.Println("OK: collaborator path validated without sending.")
		return
	}
	if err != nil {
		fail("%v", err)
	}
	fmt.Println("endpoint:           ", sub.Config.EndpointURL)
	printCert(sub.CertInfo, sub.Config)

	switch cmd {
	case "tenant-check":
		fmt.Println("OK: tenant ready for the AEAT test environment.")
	case "tenant-dry-run":
		printEnvelope(sub.Config, state)
	case "tenant-send-test":
		c, err := verifactu.NewClientWithCertificate(sub.Config, sub.Cert, sub.CertInfo)
		if err != nil {
			fail("%v", err)
		}
		record := tenantRecord(sub.Config, state, now)
		ctx, cancel := context.WithTimeout(context.Background(), sub.Config.Timeout+5*time.Second)
		defer cancel()
		sendAndReport(ctx, c, sub.Config, record)
		state.Counter++
		state.Previous = record.AsPrevious()
		saveState(statePath, state)
		fmt.Println("OK: tenant record accepted; chain saved to", statePath)
	default:
		usage()
	}
}

func tenantRecord(cfg verifactu.Config, state sandboxState, now time.Time) verifactu.AltaRecord {
	number := verifactu.TenantTestNumber(cfg.System.InstallationNumber, state.Counter+1, now)
	return verifactu.TestAltaRecord(cfg.Taxpayer, number, state.Previous, now)
}

func printEnvelope(cfg verifactu.Config, state sandboxState) {
	record := tenantRecord(cfg, state, time.Now())
	os.Stdout.Write(verifactu.BuildRegFactuEnvelope(cfg.Taxpayer, cfg.System, []verifactu.AltaRecord{record}))
	fmt.Println()
}

func loadAuthorization(path string) *verifactu.CollaboratorAuthorization {
	if path == "" {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		fail("read %s: %v", path, err)
	}
	var a verifactu.CollaboratorAuthorization
	if err := json.Unmarshal(raw, &a); err != nil {
		fail("parse %s: %v", path, err)
	}
	return &a
}

func readPasswordFile(path string) (string, error) {
	if path == "" {
		return os.Getenv("VERIFACTU_CERT_P12_PASSWORD"), nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("VERIFACTU_CERT_P12_PASSWORD_FILE: %w", err)
	}
	return string(trimNewline(raw)), nil
}

func trimNewline(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

func envDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
