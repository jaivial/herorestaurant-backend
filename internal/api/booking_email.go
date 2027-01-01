package api

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// SMTP sending
// ---------------------------------------------------------------------------

// smtpSend is a package-level var so tests can swap it for a recorder without
// making a real network call. smtpSendReal is the production implementation.
var smtpSend = smtpSendReal

// emailAttachment is a file attached to an outgoing email.
type emailAttachment struct {
	Filename    string
	ContentType string
	Data        []byte
}

func smtpSendReal(ctx context.Context, host string, port int, username, password, fromName, fromAddr, to, subject, htmlBody, encryption string) error {
	return smtpSendRealAttach(ctx, host, port, username, password, fromName, fromAddr, to, subject, htmlBody, encryption, nil)
}

// smtpSendAttach is a package var so tests can swap it for a recorder.
var smtpSendAttach = smtpSendRealAttach

func smtpSendRealAttach(ctx context.Context, host string, port int, username, password, fromName, fromAddr, to, subject, htmlBody, encryption string, attachments []emailAttachment) error {
	if host == "" || username == "" || password == "" {
		return fmt.Errorf("SMTP no configurado")
	}
	if _, err := mail.ParseAddress(to); err != nil {
		return fmt.Errorf("email destino inválido: %s", to)
	}

	from := fromAddr
	if fromName != "" {
		from = fromName + " <" + fromAddr + ">"
	}

	msg := buildEmailMessage(from, to, subject, htmlBody, attachments)
	return smtpDeliver(ctx, host, port, username, password, fromAddr, to, encryption, msg)
}

// buildEmailMessage builds the raw RFC822 message. When attachments are present
// it produces a multipart/mixed message; otherwise a single text/html part.
func buildEmailMessage(from, to, subject, htmlBody string, attachments []emailAttachment) []byte {
	var buf bytes.Buffer
	buf.WriteString("From: " + from + "\r\n")
	buf.WriteString("To: " + to + "\r\n")
	buf.WriteString("Subject: " + mimeEncodeSubject(subject) + "\r\n")
	buf.WriteString("MIME-Version: 1.0\r\n")
	buf.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\r\n")

	if len(attachments) == 0 {
		writeQuotedPrintableHTML(&buf, htmlBody)
		return buf.Bytes()
	}

	boundary := "----=_bo_" + strconv.FormatInt(time.Now().UnixNano(), 36)
	buf.WriteString("Content-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n")
	buf.WriteString("\r\n")

	// HTML part
	buf.WriteString("--" + boundary + "\r\n")
	writeQuotedPrintableHTML(&buf, htmlBody)
	buf.WriteString("\r\n")

	// Attachment parts
	for _, att := range attachments {
		ct := att.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		filename := att.Filename
		if filename == "" {
			filename = "archivo"
		}
		buf.WriteString("--" + boundary + "\r\n")
		buf.WriteString("Content-Type: " + ct + "; name=\"" + filename + "\"\r\n")
		buf.WriteString("Content-Transfer-Encoding: base64\r\n")
		buf.WriteString("Content-Disposition: attachment; filename=\"" + filename + "\"\r\n")
		buf.WriteString("\r\n")
		b64 := base64.StdEncoding.EncodeToString(att.Data)
		for i := 0; i < len(b64); i += 76 {
			end := i + 76
			if end > len(b64) {
				end = len(b64)
			}
			buf.WriteString(b64[i:end] + "\r\n")
		}
	}
	buf.WriteString("--" + boundary + "--\r\n")
	return buf.Bytes()
}

// writeQuotedPrintableHTML writes an HTML part as quoted-printable so no line
// exceeds the SMTP 998-char limit: relays used to hard-wrap the long details
// line and break tags (the visible "< strong>Niños" row).
// Coordination id: festive_prereserva_notifications_v1
func writeQuotedPrintableHTML(buf *bytes.Buffer, htmlBody string) {
	buf.WriteString("Content-Type: text/html; charset=\"UTF-8\"\r\n")
	buf.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	buf.WriteString("\r\n")
	qp := quotedprintable.NewWriter(buf)
	_, _ = qp.Write([]byte(htmlBody))
	_ = qp.Close()
}

