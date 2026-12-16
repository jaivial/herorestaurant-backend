package verifactu

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Invoice types (L2 list). A restaurant ticket is F2 (factura simplificada).
const (
	InvoiceTypeComplete   = "F1"
	InvoiceTypeSimplified = "F2"
)

// TaxLine is one DetalleDesglose entry (IVA, régimen general, sujeta y no
// exenta). Amounts are integer cents, as the POS stores them.
type TaxLine struct {
	RateBasisPoints int64 // 1000 = 10.00 %
	BaseCents       int64
	TaxCents        int64
}

// PreviousRecord is the Encadenamiento.RegistroAnterior block: the last
// record sent by this taxpayer (any series). Zero value means "first record".
type PreviousRecord struct {
	IssuerNIF string
	Number    string
	IssueDate time.Time
	Huella    string
}

// IsZero reports whether this is the first record of the chain.
func (p PreviousRecord) IsZero() bool { return p.Huella == "" }

// AltaRecord is a RegistroAlta. Build it with NewAltaRecord so the huella and
// timestamp are consistent with each other.
type AltaRecord struct {
	IssuerNIF   string
	IssuerName  string
	Number      string // NumSerieFactura (serie + número), max 60 chars
	IssueDate   time.Time
	InvoiceType string
	Description string
	Lines       []TaxLine
	Previous    PreviousRecord
	GeneratedAt time.Time // FechaHoraHusoGenRegistro
	Huella      string
}

// TotalTaxCents is CuotaTotal.
func (r AltaRecord) TotalTaxCents() int64 {
	var t int64
	for _, l := range r.Lines {
		t += l.TaxCents
	}
	return t
}

// TotalCents is ImporteTotal (base + cuota).
func (r AltaRecord) TotalCents() int64 {
	var t int64
	for _, l := range r.Lines {
		t += l.BaseCents + l.TaxCents
	}
	return t
}

// madrid is the time zone the AEAT expects FechaHoraHusoGenRegistro in.
var madrid = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		return time.FixedZone("CET", 3600)
	}
	return loc
}()

// NewAltaRecord fills GeneratedAt (now, Europe/Madrid, second precision) and
// computes the chained huella.
func NewAltaRecord(r AltaRecord, now time.Time) AltaRecord {
	if r.InvoiceType == "" {
		r.InvoiceType = InvoiceTypeSimplified
	}
	r.IssuerNIF = strings.ToUpper(strings.TrimSpace(r.IssuerNIF))
	r.GeneratedAt = now.In(madrid).Truncate(time.Second)
	r.Huella = AltaHuella(r)
	return r
}

// AltaHuella implements the AEAT "huella" for a RegistroAlta: SHA-256 over
// the field=value pairs joined by '&', hex in upper case. Values are the
// exact strings sent in the XML.
func AltaHuella(r AltaRecord) string {
	payload := strings.Join([]string{
		"IDEmisorFactura=" + strings.TrimSpace(r.IssuerNIF),
		"NumSerieFactura=" + strings.TrimSpace(r.Number),
		"FechaExpedicionFactura=" + FormatDate(r.IssueDate),
		"TipoFactura=" + r.InvoiceType,
		"CuotaTotal=" + FormatCents(r.TotalTaxCents()),
		"ImporteTotal=" + FormatCents(r.TotalCents()),
		"Huella=" + strings.TrimSpace(r.Previous.Huella),
		"FechaHoraHusoGenRegistro=" + FormatTimestamp(r.GeneratedAt),
	}, "&")
	sum := sha256.Sum256([]byte(payload))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// FormatDate is the AEAT date format dd-mm-yyyy.
func FormatDate(t time.Time) string { return t.Format("02-01-2006") }

// FormatTimestamp is ISO 8601 with offset, e.g. 2024-01-01T19:20:30+01:00.
func FormatTimestamp(t time.Time) string { return t.In(madrid).Format("2006-01-02T15:04:05-07:00") }

// FormatCents renders integer cents as the decimal the schema expects
// ("12.35", "-3.00").
func FormatCents(c int64) string {
	sign := ""
	if c < 0 {
		sign, c = "-", -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

// QRURL is the verification URL that must be printed as a QR code on the
// invoice (ValidarQR, the "cotejo" service).
func QRURL(base string, r AltaRecord) string {
	q := url.Values{}
	q.Set("nif", r.IssuerNIF)
	q.Set("numserie", r.Number)
	q.Set("fecha", FormatDate(r.IssueDate))
	q.Set("importe", FormatCents(r.TotalCents()))
	return base + "?" + q.Encode()
}

// TestAltaRecord is the restaurant-like simplified invoice (10.00 + 10 % IVA)
// used to probe the AEAT test environment.
func TestAltaRecord(issuer Party, number string, previous PreviousRecord, now time.Time) AltaRecord {
	return NewAltaRecord(AltaRecord{
		IssuerNIF:   issuer.NIF,
		IssuerName:  issuer.Name,
		Number:      number,
		IssueDate:   now.In(madrid),
		InvoiceType: InvoiceTypeSimplified,
		Description: "Prueba VERI*FACTU entorno de pruebas (consumo en restaurante)",
		Lines:       []TaxLine{{RateBasisPoints: 1000, BaseCents: 1000, TaxCents: 100}},
		Previous:    previous,
	}, now)
}

// AsPrevious returns the RegistroAnterior block that chains to this record.
func (r AltaRecord) AsPrevious() PreviousRecord {
	return PreviousRecord{IssuerNIF: r.IssuerNIF, Number: r.Number, IssueDate: r.IssueDate, Huella: r.Huella}
}

// LineFor returns the AEAT answer line for a record number and whether the
// record was accepted (Correcto or AceptadoConErrores).
func (res Response) LineFor(number string) (ResponseLine, bool) {
	for _, l := range res.Lines {
		if l.Number == number {
			return l, l.Status == "Correcto" || l.Status == "AceptadoConErrores"
		}
	}
	return ResponseLine{}, false
}

// TenantTestNumber is the NumSerieFactura of a tenant test record. It carries
// the start of the installation number so two installations of the same
// issuer never collide on IDFactura (issuer + number + date).
func TenantTestNumber(installationNumber string, seq int, now time.Time) string {
	prefix := strings.ToUpper(strings.ReplaceAll(installationNumber, "-", ""))
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	return fmt.Sprintf("PRUEBA-%s-%s-%04d", prefix, now.In(madrid).Format("20060102"), seq)
}
