package api

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/webmail"
)

// One probe per active folder/account, not per tab. Push invalidations only:
// even a session revoked mid-stream cannot receive message data.
type mailWatchKey struct{ account, folder string }
type mailWatch struct {
	cancel  context.CancelFunc
	clients map[chan string]struct{}
}
type mailHub struct {
	mu         sync.Mutex
	watches    map[mailWatchKey]*mailWatch
	deliveries map[string]time.Time
}

func (h *mailHub) notify(account, event string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, watch := range h.watches {
		if key.account == account {
			for ch := range watch.clients {
				select {
				case ch <- event:
				default:
				}
			}
		}
	}
}
func (h *mailHub) subscribe(key mailWatchKey, c webmail.Config) (<-chan string, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watches == nil {
		h.watches = make(map[mailWatchKey]*mailWatch)
	}
	watch := h.watches[key]
	if watch == nil {
		if len(h.watches) >= 64 {
			return nil, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		watch = &mailWatch{cancel, make(map[chan string]struct{})}
		h.watches[key] = watch
		go h.poll(ctx, key, c)
	}
	ch := make(chan string, 4)
	watch.clients[ch] = struct{}{}
	return ch, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(watch.clients, ch)
		if len(watch.clients) == 0 {
			watch.cancel()
			delete(h.watches, key)
		}
	}
}
func (h *mailHub) poll(ctx context.Context, key mailWatchKey, c webmail.Config) {
	var prev string
	failed := false
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 10*time.Second)
		state, err := webmail.State(probe, c, key.folder)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.notify(key.account, "offline")
			failed = true
		} else {
			if failed || (prev != "" && prev != state) {
				h.notify(key.account, "changed")
			}
			failed = false
			prev = state
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(12 * time.Second):
		}
	}
}
func (s *Server) mailStream(w http.ResponseWriter, r *http.Request, m mailSession) {
	folder := r.URL.Query().Get("folder")
	if !mailName(folder) {
		mailInvalid(w)
		return
	}
	flush, ok := w.(http.Flusher)
	if !ok {
		httpx.WriteError(w, 503, "Streaming no disponible")
		return
	}
	ch, leave := s.mailLive.subscribe(mailWatchKey{m.account, folder}, m.config)
	if leave == nil {
		httpx.WriteError(w, 503, "Demasiadas conexiones de correo")
		return
	}
	defer leave()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "retry: 3000\nevent: ready\ndata: {}\n\n")
	flush.Flush()
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		var err error
		select {
		case <-r.Context().Done():
			return
		case event := <-ch:
			_, err = fmt.Fprintf(w, "event: %s\ndata: {}\n\n", event)
		case <-ticker.C:
			_, err = fmt.Fprint(w, ": heartbeat\n\n")
		}
		if err != nil {
			return
		}
		flush.Flush()
	}
}
