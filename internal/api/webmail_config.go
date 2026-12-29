package api

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/vault"
	"preactvillacarmen/internal/webmail"
)

// Coordination id: webmail_provider_v1. Probing and saving use the same draft
// rules. A probe never persists the draft or upgrades a legacy plaintext row.
func emailProviderAdmin(a boAuth) bool {
	role := normalizeBORole(a.Role)
	return a.ActiveRestaurantID > 0 && !a.User.MustChangePass && (role == "admin" || role == "root")
}

// Bind each credential to its tenant, purpose and every endpoint allowed to
// receive it. Use these same bindings to decide whether blank means "retain".
func (c boEmailProviderConfig) credentialTargets() [3]string {
	smtp := fmt.Sprintf("smtp:%q:%d:%q:%q", c.SMTPHost, c.SMTPPort, c.SMTEncryption, c.SMTPUsername)
	imap := fmt.Sprintf("imap:%q:%d:%q", c.IMAPHost, c.IMAPPort, c.IMAPUsername)
	if c.IMAPUseSMTP {
		smtp += fmt.Sprintf(":shared:%q:%d", c.IMAPHost, c.IMAPPort)
	}
	return [3]string{smtp, imap, "gmail:" + c.GmailFromEmail}
}

func (s *Server) emailProviderSecrets(restaurantID int, c boEmailProviderConfig, encrypt bool) (boEmailProviderConfig, error) {
	targets := c.credentialTargets()
	for i, secret := range []*string{&c.SMTPPassword, &c.IMAPPassword, &c.GmailAppPassword} {
		if *secret == "" {
			continue
		}
		aad := fmt.Sprintf("restaurant:%d:email:%s", restaurantID, targets[i])
		var err error
		if encrypt {
			*secret, err = vault.EncryptBound(s.cfg.VaultKey, aad, *secret)
		} else if strings.HasPrefix(*secret, "v2:") {
			*secret, err = vault.DecryptBound(s.cfg.VaultKey, aad, *secret)
		}
		if err != nil {
			return boEmailProviderConfig{}, errors.New("email provider: vault unavailable")
		}
	}
	return c, nil
}

// Only these legacy SMTP endpoints establish a trusted IMAP counterpart.
func defaultIMAPHost(smtpHost string) string {
	switch smtpHost {
	case "smtp.titan.email":
		return "imap.titan.email"
	case "smtp.gmail.com":
		return "imap.gmail.com"
	default:
		return ""
	}
}

func (c boEmailProviderConfig) mailbox() (webmail.Config, error) {
	var m webmail.Config
	if c.Provider == "gmail" {
		m = webmail.Config{Host: "imap.gmail.com", Port: 993, User: c.GmailFromEmail, Password: c.GmailAppPassword,
			SMTPHost: "smtp.gmail.com", SMTPPort: 587, SMTPUser: c.GmailFromEmail, SMTPPassword: c.GmailAppPassword,
			From: c.GmailFromEmail, Encryption: "tls"}
	} else if c.Provider == "smtp" {
		m = webmail.Config{Host: c.IMAPHost, Port: c.IMAPPort, User: c.IMAPUsername, Password: c.IMAPPassword,
			SMTPHost: c.SMTPHost, SMTPPort: c.SMTPPort, SMTPUser: c.SMTPUsername, SMTPPassword: c.SMTPPassword,
			From: c.SMTPFromEmail, Encryption: c.SMTEncryption}
		if c.IMAPUseSMTP {
			m.User, m.Password = m.SMTPUser, m.SMTPPassword
		}
	}
	addr, err := mail.ParseAddress(m.From)
	if err != nil || addr.Address != m.From || len(m.From) > 255 || strings.IndexFunc(m.From, unicode.IsControl) >= 0 {
		return webmail.Config{}, errors.New("Introduce una dirección de correo válida.")
	}
	for _, host := range []string{m.Host, m.SMTPHost} {
		if len(host) > 253 || !strings.Contains(host, ".") || strings.Trim(host, "abcdefghijklmnopqrstuvwxyz0123456789.-") != "" {
			return webmail.Config{}, errors.New("Revisa los nombres de los servidores SMTP e IMAP.")
		}
	}
	if m.Port < 1 || m.Port > 65535 || m.SMTPPort < 1 || m.SMTPPort > 65535 || (m.Encryption != "ssl" && m.Encryption != "tls") {
		return webmail.Config{}, errors.New("Revisa los puertos y la seguridad de los servidores.")
	}
	for _, field := range []string{m.User, m.SMTPUser, m.Password, m.SMTPPassword} {
		if strings.TrimSpace(field) == "" || len(field) > 4096 || strings.IndexFunc(field, unicode.IsControl) >= 0 {
			return webmail.Config{}, errors.New("Revisa el usuario y la contraseña de cada servidor.")
		}
	}
	if len(m.User) > 255 || len(m.SMTPUser) > 255 {
		return webmail.Config{}, errors.New("El nombre de usuario es demasiado largo.")
	}
	return m, nil
}

func (s *Server) webmailConfig(ctx context.Context, restaurantID int) (webmail.Config, error) {
	c, err := s.loadEmailProviderConfig(ctx, restaurantID)
	if err != nil || !c.IsActive {
		return webmail.Config{}, errors.New("email provider: no active account")
	}
	return c.mailbox()
}

