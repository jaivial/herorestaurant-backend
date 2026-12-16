package verifactu

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"fmt"
	"os"
	"strings"
	"time"

	"software.sslmate.com/src/go-pkcs12"
)

// CertificateInfo is the non-secret summary of the loaded certificate, safe
// to print in logs or a CLI.
type CertificateInfo struct {
	Subject    string
	Issuer     string
	NotBefore  time.Time
	NotAfter   time.Time
	HolderNIF  string // from SERIALNUMBER (IDCES-/IDCES-...)
	EntityNIF  string // from organizationIdentifier (VATES-...), representative certs
	SealLikely bool   // no personal serial number but an entity id: seal certificate
}

var (
	oidSerialNumber           = asn1.ObjectIdentifier{2, 5, 4, 5}
	oidOrganizationIdentifier = asn1.ObjectIdentifier{2, 5, 4, 97}
)

// LoadClientCertificate decodes a PKCS#12 (.p12/.pfx) file, including the
// AES/PBES2 encryption modern browsers and the FNMT use, and returns it ready
// for mutual TLS.
func LoadClientCertificate(path, password string) (tls.Certificate, CertificateInfo, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return tls.Certificate{}, CertificateInfo{}, err
	}
	return ParseClientCertificate(raw, password)
}

// ParseClientCertificate is LoadClientCertificate for bytes already in memory
// (a certificate uploaded by a tenant and decrypted from the database).
func ParseClientCertificate(raw []byte, password string) (tls.Certificate, CertificateInfo, error) {
	key, leaf, chain, err := pkcs12.DecodeChain(raw, password)
	if err != nil {
		return tls.Certificate{}, CertificateInfo{}, fmt.Errorf("decode PKCS#12 (wrong password or unsupported file; re-export it as .p12 with private key): %w", err)
	}
	cert := tls.Certificate{PrivateKey: key, Leaf: leaf, Certificate: [][]byte{leaf.Raw}}
	for _, ca := range chain {
		cert.Certificate = append(cert.Certificate, ca.Raw)
	}
	return cert, describeCertificate(leaf), nil
}

func describeCertificate(c *x509.Certificate) CertificateInfo {
	info := CertificateInfo{
		Subject:   c.Subject.String(),
		Issuer:    c.Issuer.String(),
		NotBefore: c.NotBefore,
		NotAfter:  c.NotAfter,
	}
	for _, atv := range c.Subject.Names {
		value, _ := atv.Value.(string)
		switch {
		case atv.Type.Equal(oidSerialNumber):
			info.HolderNIF = stripIDPrefix(value)
		case atv.Type.Equal(oidOrganizationIdentifier):
			info.EntityNIF = stripIDPrefix(value)
		}
	}
	info.SealLikely = info.HolderNIF == "" && info.EntityNIF != ""
	return info
}

// CheckFor reports why this certificate cannot submit records for issuerNIF:
// it must be valid now and belong to the issuer itself (personal or seal
// certificate, SERIALNUMBER / organizationIdentifier) or to its legal
// representative (representative certificates carry the represented
// entity's NIF in organizationIdentifier). nil means it can be used.
func (info CertificateInfo) CheckFor(issuerNIF string, now time.Time) error {
	issuerNIF = NormalizeNIF(issuerNIF)
	switch {
	case now.Before(info.NotBefore):
		return fmt.Errorf("el certificado no es válido hasta el %s", info.NotBefore.Format(time.DateOnly))
	case now.After(info.NotAfter):
		return fmt.Errorf("el certificado caducó el %s", info.NotAfter.Format(time.DateOnly))
	case issuerNIF == "":
		return fmt.Errorf("falta el NIF del emisor")
	case issuerNIF != NormalizeNIF(info.HolderNIF) && issuerNIF != NormalizeNIF(info.EntityNIF):
		return fmt.Errorf("el certificado no es del emisor %s ni de su representante (titular %s, entidad %s)", issuerNIF, orDash(info.HolderNIF), orDash(info.EntityNIF))
	}
	return nil
}

// NormalizeNIF upper-cases and strips spaces, dashes and an "ES" VAT prefix.
func NormalizeNIF(nif string) string {
	nif = strings.ToUpper(strings.NewReplacer(" ", "", "-", "", ".", "").Replace(nif))
	if len(nif) == 11 && strings.HasPrefix(nif, "ES") {
		nif = nif[2:]
	}
	return nif
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// stripIDPrefix turns "IDCES-12345678Z" / "VATES-B12345678" into the bare NIF.
func stripIDPrefix(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.LastIndexByte(v, '-'); i >= 0 && i < len(v)-1 {
		return v[i+1:]
	}
	return v
}
