package webmail

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/mail"
	"path"
	"strings"
	"unicode"

	"github.com/emersion/go-message"
	"golang.org/x/net/html"
)

func filename(name string) string {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." || name == "/" {
		return "attachment"
	}
	return name
}

type decoder struct {
	msg              *Message
	full             bool
	parts, remaining int
}

func decodeBody(m *Message, raw []byte, full bool) error {
	header := raw[:min(len(raw), 1<<20)]
	if !bytes.Contains(header, []byte("\r\n\r\n")) && !bytes.Contains(header, []byte("\n\n")) {
		return errLimit
	}
	r, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	d := decoder{msg: m, full: full, remaining: maxMessage}
	err = d.part(message.HeaderFromMap(r.Header), r.Body, 0)
	m.Preview = preview(m.Text, m.HTML)
	if !full {
		m.Text, m.HTML = "", ""
	}
	return err
}

func (d *decoder) part(h message.Header, body io.Reader, depth int) error {
	d.parts++
	if depth > 24 || d.parts > maxParts {
		return errLimit
	}
	typ, params, err := h.ContentType()
	if err != nil {
		typ = "application/octet-stream"
	}
	if strings.HasPrefix(typ, "multipart/") {
		parts := multipart.NewReader(body, params["boundary"])
		for {
			p, err := parts.NextRawPart()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if err := d.part(message.HeaderFromMap(p.Header), p, depth+1); err != nil {
				return err
			}
		}
	}
	disp, fields, _ := h.ContentDisposition()
	name := fields["filename"]
	if name == "" {
		name = params["name"]
	}
	attachment := attachmentPart(typ, disp, name)
	if attachment {
		d.msg.HasAttachments = true
		if !d.full {
			return nil
		}
		// Transfer-decode files but never transcode a text attachment's bytes.
		h.Set("Content-Type", "application/octet-stream")
	}
	entity, err := message.New(h, body)
	if err != nil && !message.IsUnknownCharset(err) {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(entity.Body, int64(d.remaining)+1))
	if err != nil && d.full {
		return err
	}
	d.remaining -= len(data)
	if d.remaining < 0 {
		return errLimit
	}
	switch {
	case attachment:
		cid := strings.Trim(strings.TrimSpace(h.Get("Content-ID")), "<>")
		d.msg.Attachments = append(d.msg.Attachments, Attachment{Name: filename(name), Type: typ, CID: cid, Size: len(data), Data: data})
	case typ == "text/plain" && d.msg.Text == "":
		d.msg.Text = strings.ToValidUTF8(string(data), "�")
	case typ == "text/html" && d.msg.HTML == "":
		d.msg.HTML = strings.ToValidUTF8(string(data), "�")
	}
	return nil
}

func preview(text, markup string) string {
	const limit = 32 << 10
	text = strings.TrimSpace(text[:min(len(text), limit)])
	if text == "" && markup != "" {
		t := html.NewTokenizer(strings.NewReader(markup[:min(len(markup), limit)]))
		var plain strings.Builder
		for token := t.Next(); token != html.ErrorToken; token = t.Next() {
			switch token {
			case html.StartTagToken:
				switch t.Token().Data {
				case "style", "script", "title":
					t.Next()
				}
			case html.TextToken:
				plain.Write(t.Text())
				plain.WriteByte(' ')
			}
		}
		text = plain.String()
	}
	runes := []rune(strings.Join(strings.Fields(text), " "))
	return string(runes[:min(len(runes), 200)])
}