func (req boEmailProviderSetRequest) apply(c boEmailProviderConfig) (boEmailProviderConfig, error) {
	before := c.credentialTargets()
	set := func(dst *string, src *string) {
		if src != nil {
			*dst = strings.TrimSpace(*src)
		}
	}
	set(&c.Provider, req.Provider)
	c.Provider = mysqlLowerEnumArg(c.Provider)
	if req.IsActive != nil {
		c.IsActive = *req.IsActive
	}
	switch c.Provider {
	case "gmail":
		set(&c.GmailFromEmail, req.GmailFromEmail)
		if req.GmailAppPassword != nil && strings.TrimSpace(*req.GmailAppPassword) != "" {
			c.GmailAppPassword = strings.ReplaceAll(strings.TrimSpace(*req.GmailAppPassword), " ", "")
			if len(c.GmailAppPassword) != 16 {
				return c, errors.New("La contraseña de aplicación de Google debe tener 16 caracteres.")
			}
		} else if before[2] != c.credentialTargets()[2] {
			return c, errors.New("Vuelve a introducir la contraseña de aplicación para esta cuenta.")
		}
	case "smtp":
		// Removing a shared IMAP destination does not send the SMTP password
		// anywhere new. Adding a destination always requires re-entry.
		if req.IMAPUseSMTP != nil && !*req.IMAPUseSMTP {
			c.IMAPUseSMTP = false
			before = c.credentialTargets()
		}
		oldHost := c.SMTPHost
		set(&c.SMTPHost, req.SMTPHost)
		set(&c.SMTPUsername, req.SMTPUsername)
		set(&c.SMTPFromEmail, req.SMTPFromEmail)
		set(&c.SMTEncryption, req.SMTEncryption)
		set(&c.IMAPHost, req.IMAPHost)
		c.SMTPHost, c.IMAPHost = strings.ToLower(c.SMTPHost), strings.ToLower(c.IMAPHost)
		c.SMTEncryption = mysqlLowerEnumArg(c.SMTEncryption)
		if req.SMTPPort != nil {
			c.SMTPPort = *req.SMTPPort
		}
		if req.IMAPPort != nil {
			c.IMAPPort = *req.IMAPPort
		}
		if req.IMAPUseSMTP != nil {
			c.IMAPUseSMTP = *req.IMAPUseSMTP
		}
		if c.IMAPUseSMTP {
			if oldHost != c.SMTPHost && req.IMAPHost == nil {
				c.IMAPHost = defaultIMAPHost(c.SMTPHost)
			}
			c.IMAPUsername, c.IMAPPassword = "", ""
		} else {
			set(&c.IMAPUsername, req.IMAPUsername)
			if req.IMAPPassword != nil && strings.TrimSpace(*req.IMAPPassword) != "" {
				c.IMAPPassword = *req.IMAPPassword
			} else if before[1] != c.credentialTargets()[1] {
				return c, errors.New("Vuelve a introducir la contraseña IMAP al cambiar el servidor o usuario.")
			}
		}
		if req.SMTPPassword != nil && strings.TrimSpace(*req.SMTPPassword) != "" {
			c.SMTPPassword = *req.SMTPPassword
		} else if before[0] != c.credentialTargets()[0] {
			return c, errors.New("Vuelve a introducir la contraseña SMTP al cambiar el servidor, usuario o uso compartido.")
		}
	default:
		return c, errors.New("Proveedor de correo no válido.")
	}
	return c, nil
}

func (s *Server) emailProviderDraft(w http.ResponseWriter, r *http.Request) (int, boEmailProviderConfig, bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Coordination-Id", "webmail_provider_v1")
	fail := func(code int, msg string) (int, boEmailProviderConfig, bool) {
		httpx.WriteError(w, code, msg)
		return 0, boEmailProviderConfig{}, false
	}
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		return fail(http.StatusUnauthorized, "Inicia sesión para continuar.")
	}
	if !emailProviderAdmin(a) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return fail(http.StatusForbidden, "No tienes permiso para configurar el correo.")
	}
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/json" {
		return fail(http.StatusUnsupportedMediaType, "Se requiere JSON.")
	}
	r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
	var req boEmailProviderSetRequest
	if readJSONBody(r, &req) != nil {
		return fail(http.StatusBadRequest, "Datos de correo no válidos.")
	}
	if req.RestaurantID == nil || *req.RestaurantID != a.ActiveRestaurantID {
		return fail(http.StatusConflict, "El restaurante ha cambiado. Recarga la página.")
	}
	c, err := s.loadEmailProviderConfig(r.Context(), a.ActiveRestaurantID)
	if err != nil {
		return fail(http.StatusInternalServerError, "No se pudo cargar la configuración de correo.")
	}
	if req.ID != nil && *req.ID != c.ID {
		return fail(http.StatusConflict, "La cuenta ha cambiado. Recarga la página.")
	}
	c, err = req.apply(c)
	if err != nil {
		return fail(http.StatusBadRequest, err.Error())
	}
	return a.ActiveRestaurantID, c, true
}

func (s *Server) handleWebmailCheck(w http.ResponseWriter, r *http.Request) {
	_, draft, ok := s.emailProviderDraft(w, r)
	if !ok {
		return
	}
	m, err := draft.mailbox()
	if err != nil {
		httpx.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if incoming, outgoing := webmail.Check(ctx, m); incoming != nil || outgoing != nil {
		explain := func(protocol string, err error) string {
			if err == nil {
				return protocol + ": conexión verificada."
			}
			if errors.Is(err, webmail.ErrIMAPLogin) || errors.Is(err, webmail.ErrSMTPLogin) {
				return protocol + ": acceso rechazado. Revisa las credenciales y los permisos del proveedor."
			}
			return protocol + ": revisa el servidor, el puerto y TLS."
		}
		httpx.WriteError(w, http.StatusBadGateway, explain("SMTP", outgoing)+" "+explain("IMAP", incoming))
		return
	}
	w.Header().Set("X-Checkpoint", "mail_connection_verified")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}
