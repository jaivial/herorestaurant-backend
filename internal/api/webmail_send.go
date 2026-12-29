package api

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/google/uuid"
	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/webmail"
)

const mailAttachmentLimit = 15 << 20

type mailSubmission struct {
	ID                                          string   `json:"id"`
	Draft                                       bool     `json:"draft"`
	Replace                                     *mailRef `json:"replace"`
	Source                                      *mailRef `json:"source"`
	Retained                                    []int    `json:"retained"`
	To, Cc, Bcc, Subject, Text, HTML, InReplyTo string
}

func (in mailSubmission) outgoing(r *http.Request, m mailSession) (webmail.Outgoing, error) {
	out := webmail.Outgoing{To: in.To, Cc: in.Cc, Bcc: in.Bcc, Subject: in.Subject, Text: in.Text, HTML: in.HTML, InReplyTo: in.InReplyTo}
	remaining := mailAttachmentLimit
	files := r.MultipartForm.File["files"]
	if len(in.Retained)+len(files) > 30 {
		return out, errBadRequest
	}
	if len(in.Retained) > 0 {
		if in.Source == nil || !in.Source.valid() {
			return out, errBadRequest
		}
		msg, err := in.Source.get(r.Context(), m)
		if err != nil {
			return out, err
		}
		for _, i := range in.Retained {
			if i < 0 || i >= len(msg.Attachments) {
				return out, errBadRequest
			}
			f := msg.Attachments[i]
			remaining -= len(f.Data)
			if remaining < 0 {
				return out, errBadRequest
			}
			out.Attachments = append(out.Attachments, f)
		}
	}
	for _, f := range files {
		if !mailName(f.Filename) || f.Size > int64(remaining) {
			return out, errBadRequest
		}
		file, err := f.Open()
		if err != nil {
			return out, err
		}
		data, err := io.ReadAll(io.LimitReader(file, int64(remaining)+1))
		file.Close()
		remaining -= len(data)
		if err != nil || remaining < 0 {
			return out, errBadRequest
		}
		kind, _, _ := mime.ParseMediaType(f.Header.Get("Content-Type"))
		if kind == "" {
			kind = http.DetectContentType(data)
		}
		out.Attachments = append(out.Attachments, webmail.Attachment{Name: f.Filename, Type: kind, Data: data, Size: len(data)})
	}
	return out, nil
}

// Coalesce repeated submissions (double clicks / lost HTTP response). Keep
// uncertain SMTP submissions reserved: failing to get a reply isn't a rejection.
func (h *mailHub) reserve(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.deliveries == nil {
		h.deliveries = map[string]time.Time{}
	}
	for k, expiry := range h.deliveries {
		if now.After(expiry) {
			delete(h.deliveries, k)
		}
	}
	if _, ok := h.deliveries[key]; ok {
		return false
	}
	h.deliveries[key] = now.Add(30 * time.Minute)
	return true
}
func (s *Server) mailSend(w http.ResponseWriter, r *http.Request, m mailSession) {
	r.Body = http.MaxBytesReader(w, r.Body, 18<<20)
	if err := r.ParseMultipartForm(2 << 20); err != nil {
		httpx.WriteError(w, 400, "No se pudo leer el mensaje. El límite de adjuntos es de 15 MB.")
		return
	}
	defer r.MultipartForm.RemoveAll()
	var in mailSubmission
	if json.Unmarshal([]byte(r.PostForm.Get("message")), &in) != nil || len(in.Text)+len(in.HTML) > 2<<20 || (!in.Draft && (in.To == "" && in.Cc == "" && in.Bcc == "")) {
		mailInvalid(w)
		return
	}
	id, err := uuid.Parse(in.ID)
	if err != nil {
		mailInvalid(w)
		return
	}
	ctx := r.Context()
	if ref := in.Replace; ref != nil {
		if !ref.valid() {
			mailInvalid(w)
			return
		}
		folders, err := webmail.Folders(ctx, m.config)
		if err != nil {
			mailFailure(w)
			return
		}
		draft := false
		for _, f := range folders {
			if f.Name == ref.Folder && f.Role == "drafts" {
				draft = true
				break
			}
		}
		if !draft {
			mailInvalid(w)
			return
		}
	}
	out, err := in.outgoing(r, m)
	if err != nil {
		httpx.WriteError(w, 400, "No se pudieron preparar los adjuntos. Comprueba los archivos y el límite de 15 MB.")
		return
	}
	key := m.account + id.String()
	if !s.mailLive.reserve(key) {
		httpx.WriteError(w, 409, "Solicitud ya procesada. Comprueba el buzón antes de repetirla.")
		return
	}
	uid, validity, err := webmail.Deliver(ctx, m.config, out, in.Draft)
	warning := ""
	switch {
	case errors.Is(err, webmail.ErrSentCopy):
		warning = "Correo enviado, pero no se pudo guardar la copia en Enviados. No repitas el envío."
	case errors.Is(err, webmail.ErrUncertain):
		httpx.WriteError(w, 502, "No se pudo confirmar la operación. Comprueba el buzón antes de repetirla.")
		return
	case err != nil:
		s.mailLive.mu.Lock()
		delete(s.mailLive.deliveries, key)
		s.mailLive.mu.Unlock()
		httpx.WriteError(w, 502, "No se pudo guardar o enviar el mensaje. Comprueba los destinatarios y la conexión.")
		return
	}
	// APPEND first. Only clean up a previous draft after a confirmed write.
	if ref := in.Replace; ref != nil && (!in.Draft || (uid != 0 && validity != 0 && validity == ref.Validity && uid != ref.UID)) {
		if err := webmail.Action(ctx, m.config, ref.Folder, ref.Validity, []uint32{ref.UID}, "delete", ""); err != nil {
			warning += " No se pudo retirar el borrador anterior."
		}
	}
	if in.Draft && (uid == 0 || validity == 0) {
		warning = "Borrador guardado. Vuelve a abrirlo desde Borradores para seguir editándolo."
	}
	s.mailLive.notify(m.account, "changed")
	httpx.WriteJSON(w, 200, map[string]any{"success": true, "uid": uid, "validity": validity, "warning": warning})
}
