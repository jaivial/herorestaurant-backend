package verifactu

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Client sends records to the configured AEAT endpoint over mutual TLS.
type Client struct {
	cfg  Config
	http *http.Client
	Cert CertificateInfo
}

// NewClient validates the config and loads the certificate from
// cfg.CertP12Path (single-issuer mode configured by environment).
func NewClient(cfg Config) (*Client, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cert, info, err := LoadClientCertificate(cfg.CertP12Path, cfg.CertPassword)
	if err != nil {
		return nil, err
	}
	return NewClientWithCertificate(cfg, cert, info)
}

// NewClientWithCertificate builds a client for a certificate already in
// memory (a tenant's uploaded certificate or the collaborator's one). Only
// the record fields of cfg are validated; CertP12Path is ignored.
func NewClientWithCertificate(cfg Config, cert tls.Certificate, info CertificateInfo) (*Client, error) {
	if err := cfg.ValidateRecordFields(); err != nil {
		return nil, err
	}
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			// Always present the certificate: Go's default selection skips it
			// when the issuer is not in the server's CA hint list, and the AEAT
			// then answers with a 403 HTML page instead of a SOAP fault.
			GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil },
			MinVersion:           tls.VersionTLS12,
			// AEAT asks for the certificate during renegotiation on some hosts.
			Renegotiation: tls.RenegotiateOnceAsClient,
		},
		Proxy: http.ProxyFromEnvironment,
	}
	return &Client{cfg: cfg, http: &http.Client{Transport: transport, Timeout: cfg.Timeout}, Cert: info}, nil
}

// Config returns the client configuration (password included: do not log it).
func (c *Client) Config() Config { return c.cfg }

// SendAlta submits the records and returns the parsed AEAT answer. A SOAP
// fault is returned as a Response with FaultCode set and a non-nil error.
func (c *Client) SendAlta(ctx context.Context, records []AltaRecord) (Response, []byte, error) {
	envelope := BuildRegFactuEnvelope(c.cfg.Taxpayer, c.cfg.System, records)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.EndpointURL, bytes.NewReader(envelope))
	if err != nil {
		return Response{}, nil, err
	}
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", "")
	res, err := c.http.Do(req)
	if err != nil {
		return Response{}, nil, fmt.Errorf("verifactu: POST %s: %w", c.cfg.EndpointURL, err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return Response{}, nil, err
	}
	parsed, perr := ParseResponse(body)
	if perr != nil {
		if strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "html") || bytes.Contains(body, []byte("<html")) {
			return parsed, body, fmt.Errorf("verifactu: HTTP %d, AEAT answered with an HTML page (%s); usually the certificate was not accepted or the endpoint is wrong", res.StatusCode, htmlTitle(body))
		}
		return parsed, body, fmt.Errorf("verifactu: HTTP %d, unparseable answer: %w", res.StatusCode, perr)
	}
	if parsed.FaultCode != "" || parsed.FaultMessage != "" {
		return parsed, body, fmt.Errorf("verifactu: SOAP fault %s: %s", parsed.FaultCode, parsed.FaultMessage)
	}
	if res.StatusCode != http.StatusOK {
		return parsed, body, fmt.Errorf("verifactu: HTTP %d", res.StatusCode)
	}
	return parsed, body, nil
}

// htmlTitle extracts <title> from an HTML error page for a readable error.
func htmlTitle(body []byte) string {
	s := string(body)
	start := strings.Index(strings.ToLower(s), "<title>")
	if start < 0 {
		return "no title"
	}
	s = s[start+len("<title>"):]
	if end := strings.Index(strings.ToLower(s), "</title>"); end >= 0 {
		s = s[:end]
	}
	return strings.TrimSpace(s)
}
