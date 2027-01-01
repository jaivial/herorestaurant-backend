package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"preactvillacarmen/internal/httpx"
)

const (
	publicGroupMenuWhere = `restaurant_id = ? AND active = 1 AND is_draft = 0
		AND COALESCE(menu_public_active, 1) = 1 AND menu_type IN (?, ?)`
	publicGroupMenusPoll         = 5 * time.Second
	publicGroupMenusHeartbeat    = 15 * time.Second
	publicGroupMenusInvalidate   = "event: invalidate\ndata: {}\n\n"
	publicGroupMenusEventsPath   = "/public/group-menus/events"
	publicGroupMenusSnapshotPath = "/public/group-menus/snapshot"
)

type publicGroupMenusSnapshot struct {
	Menus []publicMenuItem `json:"menus"`
}

func (s *Server) loadPublicGroupMenus(ctx context.Context, restaurantID int, menuID int64) ([]publicMenuItem, error) {
	ctx, cancel := context.WithTimeout(ctx, publicGroupMenusPoll)
	defer cancel()
	// Pin visibility and all dependent rows to the same committed view.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	menus, err := s.loadPublicMenuDetails(ctx, tx, restaurantID, menuID, true)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Tenant CDN config uses the regular pool; resolve paths after releasing
	// the transaction's connection (including on a one-connection pool).
	s.resolvePublicMenuMedia(ctx, restaurantID, menus)
	return menus, ctx.Err()
}

func (s *Server) handlePublicGroupMenusSnapshot(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	menus, err := s.loadPublicGroupMenus(r.Context(), restaurantID, 0)
	if err == nil {
		var body []byte
		body, err = json.Marshal(publicGroupMenusSnapshot{Menus: menus})
		if err == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write(body)
			return
		}
	}
	log.Printf("public group menu snapshot: restaurant=%d: %v", restaurantID, err)
	httpx.WriteError(w, http.StatusInternalServerError, "Error fetching group menus")
}

// One database observer per tenant per instance, only while streams are open.
// Compare the public projection, not write attempts or modification timestamps:
// child rows and async translations can change independently of the menu row.
type publicGroupMenusWatchSet struct {
	mu       sync.Mutex
	byTenant map[int]*publicGroupMenusWatch
}

type publicGroupMenusWatch struct {
	cancel      context.CancelFunc
	subscribers int
	ready       bool
	changed     chan struct{}
}

func (s *Server) subscribePublicGroupMenus(restaurantID int) (*publicGroupMenusWatch, <-chan struct{}, bool, func()) {
	set := &s.publicGroupMenus
	set.mu.Lock()
	defer set.mu.Unlock()
	if set.byTenant == nil {
		set.byTenant = make(map[int]*publicGroupMenusWatch)
	}
	watch := set.byTenant[restaurantID]
	if watch == nil {
		ctx, cancel := context.WithCancel(context.Background())
		watch = &publicGroupMenusWatch{cancel: cancel, changed: make(chan struct{})}
		set.byTenant[restaurantID] = watch
		go s.watchPublicGroupMenus(ctx, restaurantID, watch)
	}
	watch.subscribers++
	return watch, watch.changed, watch.ready, func() {
		set.mu.Lock()
		defer set.mu.Unlock()
		watch.subscribers--
		if watch.subscribers == 0 {
			delete(set.byTenant, restaurantID)
			watch.cancel()
		}
	}
}

func (s *Server) publicGroupMenusFingerprint(ctx context.Context, restaurantID int) (digest [sha256.Size]byte, err error) {
	menus, err := s.loadPublicGroupMenus(ctx, restaurantID, 0)
	if err != nil {
		return digest, err
	}
	h := sha256.New()
	if err := json.NewEncoder(h).Encode(menus); err != nil {
		return digest, err
	}
	h.Sum(digest[:0])
	return digest, nil
}

func (s *Server) watchPublicGroupMenus(ctx context.Context, restaurantID int, watch *publicGroupMenusWatch) {
	poll := time.NewTicker(publicGroupMenusPoll)
	defer poll.Stop()
	var last [sha256.Size]byte
	observed, failed := false, false
	for {
		next, err := s.publicGroupMenusFingerprint(ctx, restaurantID)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if !failed {
				log.Printf("public group menu observer: restaurant=%d: %v", restaurantID, err)
			}
			failed = true
		} else if !observed || failed || next != last {
			observed, failed, last = true, false, next
			s.publicGroupMenus.mu.Lock()
			watch.ready = true
			close(watch.changed)
			watch.changed = make(chan struct{})
			s.publicGroupMenus.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
	}
}

func (s *Server) handlePublicGroupMenusEvents(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}
	if _, ok := w.(http.Flusher); !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Streaming unavailable")
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	send := func(frame string) bool {
		if err := controller.SetWriteDeadline(time.Now().Add(publicGroupMenusPoll)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return false
		}
		_, err := io.WriteString(w, frame)
		if err != nil || controller.Flush() != nil {
			return false
		}
		_ = controller.SetWriteDeadline(time.Time{})
		return true
	}

	watch, changed, ready, unsubscribe := s.subscribePublicGroupMenus(restaurantID)
	defer unsubscribe()
	if !send("retry: 3000\n\n") || (ready && !send(publicGroupMenusInvalidate)) {
		return
	}
	heartbeat := time.NewTicker(publicGroupMenusHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-changed:
			s.publicGroupMenus.mu.Lock()
			changed = watch.changed
			s.publicGroupMenus.mu.Unlock()
			if !send(publicGroupMenusInvalidate) {
				return
			}
		case <-heartbeat.C:
			if !send(": heartbeat\n\n") {
				return
			}
		}
	}
}
