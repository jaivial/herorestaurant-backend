package api

// Coordination id: gift_cards_v1.admin - uploads to the tenant's BunnyCDN and
// the redemptions log.

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"preactvillacarmen/internal/httpx"
)

var giftUploadTypes = map[string]string{"image/jpeg": ".jpg", "image/png": ".png", "image/webp": ".webp"}

// handleBOGiftUpload: multipart "file" + kind=product|og -> {success,url}.
func (s *Server) handleBOGiftUpload(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Archivo demasiado grande (máx. 8 MB)"})
		return
	}
	kind := r.FormValue("kind")
	if kind != "product" && kind != "og" {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "kind debe ser product u og"})
		return
	}
	f, _, err := r.FormFile("file")
	if err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Falta el archivo"})
		return
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Archivo vacío"})
		return
	}
	ct := http.DetectContentType(data)
	ext, ok := giftUploadTypes[strings.Split(ct, ";")[0]]
	if !ok {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Formato no soportado (jpg, png, webp)"})
		return
	}
	if !s.bunnyConfigured(r.Context(), rid) {
		httpx.WriteJSON(w, http.StatusFailedDependency, map[string]any{"success": false, "message": "BunnyCDN no configurado"})
		return
	}
	path := "gift-cards/products/" + kind + "-" + strconv.FormatInt(time.Now().UnixNano(), 36) + ext
	if err := s.bunnyPut(r.Context(), rid, path, data, ct); err != nil {
		httpx.WriteJSON(w, http.StatusFailedDependency, map[string]any{"success": false, "message": "No se pudo subir la imagen"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "url": s.bunnyPullURL(r.Context(), rid, path)})
}

func (s *Server) handleBOGiftRedemptions(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	items, total, err := s.giftCards().Redemptions(r.Context(), rid, r.URL.Query().Get("date"), page)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "items": items, "total": total, "page": max(page, 1), "pageSize": 50})
}
