package webmail

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/textproto"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-message/mail"
)

// Deliver saves drafts only via IMAP, otherwise submits via SMTP once and
// saves a sent copy when necessary. UID and UIDVALIDITY may be zero when
// Gmail files its own sent mail or the IMAP server omits APPENDUID.
func Deliver(ctx context.Context, c Config, m Outgoing, draft bool) (uint32, uint32, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	letter, err := compose(c.From, m, draft)
	if err != nil {
		return 0, 0, err
	}
	if !draft {
		if err := submit(ctx, c, letter); err != nil {
			return 0, 0, err
		}
		if gmail(c.SMTPHost, "smtp") && gmail(c.Host, "imap") && strings.EqualFold(c.User, c.SMTPUser) {
			return 0, 0, nil
		}
	}
	uid, validity, err := saveCopy(ctx, c, letter, draft)
	if err != nil && !draft {
		return 0, 0, fmt.Errorf("%w: %w", ErrSentCopy, err)
	}
	return uid, validity, err
}

func gmail(host, protocol string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == protocol+".gmail.com" || host == protocol+".googlemail.com"
}

type letter struct {
	from, id   string
	recipients []string
	bcc        []byte // IMAP only, never transmitted in SMTP DATA
	data       bytes.Buffer
}

func submit(ctx context.Context, c Config, l *letter) error {
	client, err := openSMTP(ctx, c)
	if err != nil {
		return err
	}
	defer client.Close()
	if err := client.Mail(l.from); err != nil {
		return err
	}
	for _, recipient := range l.recipients {
		if err := client.Rcpt(recipient); err != nil {
			return err
		}
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	// Never close the dot-writer after a failed write: that would commit a
	// truncated message. Only an explicit 4xx/5xx rejects a completed DATA.
	if _, err := w.Write(l.data.Bytes()); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		var reply *textproto.Error
		if errors.As(err, &reply) && reply.Code >= 400 && reply.Code <= 599 {
			return err
		}
		return fmt.Errorf("%w: %w", ErrUncertain, err)
	}
	return nil
}

func saveCopy(ctx context.Context, c Config, l *letter, draft bool) (uint32, uint32, error) {
	client, err := openIMAP(ctx, c, 2<<20)
	if err != nil {
		return 0, 0, err
	}
	defer client.Close()
	role, flags := "sent", []imap.Flag{imap.FlagSeen}
	if draft {
		role = "drafts"
		flags = append(flags, imap.FlagDraft)
	}
	list, err := folders(client, false)
	if err != nil {
		return 0, 0, err
	}
	folder, err := folderForRole(list, role)
	if err != nil {
		return 0, 0, err
	}
	if !draft {
		// Some providers automatically file SMTP submissions. Avoid duplicating
		// a copy already visible under the unique Message-ID we just generated.
		box, err := selectFolder(client, folder, 0, false)
		if err != nil {
			return 0, 0, err
		}
		query := &imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: l.id}}}
		result, err := client.UIDSearch(query, nil).Wait()
		if err != nil {
			return 0, 0, err
		}
		if set, ok := result.All.(imap.UIDSet); ok && len(set) > 0 && !set.Dynamic() {
			return uint32(set[0].Start), box.UIDValidity, nil
		}
	}
	cmd := client.Append(folder, int64(len(l.bcc)+l.data.Len()), &imap.AppendOptions{Flags: flags})
	_, writeErr := io.Copy(cmd, io.MultiReader(bytes.NewReader(l.bcc), bytes.NewReader(l.data.Bytes())))
	closeErr := cmd.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return 0, 0, err
	}
	result, err := cmd.Wait()
	if err != nil {
		// A draft may already have been filed if the connection broke after
		// APPEND. Only a tagged NO/BAD is a definite rejection.
		var reply *imap.Error
		if draft && !(errors.As(err, &reply) && (reply.Type == imap.StatusResponseTypeNo || reply.Type == imap.StatusResponseTypeBad)) {
			return 0, 0, fmt.Errorf("%w: %w", ErrUncertain, err)
		}
		return 0, 0, err
	}
	return uint32(result.UID), result.UIDValidity, nil
}

// Only ASCII envelope mailboxes; display names and subjects support UTF-8.
// A parsed quoted local part must not smuggle SMTP path delimiters/options.
func validAddress(a *mail.Address) bool {
	if !validLine(a.Name, 512) || !validLine(a.Address, 254) || strings.Count(a.Address, "@") != 1 {
		return false
	}
	for _, r := range a.Address {
		if r <= ' ' || r >= 127 || strings.ContainsRune(`<>(),;:\"[]`, r) {
			return false
		}
	}
	return true
}

