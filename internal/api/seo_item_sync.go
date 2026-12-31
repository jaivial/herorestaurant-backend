package api

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"
)

// Coordination id: seo_item_persistent_pages_v1 - every successful write in
// the menus section of the backoffice (add, edit, remove or toggle a dish, a
// section or a menu; also the AI and WhatsApp edits that go through the same
// routes) schedules a sync of the dish/wine routes. A dish that enters a menu
// gets its page in the registry right away, and one that leaves keeps it as
// "not in the carta". Writes are coalesced per restaurant.
const seoItemSyncDelay = 3 * time.Second

var seoItemSyncTimers sync.Map // restaurant id -> *time.Timer

func (s *Server) scheduleSeoItemSync(restaurantID int) {
	if restaurantID <= 0 {
		return
	}
	run := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		log.Printf("[seo_item_persistent_pages_v1] sync after menu write restaurant=%d", restaurantID)
		s.syncSeoItemRoutes(ctx, restaurantID)
		// Coordination id: seo_live_index_v1 - the live sitemap and the live
		// item status codes must not keep serving the previous snapshot.
		if live := s.seoLiveIndex.Load(); live != nil {
			live.invalidate()
		}
		s.specialPages.invalidate() // special_menu_schedule_v1
	}
	timer := time.AfterFunc(seoItemSyncDelay, run)
	if previous, loaded := seoItemSyncTimers.Swap(restaurantID, timer); loaded {
		previous.(*time.Timer).Stop()
	}
}

// seoItemSyncAfterMenuWrite wraps a menus gate: the inner handler runs as
// usual and, when it was a successful write, the routes are synced.
func (s *Server) seoItemSyncAfterMenuWrite(gate func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return gate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
				next.ServeHTTP(w, r)
				return
			}
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)
			if status := ww.Status(); status != 0 && status < 400 {
				if a, ok := boAuthFromContext(r.Context()); ok {
					s.scheduleSeoItemSync(a.ActiveRestaurantID)
				}
			}
		}))
	}
}
