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

// stripIDPrefix turns "IDCES-12345678Z" / "VATES-B12345678" into the bare NIF.
func stripIDPrefix(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.LastIndexByte(v, '-'); i >= 0 && i < len(v)-1 {
		return v[i+1:]
	}
	return v
}
