// Command verifactu-sandbox checks the VERI*FACTU setup and sends test
// records to the AEAT test environment ("pruebas"). It refuses to run against
// production: records sent there are legally binding.
//
// Coordination id: verifactu_aeat_sandbox_v1
//
//	go run ./cmd/verifactu-sandbox check      # config + certificate, no network
//	go run ./cmd/verifactu-sandbox dry-run    # print the SOAP request, no network
//	go run ./cmd/verifactu-sandbox send-test  # send one F2 test invoice to AEAT pruebas
//
// Settings come from the process environment, plus VERIFACTU_ENV_FILE
// (default ~/.config/villacarmen/verifactu/verifactu.env). See
// docs/VERIFACTU-SANDBOX.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"preactvillacarmen/internal/verifactu"
)

type sandboxState struct {
	Counter  int                      `json:"counter"`
	Previous verifactu.PreviousRecord `json:"previous"`
}

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	configDir := defaultConfigDir()
	envFile := os.Getenv("VERIFACTU_ENV_FILE")
	if envFile == "" {
		envFile = filepath.Join(configDir, "verifactu.env")
	}
	if _, err := os.Stat(envFile); err == nil {
		// Load never overrides variables already set in the environment.
		if err := godotenv.Load(envFile); err != nil {
			fail("read %s: %v", envFile, err)
		}
		fmt.Println("env file:", envFile)
	}

	cfg, err := verifactu.LoadConfigFromEnv()
	if err != nil {
		fail("%v", err)
	}
	if cfg.Env != verifactu.EnvTest {
		fail("VERIFACTU_ENV=%s: this tool only talks to the AEAT test environment", cfg.Env)
	}
	fmt.Println("environment:", cfg.Env)
	fmt.Println("endpoint:   ", cfg.EndpointURL)

	statePath := os.Getenv("VERIFACTU_SANDBOX_STATE_FILE")
	if statePath == "" {
		statePath = filepath.Join(configDir, "sandbox-state.json")
	}

	switch cmd {
	case "check":
		client := mustClient(cfg)
		printCert(client.Cert, cfg)
		fmt.Println("OK: configuration and certificate are ready for the AEAT test environment.")
	case "dry-run":
		if err := cfg.Validate(); err != nil {
			fmt.Println("warning:", err)
		}
		state := loadState(statePath)
		record := testRecord(cfg, state)
		os.Stdout.Write(verifactu.BuildRegFactuEnvelope(cfg.Taxpayer, cfg.System, []verifactu.AltaRecord{record}))
		fmt.Println()
	case "send-test":
		client := mustClient(cfg)
		printCert(client.Cert, cfg)
		state := loadState(statePath)
		record := testRecord(cfg, state)
		ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout+5*time.Second)
		defer cancel()
		fmt.Println("sending", record.Number, "total", verifactu.FormatCents(record.TotalCents()), "EUR ...")
		res, raw, err := client.SendAlta(ctx, []verifactu.AltaRecord{record})
		if err != nil {
			if os.Getenv("VERIFACTU_DEBUG") != "" && len(raw) > 0 {
				fmt.Println(string(raw))
			}
			fail("%v", err)
		}
		fmt.Println("EstadoEnvio:", res.Status, "CSV:", res.CSV, "TiempoEsperaEnvio:", res.WaitSeconds, "s")
		accepted := false
		for _, l := range res.Lines {
			fmt.Printf("  %s -> %s %s %s\n", l.Number, l.Status, l.ErrorCode, l.ErrorMessage)
			if l.Number == record.Number && (l.Status == "Correcto" || l.Status == "AceptadoConErrores") {
				accepted = true
			}
		}
		fmt.Println("QR:", verifactu.QRURL(cfg.QRBaseURL, record))
		if !accepted {
			fail("AEAT did not accept the record")
		}
		state.Counter++
		state.Previous = verifactu.PreviousRecord{IssuerNIF: record.IssuerNIF, Number: record.Number, IssueDate: record.IssueDate, Huella: record.Huella}
		saveState(statePath, state)
		fmt.Println("OK: record accepted by the AEAT test environment; chain saved to", statePath)
	default:
		usage()
	}
}

// testRecord is a restaurant-like simplified invoice: 10.00 + 10 % IVA.
func testRecord(cfg verifactu.Config, state sandboxState) verifactu.AltaRecord {
	now := time.Now()
	serie := os.Getenv("VERIFACTU_SANDBOX_SERIE")
	if serie == "" {
		serie = "PRUEBA"
	}
	return verifactu.NewAltaRecord(verifactu.AltaRecord{
		IssuerNIF:   cfg.Taxpayer.NIF,
		IssuerName:  cfg.Taxpayer.Name,
		Number:      fmt.Sprintf("%s-%s-%04d", serie, now.Format("20060102"), state.Counter+1),
		IssueDate:   now,
		InvoiceType: verifactu.InvoiceTypeSimplified,
		Description: "Prueba VERI*FACTU entorno de pruebas (consumo en restaurante)",
		Lines:       []verifactu.TaxLine{{RateBasisPoints: 1000, BaseCents: 1000, TaxCents: 100}},
		Previous:    state.Previous,
	}, now)
}

func mustClient(cfg verifactu.Config) *verifactu.Client {
	client, err := verifactu.NewClient(cfg)
	if err != nil {
		fail("%v", err)
	}
	return client
}

// printCert prints only public certificate data and flags mismatches.
func printCert(info verifactu.CertificateInfo, cfg verifactu.Config) {
	fmt.Println("certificate subject:", info.Subject)
	fmt.Println("certificate issuer: ", info.Issuer)
	fmt.Println("valid until:        ", info.NotAfter.Format(time.DateOnly))
	if time.Now().After(info.NotAfter) {
		fail("the certificate expired on %s", info.NotAfter.Format(time.DateOnly))
	}
	if days := time.Until(info.NotAfter).Hours() / 24; days < 30 {
		fmt.Printf("warning: the certificate expires in %.0f days\n", days)
	}
	if info.SealLikely && !cfg.SealCert {
		fmt.Println("warning: this looks like a seal certificate; set VERIFACTU_SEAL_CERT=true to use the prewww10 host")
	}
	if cfg.Taxpayer.NIF != info.HolderNIF && cfg.Taxpayer.NIF != info.EntityNIF {
		fmt.Println("warning: VERIFACTU_OBLIGADO_NIF does not match the certificate; the holder must be the taxpayer or be authorised (apoderamiento/colaborador social) to submit for it")
	}
}

func defaultConfigDir() string {
	if dir := os.Getenv("VERIFACTU_CONFIG_DIR"); dir != "" {
		return dir
	}
	base, err := os.UserConfigDir()
	if err != nil {
		base = "."
	}
	return filepath.Join(base, "villacarmen", "verifactu")
}

func loadState(path string) sandboxState {
	var s sandboxState
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s
	}
	if err != nil {
		fail("read %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		fail("parse %s: %v", path, err)
	}
	return s
}

func saveState(path string, s sandboxState) {
	raw, _ := json.MarshalIndent(s, "", "  ")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		fail("%v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		fail("write %s: %v", path, err)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: verifactu-sandbox check|dry-run|send-test")
	os.Exit(2)
}

func fail(format string, args ...any) {
	fmt.Fprintln(os.Stderr, "error: "+strings.TrimSpace(fmt.Sprintf(format, args...)))
	os.Exit(1)
}