func compose(from string, m Outgoing, draft bool) (*letter, error) {
	if !validLine(from, 1024) || !validLine(m.Subject, 998) || !validLine(m.InReplyTo, 512) {
		return nil, errInvalid
	}
	if len(m.Text)+len(m.HTML) > 4<<20 || len(m.Attachments) > 100 {
		return nil, errLimit
	}
	if !utf8.ValidString(m.Text) || !utf8.ValidString(m.HTML) {
		return nil, errInvalid
	}
	sender, err := mail.ParseAddress(from)
	if err != nil || !validAddress(sender) {
		return nil, errInvalid
	}
	l := &letter{from: sender.Address}
	var h mail.Header
	h.SetAddressList("From", []*mail.Address{sender})
	for _, field := range []struct{ key, value string }{{"To", m.To}, {"Cc", m.Cc}, {"Bcc", m.Bcc}} {
		if field.value == "" {
			continue
		}
		if !validLine(field.value, 16384) {
			return nil, errInvalid
		}
		list, err := mail.ParseAddressList(field.value)
		if err != nil || len(list) == 0 || len(l.recipients)+len(list) > 100 {
			return nil, errInvalid
		}
		for _, a := range list {
			if !validAddress(a) {
				return nil, errInvalid
			}
			l.recipients = append(l.recipients, a.Address)
		}
		if field.key == "Bcc" {
			var private mail.Header
			private.SetAddressList(field.key, list)
			l.bcc, err = private.Raw(field.key)
			if err != nil {
				return nil, err
			}
		} else {
			h.SetAddressList(field.key, list)
		}
	}
	if !draft && len(l.recipients) == 0 {
		return nil, errInvalid
	}
	h.SetDate(time.Now())
	h.SetSubject(m.Subject)
	_, domain, _ := strings.Cut(sender.Address, "@")
	if err := h.GenerateMessageIDWithHostname(domain); err != nil {
		return nil, err
	}
	l.id = h.Get("Message-ID")
	if m.InReplyTo != "" {
		id := strings.TrimSpace(m.InReplyTo)
		if !strings.HasPrefix(id, "<") {
			id = "<" + id + ">"
		}
		h.Set("In-Reply-To", id)
		ids, err := h.MsgIDList("In-Reply-To")
		if err != nil || len(ids) != 1 || id != "<"+ids[0]+">" {
			return nil, errInvalid
		}
		h.SetMsgIDList("References", ids)
	}
	if err := writeMIME(&l.data, h, m); err != nil {
		return nil, err
	}
	if l.data.Len()+len(l.bcc) > maxMessage {
		return nil, errLimit
	}
	return l, nil
}

func writeMIME(out *bytes.Buffer, h mail.Header, m Outgoing) error {
	w, err := mail.CreateWriter(out, h)
	if err != nil {
		return err
	}
	inline, err := w.CreateInline()
	if err != nil {
		return err
	}
	for _, body := range []struct{ typ, value string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
		if body.value == "" && (body.typ == "text/html" || m.HTML != "") {
			continue
		}
		var header mail.InlineHeader
		header.SetContentType(body.typ, map[string]string{"charset": "utf-8"})
		part, err := inline.CreatePart(header)
		if err != nil {
			return err
		}
		if _, err := io.WriteString(part, body.value); err != nil {
			return err
		}
		if err := part.Close(); err != nil {
			return err
		}
	}
	if err := inline.Close(); err != nil {
		return err
	}
	for _, a := range m.Attachments {
		if !validLine(a.Name, 512) || !validLine(a.Type, 256) || !validLine(a.CID, 256) {
			return errInvalid
		}
		if len(a.Data) > (maxMessage-out.Len())*3/4 {
			return errLimit
		}
		typ := "application/octet-stream"
		if a.Type != "" {
			typ, _, err = mime.ParseMediaType(a.Type)
			if err != nil || !strings.Contains(typ, "/") || strings.HasPrefix(typ, "multipart/") {
				return errInvalid
			}
		}
		var header mail.AttachmentHeader
		header.SetContentType(typ, nil)
		header.SetFilename(filename(a.Name))
		if a.CID != "" {
			cid := strings.Trim(a.CID, "<>")
			if cid == "" || strings.ContainsAny(cid, "<> ") {
				return errInvalid
			}
			header.Set("Content-ID", "<"+cid+">")
		}
		part, err := w.CreateAttachment(header)
		if err != nil {
			return err
		}
		if _, err := part.Write(a.Data); err != nil {
			return err
		}
		if err := part.Close(); err != nil {
			return err
		}
	}
	return w.Close()
}
