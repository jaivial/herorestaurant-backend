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
	"slices"
	"sync"
	"time"

	"preactvillacarmen/internal/httpx"
)

const (
	publicGroupMenuWhere = `restaurant_id = ? AND active = 1 AND is_draft = 0
		AND COALESCE(menu_public_active, 1) = 1 AND menu_type IN (?, ?)`
	publicGroupMenusPoll       = 5 * time.Second
	publicGroupMenusHeartbeat  = 15 * time.Second
	publicGroupMenusInvalidate = "event: invalidate\ndata: {}\n\n"
)

func (s *Server) publicGroupMenuIDs(ctx context.Context, restaurantID int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, portableSQL(`SELECT id FROM menus WHERE `+publicGroupMenuWhere+`
		ORDER BY `+activePublicMenuOrderBy()), restaurantID, MenuTypeClosedGroup, MenuTypeALaCarteGroup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Server) loadPublicGroupMenus(ctx context.Context, restaurantID int) ([]publicMenuItem, error) {
	ids, err := s.publicGroupMenuIDs(ctx, restaurantID)
	if err != nil {
		return nil, err
	}
	menus := make([]publicMenuItem, 0, len(ids))
	for _, id := range ids {
		menu, err := s.loadFullPublicMenu(ctx, restaurantID, id, true)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		menus = append(menus, menu)
	}
	if len(menus) == 0 {
		return menus, nil
	}

	// A menu withdrawn while its sections were loading must not leave the server.
	ids, err = s.publicGroupMenuIDs(ctx, restaurantID)
	if err != nil {
		return nil, err
	}
	visible := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		visible[id] = struct{}{}
	}
	return slices.DeleteFunc(menus, func(menu publicMenuItem) bool {
		_, ok := visible[menu.ID]
		return !ok
	}), nil
}

func (s *Server) handlePublicGroupMenusSnapshot(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	menus, err := s.loadPublicGroupMenus(r.Context(), restaurantID)
	if err != nil {
		log.Printf("public group menu snapshot: restaurant=%d: %v", restaurantID, err)
		httpx.WriteError(w, http.StatusInternalServerError, "Error fetching group menus")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"menus": menus})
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
	ctx, cancel := context.WithTimeout(ctx, publicGroupMenusPoll)
	defer cancel()
	menus, err := s.loadPublicGroupMenus(ctx, restaurantID)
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
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	send := func(frame string) bool {
		_ = controller.SetWriteDeadline(time.Now().Add(publicGroupMenusPoll))
		_, err := io.WriteString(w, frame)
		flushed := err == nil && controller.Flush() == nil
		_ = controller.SetWriteDeadline(time.Time{})
		return flushed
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
