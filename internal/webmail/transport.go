package webmail

import (
	"context"
	"crypto/tls"
	"io"
	"mime"
	"net"
	"net/netip"
	"net/smtp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
)

const timeout = 45 * time.Second

func validLine(s string, max int) bool {
	return len(s) <= max && utf8.ValidString(s) && strings.IndexFunc(s, unicode.IsControl) < 0
}

// IsGlobalUnicast alone also permits special-use and documentation networks.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

// Dialer calls ControlContext with the actual numeric destination immediately
// before each connect, including every dual-stack retry. No second DNS lookup.
func publicOnly(_ context.Context, _, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	ip := ap.Addr().Unmap()
	if err != nil || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() ||
		(ip.Is6() && ip.As16()[0]&0xe0 != 0x20) { // exclude translation/local prefixes outside 2000::/3
		return errInvalid
	}
	for _, block := range reserved {
		if block.Contains(ip) {
			return errInvalid
		}
	}
	return nil
}

type boundedConn struct {
	net.Conn
	reader io.LimitedReader
}

func (c *boundedConn) Read(p []byte) (int, error) {
	if c.reader.N == 0 {
		return 0, errLimit
	}
	return c.reader.Read(p)
}

func dial(ctx context.Context, host string, port int, implicit bool, budget int64) (net.Conn, error) {
	if host == "" || !validLine(host, 253) || strings.ContainsAny(host, " /\\@%[]") || port < 1 || port > 65535 {
		return nil, errInvalid
	}
	d := net.Dialer{Timeout: 10 * time.Second, ControlContext: publicOnly}
	raw, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	// The IMAP library manages its own deadlines. Close the underlying socket
	// on cancellation even if a command has just reset its read deadline.
	context.AfterFunc(ctx, func() { raw.Close() })
	conn := &boundedConn{Conn: raw, reader: io.LimitedReader{R: raw, N: budget}}
	if !implicit {
		return conn, nil
	}
	secure := tls.Client(conn, tlsConfig(host))
	if err := secure.HandshakeContext(ctx); err != nil {
		raw.Close()
		return nil, err
	}
	return secure, nil
}

func tlsConfig(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

// DialIMAP also serves the read-only campaign bounce parser. Reuse the
// exact configured endpoint, TLS verification and destination guard.
func DialIMAP(ctx context.Context, c Config, budget int64) (net.Conn, error) {
	return dial(ctx, c.Host, c.Port, true, budget)
}

func openIMAP(ctx context.Context, c Config, budget int64) (*imapclient.Client, error) {
	if c.User == "" || c.Password == "" || !validLine(c.User, 512) || !validLine(c.Password, 4096) {
		return nil, errInvalid
	}
	conn, err := DialIMAP(ctx, c, budget)
	if err != nil {
		return nil, err
	}
	client := imapclient.New(conn, &imapclient.Options{WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader}})
	if err := client.WaitGreeting(); err != nil {
		client.Close()
		return nil, err
	}
	if err := client.Login(c.User, c.Password).Wait(); err != nil {
		client.Close()
		return nil, ErrIMAPLogin
	}
	return client, nil
}

func openSMTP(ctx context.Context, c Config) (*smtp.Client, error) {
	if (c.Encryption != "ssl" && c.Encryption != "tls") || c.SMTPUser == "" || c.SMTPPassword == "" ||
		!validLine(c.SMTPUser, 512) || !validLine(c.SMTPPassword, 4096) {
		return nil, errInvalid
	}
	conn, err := dial(ctx, c.SMTPHost, c.SMTPPort, c.Encryption == "ssl", 1<<20)
	if err != nil {
		return nil, err
	}
	client, err := smtp.NewClient(conn, c.SMTPHost)
	if err != nil {
		conn.Close()
		return nil, err
	}
	if c.Encryption == "tls" {
		if err := client.StartTLS(tlsConfig(c.SMTPHost)); err != nil {
			client.Close()
			return nil, err
		}
	}
	if err := client.Auth(smtp.PlainAuth("", c.SMTPUser, c.SMTPPassword, c.SMTPHost)); err != nil {
		client.Close()
		return nil, ErrSMTPLogin
	}
	return client, nil
}

// Check authenticates both protocols without selecting a folder or submitting mail.
func Check(ctx context.Context, c Config) (imapErr, smtpErr error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, imapErr := openIMAP(ctx, c, 1<<20)
	if imapErr == nil {
		client.Close()
	}
	sender, smtpErr := openSMTP(ctx, c)
	if smtpErr == nil {
		sender.Close()
	}
	return imapErr, smtpErr
}