// smtpDeliver opens the SMTP connection (honoring encryption) and writes the
// pre-built raw message.
func smtpDeliver(ctx context.Context, host string, port int, username, password, fromAddr, to, encryption string, msg []byte) error {
	addr := host + ":" + strconv.Itoa(port)
	auth := smtp.PlainAuth("", username, password, host)
	tlsConfig := &tls.Config{ServerName: host}
	// Bounds a server that stops answering: a gift card send has to end before
	// its claim expires (giftcards.claimEnd) or another worker would repeat it.
	dialer := &net.Dialer{Deadline: time.Now().Add(3 * time.Minute)}

	var conn *smtp.Client
	var err error
	switch strings.ToLower(strings.TrimSpace(encryption)) {
	case "ssl":
		tconn, derr := tls.DialWithDialer(dialer, "tcp", addr, tlsConfig)
		if derr != nil {
			return fmt.Errorf("SMTP TLS Dial: %v", derr)
		}
		_ = tconn.SetDeadline(dialer.Deadline)
		conn, err = smtp.NewClient(tconn, host)
		if err != nil {
			tconn.Close()
			return fmt.Errorf("SMTP NewClient: %v", err)
		}
	default:
		nconn, derr := dialer.Dial("tcp", addr)
		if derr != nil {
			return fmt.Errorf("SMTP Dial: %v", derr)
		}
		_ = nconn.SetDeadline(dialer.Deadline)
		conn, err = smtp.NewClient(nconn, host)
		if err != nil {
			nconn.Close()
			return fmt.Errorf("SMTP Dial: %v", err)
		}
		if strings.ToLower(strings.TrimSpace(encryption)) != "none" {
			if err := conn.StartTLS(tlsConfig); err != nil {
				conn.Close()
				return fmt.Errorf("SMTP StartTLS: %v", err)
			}
		}
	}
	defer conn.Close()

	if err := conn.Auth(auth); err != nil {
		return fmt.Errorf("SMTP Auth: %v", err)
	}
	if err := conn.Mail(fromAddr); err != nil {
		return fmt.Errorf("SMTP Mail: %v", err)
	}
	if err := conn.Rcpt(to); err != nil {
		return fmt.Errorf("SMTP Rcpt: %v", err)
	}
	wc, err := conn.Data()
	if err != nil {
		return fmt.Errorf("SMTP Data: %v", err)
	}
	if _, err := wc.Write(msg); err != nil {
		return fmt.Errorf("SMTP Write: %v", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("SMTP Close: %v", err)
	}
	// Already accepted: a failed goodbye must not make the caller send it again.
	_ = conn.Quit()
	return nil
}

func mimeEncodeSubject(s string) string {
	// RFC 2047 encode for non-ASCII.
	if isASCII(s) {
		return s
	}
	return "=?UTF-8?B?" + base64Encode(s) + "?="
}

func isASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return false
		}
	}
	return true
}
func base64Encode(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

// ---------------------------------------------------------------------------
// Email HTML template builder
// ---------------------------------------------------------------------------

func buildBookingEmailHTML(brandName string, logoURL string, contactPhone string, contactEmail string, contactAddress string, booking map[string]any, bookingID int64, baseURL string, websiteURL ...string) string {
	customerName := anyToString(booking["customer_name"])
	resDate := anyToString(booking["reservation_date"])
	resTime := anyToString(booking["reservation_time"])
	partySize, _ := anyToInt(booking["party_size"])
	// Coordination id: guest_count_flags_v1 - a nil counter means the wizard
	// never asked it on this date; the row is omitted from the email.
	childrenRaw := booking["children"]
	highChairsRaw := booking["high_chairs"]
	babyStrollersRaw := booking["baby_strollers"]
	children, _ := anyToInt(childrenRaw)
	highChairs, highChairsErr := anyToInt(highChairsRaw)
	babyStrollers, babyStrollersErr := anyToInt(babyStrollersRaw)
	salonName := strings.TrimSpace(anyToString(booking["preferred_salon_name"]))
	tableNumber := anyToString(booking["table_number"])
	customerCountryCode := strings.TrimSpace(anyToString(booking["contact_phone_country_code"]))
	if customerCountryCode != "" && !strings.HasPrefix(customerCountryCode, "+") {
		customerCountryCode = "+" + customerCountryCode
	}
	customerPhone := strings.TrimSpace(customerCountryCode + " " + anyToString(booking["contact_phone"]))
	customerEmail := strings.TrimSpace(anyToString(booking["contact_email"]))
	commentary := strings.TrimSpace(anyToString(booking["commentary"]))
	specialMenu := toBool(booking["special_menu"])

	dateDisplay := resDate
	if t, err := time.Parse("2006-01-02", resDate); err == nil {
		dateDisplay = t.Format("02/01/2006")
	}
	timeDisplay := formatHHMM(resTime)

	// Build the dynamic contact block (only render non-empty fields).
	var contactItemsHTML string
	if contactPhone != "" {
		contactItemsHTML += `<li>Teléfono: <a href="tel:+` + digitsOnly(contactPhone) + `" style="color:#097969;text-decoration:none;">` + htmlEscape(contactPhone) + `</a></li>`
	}
	if contactEmail != "" {
		contactItemsHTML += `<li>Email: <a href="mailto:` + htmlEscape(contactEmail) + `" style="color:#097969;text-decoration:none;">` + htmlEscape(contactEmail) + `</a></li>`
	}
	if contactAddress != "" {
		contactItemsHTML += `<li>Dirección: ` + htmlEscape(contactAddress) + `</li>`
	}
	contactBlockHTML := ""
	if contactItemsHTML != "" {
		contactBlockHTML = `<p style="margin-bottom:20px;">Si necesita modificar o cancelar su reserva, por favor contáctenos:</p>
<ul style="margin-bottom:30px;padding-left:20px;">
` + contactItemsHTML + `
</ul>`
	}

	base := strings.TrimRight(baseURL, "/")
	if len(websiteURL) > 0 {
		if normalizedWebsite, normalizeErr := normalizeRestaurantWebsiteURL(websiteURL[0]); normalizeErr == nil && normalizedWebsite != "" {
			base = normalizedWebsite
		}
	}

	// Build the menu/arroz row.
	menuArrozHTML := ""
	if specialMenu {
		menuTitle := "Menú de Grupo"
		if titles := parseJSONStringArray(anyToString(booking["arroz_type"])); len(titles) > 0 && strings.TrimSpace(titles[0]) != "" {
			menuTitle = strings.TrimSpace(titles[0])
		}
		menuArrozHTML += tableRow("Menú", htmlEscape(menuTitle))
		rows := parsePrincipalesJSON(strings.TrimSpace(anyToString(booking["principales_json"])))
		if len(rows) > 0 {
			listHTML := "<ul style=\"margin:5px 0 0 0;padding-left:20px;\">"
			for _, row := range rows {
				listHTML += "<li>" + htmlEscape(fmt.Sprintf("%s · %d raciones", row.Name, row.Servings)) + "</li>"
			}
			menuArrozHTML += tableRow("Principales", listHTML+"</ul>")
		} else if commentary != "" {
			menuArrozHTML += tableRow("Principales", htmlEscape(commentary))
		}
		commentary = ""
	} else if !hideArrozForSpecialBooking(booking) {
		arrozText := formatArrozEmail(booking)
		menuArrozHTML = tableRow("Arroz", htmlEscape(arrozText))
	}

	if children < 0 || children > partySize {
		children = 0
	}
	detailsHTML := tableRow("Fecha", htmlEscape(dateDisplay)) +
		tableRow("Hora", htmlEscape(timeDisplay)) +
		tableRow("Comensales", strconv.Itoa(partySize))
	// Coordination id: guest_count_flags_v1 - nil children = adults were not
	// asked on this date, so the Adultos/Niños split is omitted entirely.
	if childrenRaw != nil {
		detailsHTML += tableRow("Adultos", strconv.Itoa(partySize-children)) +
			tableRow("Niños", strconv.Itoa(children))
	}
	detailsHTML += tableRow("Nombre", htmlEscape(customerName))
	if customerPhone != "" {
		detailsHTML += tableRow("Teléfono", htmlEscape(customerPhone))
	}
	if customerEmail != "" {
		detailsHTML += tableRow("Email", htmlEscape(customerEmail))
	}
	if floorNumber, ok := bookedFloorNumber(booking); ok {
		detailsHTML += tableRow("Planta", fmt.Sprintf("Planta %d", floorNumber))
	}
	if salonName != "" {
		detailsHTML += tableRow("Salón", htmlEscape(salonName))
	}
	if tableNumber != "" {
		detailsHTML += tableRow("Mesa", htmlEscape(tableNumber))
	}
	detailsHTML += menuArrozHTML
	// Coordination id: booking_extras_v1 - only rendered when at least one
	// extra is selected.
	if extras := bookingExtrasFromMap(booking); len(extras) > 0 {
		extrasHTML := "<ul style=\"margin:5px 0 0 0;padding-left:20px;\">"
		for _, extra := range extras {
			extrasHTML += "<li>" + htmlEscape(extra) + "</li>"
		}
		extrasHTML += "</ul>"
		detailsHTML += tableRow("Extras", extrasHTML)
	}
	if highChairsRaw != nil && highChairsErr == nil && highChairs > 0 {
		detailsHTML += tableRow("Tronas", strconv.Itoa(highChairs))
	}
	if babyStrollersRaw != nil && babyStrollersErr == nil && babyStrollers > 0 {
		detailsHTML += tableRow("Carritos", strconv.Itoa(babyStrollers))
	}
	if commentary != "" {
		detailsHTML += tableRow("Observaciones", htmlEscape(commentary))
	}

	// Coordination id: festive_prereserva_notifications_v1 - prereserva title
	// and the centered special-date summary (menus, principales, adelanto, QR).
	title := bookingConfirmationTitle(booking)
	specialBlockHTML := renderSpecialBookingEmailBlock(booking)

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="es">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>%s - %s</title>
</head>
<body style="margin:0;padding:0;font-family:Arial,sans-serif;line-height:1.6;background-color:#f4f4f4;">
<table role="presentation" width="100%%" cellspacing="0" cellpadding="0" style="max-width:600px;margin:0 auto;background-color:#ffffff;border-radius:8px;overflow:hidden;box-shadow:0 2px 4px rgba(0,0,0,0.1);">
<tr>
<td style="padding:30px 20px;text-align:center;background-color:#097969;">
<img src="%s" alt="%s" style="max-width:200px;height:auto;">
</td>
</tr>
<tr>
<td style="padding:30px 20px;">
<h1 style="color:#097969;margin-bottom:20px;text-align:center;">%s</h1>
<p style="margin-bottom:20px;">Estimado/a <strong>%s</strong>,</p>
<p style="margin-bottom:20px;">Gracias por elegir %s. Le confirmamos que su reserva ha sido registrada con éxito con los siguientes detalles:</p>
<table role="presentation" style="width:100%%;margin-bottom:30px;border-collapse:collapse;">
%s
</table>
%s`+contactBlockHTML+`
<div style="background-color:#f8f9fa;border-radius:8px;padding:20px;margin-bottom:30px;border:1px solid #e9ecef;text-align:center;">
<p style="margin:0 0 15px 0;font-size:14px;color:#666;line-height:1.6;">Al hacer esta reserva, usted ha confirmado y aceptado las condiciones de reserva y políticas del restaurante.</p>
<a href="%s/booking-policies" style="display:inline-block;padding:10px 25px;background-color:#097969;color:white;text-decoration:none;border-radius:5px;font-weight:bold;font-size:14px;">CONDICIONES</a>
</div>
<p style="margin-bottom:20px;">¡Esperamos darle la bienvenida pronto!</p>
<hr style="border:none;border-top:1px solid #eee;margin:30px 0;">
<div style="text-align:center;margin-bottom:30px;">
<p style="margin-bottom:15px;">Si desea cancelar su reserva puede hacerlo haciendo click aquí:</p>
<a href="%s/cancel?id=%d" style="display:inline-block;padding:10px 20px;background-color:#dc3545;color:white;text-decoration:none;border-radius:5px;font-weight:bold;">CANCELAR</a>
</div>
<p style="font-size:12px;color:#666;text-align:center;">Este es un email automático, por favor no responda a este mensaje.<br>&copy; 2024 %s. Todos los derechos reservados.</p>
</td>
</tr>
</table>
</body>
</html>`,
		title,
		htmlEscape(brandName),
		htmlEscape(logoURL),
		htmlEscape(brandName),
		title,
		htmlEscape(customerName),
		htmlEscape(brandName),
		detailsHTML,
		specialBlockHTML,
		base,
		base,
		bookingID,
		htmlEscape(brandName),
	)
}

func tableRow(label, value string) string {
	return fmt.Sprintf("\n"+`<tr><td style="padding:10px;background-color:#f8f8f8;border-bottom:1px solid #eee;"><strong>%s</strong></td><td style="padding:10px;border-bottom:1px solid #eee;">%s</td></tr>`, label, value)
}

func htmlEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	return s
}

type principalesJSONRow struct {
	Name     string `json:"name"`
	Servings int    `json:"servings"`
}

func parsePrincipalesJSON(raw string) []principalesJSONRow {
	var rows []principalesJSONRow
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return nil
	}
	filtered := make([]principalesJSONRow, 0, len(rows))
	for _, row := range rows {
		if row.Name != "" && row.Servings > 0 {
			filtered = append(filtered, row)
		}
	}
	return filtered
}

func formatArrozEmail(booking map[string]any) string {
	toggleArroz := strings.TrimSpace(anyToString(booking["toggleArroz"]))
	if toggleArroz != "true" {
		return "No arroz"
	}
	types := parseJSONStringArray(anyToString(booking["arroz_type"]))
	servs := parseJSONIntArray(anyToString(booking["arroz_servings"]))
	if len(types) == 0 || len(servs) == 0 {
		return "No arroz"
	}
	parts := make([]string, 0, len(types))
	n := min(len(types), len(servs))
	for i := 0; i < n; i++ {
		t := strings.TrimSpace(types[i])
		s := servs[i]
		if t == "" || s <= 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s x %d", t, s))
	}
	if len(parts) == 0 {
		return "No arroz"
	}
	return strings.Join(parts, ", ")
}

// ---------------------------------------------------------------------------
// High-level: send confirmation emails for a booking
// ---------------------------------------------------------------------------

// resolveSMTPConfigForRestaurant loads the per-restaurant email provider config
// from email_provider_config (reusing the backoffice loader).
func resolveSMTPConfigForRestaurant(ctx context.Context, s *Server, restaurantID int) (boEmailProviderConfig, error) {
	return s.loadEmailProviderConfig(ctx, restaurantID)
}

// sendViaConfig sends one HTML email using the provider settings from the DB.
func sendViaConfig(ctx context.Context, cfg boEmailProviderConfig, fromName, fromAddr, to, subject, htmlBody string) error {
	return sendViaConfigWithAttachments(ctx, cfg, fromName, fromAddr, to, subject, htmlBody, nil)
}

// sendViaConfigWithAttachments sends via the restaurant's provider (SMTP or
// Gmail) with optional file attachments.
func sendViaConfigWithAttachments(ctx context.Context, cfg boEmailProviderConfig, fromName, fromAddr, to, subject, htmlBody string, attachments []emailAttachment) error {
	switch strings.ToLower(strings.TrimSpace(cfg.Provider)) {
	case "gmail":
		return smtpSendAttach(ctx, "smtp.gmail.com", 587, cfg.GmailFromEmail, cfg.GmailAppPassword, fromName, fromAddr, to, subject, htmlBody, "tls", attachments)
	default: // "smtp"
		port := cfg.SMTPPort
		if port <= 0 {
			port = 587
		}
		enc := cfg.SMTEncryption
		if enc == "" {
			enc = "tls"
		}
		return smtpSendAttach(ctx, cfg.SMTPHost, port, cfg.SMTPUsername, cfg.SMTPPassword, fromName, fromAddr, to, subject, htmlBody, enc, attachments)
	}
}

func sendBookingConfirmationEmails(ctx context.Context, s *Server, restaurantID int, booking map[string]any, bookingID int64) (customerSent bool, restaurantSent bool, err error) {
	cfg, cfgErr := resolveSMTPConfigForRestaurant(ctx, s, restaurantID)
	if cfgErr != nil {
		return false, false, fmt.Errorf("cargando config de email: %w", cfgErr)
	}
	if cfg.ID == 0 || !cfg.IsActive {
		return false, false, fmt.Errorf("email provider not configured for restaurant %d", restaurantID)
	}

	branding, _ := s.loadRestaurantBranding(ctx, restaurantID)
	fromName := branding.EmailFromName
	if fromName == "" {
		fromName = branding.BrandName
	}
	if fromName == "" {
		fromName = "Restaurante"
	}

	fromAddr := branding.EmailFromAddress
	if fromAddr == "" {
		if strings.EqualFold(strings.TrimSpace(cfg.Provider), "gmail") {
			fromAddr = cfg.GmailFromEmail
		} else {
			fromAddr = cfg.SMTPFromEmail
		}
	}
	if fromAddr == "" {
		return false, false, fmt.Errorf("email provider not configured for restaurant %d (falta email de origen)", restaurantID)
	}

	baseURL := publicBaseURLFromContext(ctx, s, restaurantID)
	logoURL := branding.LogoURL
	if logoURL == "" {
		logoURL = baseURL + "/media/logos/logo-negro.png"
	}

	brandName := branding.BrandName
	if brandName == "" {
		brandName = "Restaurante"
	}

	info, _ := s.loadRestaurantInfo(ctx, restaurantID)

	subject := bookingConfirmationTitle(booking) + " - " + brandName
	html := buildBookingEmailHTML(brandName, logoURL, info.Telefono, info.Email, info.Direccion, booking, bookingID, baseURL, info.Website)

	// Coordination id: stripe_prereserva_adelanto_v1 - a paid prereserva
	// carries its payment receipt; it goes attached to both emails.
	var attachments []emailAttachment
	if receipt, ok := booking[bookingReceiptKey].(*bookingReceipt); ok && receipt != nil && len(receipt.PDF) > 0 {
		attachments = []emailAttachment{receipt.emailAttachment()}
		subject = "Prereserva confirmada y pago recibido - " + brandName
	}

	// Coordination id: booking_documents_v1 - "Enviar copia al cliente": the
	// booking's documents travel as email attachments, after the receipt so a
	// receipt, when present, stays first in the guest's mail client.
	if docs, ok := booking[bookingDocumentsKey].([]bookingDocumentFile); ok {
		for _, doc := range docs {
			attachments = append(attachments, doc.emailAttachment())
		}
	}

	// Coordination id: festive_prereserva_notifications_v1 - the restaurant
	// copy goes to the restaurant email (Ajustes) and the sending mailbox; the
	// customer always gets its own copy. Duplicates are sent once.
	customerEmail := strings.TrimSpace(anyToString(booking["contact_email"]))
	restaurantRecipients := uniqueEmails(info.Email, fromAddr)
	sent := map[string]bool{}
	if customerEmail != "" {
		sent[strings.ToLower(customerEmail)] = true
		if e := sendViaConfigWithAttachments(ctx, cfg, fromName, fromAddr, customerEmail, subject, html, attachments); e != nil {
			log.Printf("[festive_prereserva_notifications_v1] customer email failed %s booking=%d: %v", customerEmail, bookingID, e)
		} else {
			customerSent = true
			log.Printf("[festive_prereserva_notifications_v1] customer email sent %s booking=%d", customerEmail, bookingID)
		}
	}

	lastErr := fmt.Errorf("sin email de restaurante válido")
	for _, to := range restaurantRecipients {
		if sent[strings.ToLower(to)] {
			restaurantSent = restaurantSent || customerSent
			continue
		}
		sent[strings.ToLower(to)] = true
		if e := sendViaConfigWithAttachments(ctx, cfg, fromName, fromAddr, to, subject, html, attachments); e != nil {
			log.Printf("[festive_prereserva_notifications_v1] restaurant email failed %s booking=%d: %v", to, bookingID, e)
			lastErr = e
			continue
		}
		restaurantSent = true
		log.Printf("[festive_prereserva_notifications_v1] restaurant email sent %s booking=%d", to, bookingID)
	}
	if !restaurantSent {
		return customerSent, false, fmt.Errorf("error enviando email al restaurante: %v", lastErr)
	}

	return customerSent, restaurantSent, nil
}

// uniqueEmails keeps valid, non-empty addresses once, in order.
func uniqueEmails(addrs ...string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		a = strings.TrimSpace(a)
		if a == "" || seen[strings.ToLower(a)] {
			continue
		}
		if _, err := mail.ParseAddress(a); err != nil {
			continue
		}
		seen[strings.ToLower(a)] = true
		out = append(out, a)
	}
	return out
}
