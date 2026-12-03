package api

// Coordination id: seo_item_slug_repair_v1 - old slugs of a dish or wine
// route. When a slug is repaired (half-typed name, first algorithm) the old
// URL keeps answering: 301 to the current slug while the route lives, the
// redirect/410 of the route once it is unpublished.

import (
	"context"
	"log"
)

func (s *Server) saveSeoItemRouteAlias(ctx context.Context, restaurantID int, row seoRouteRow) {
	if row.previousSlug == "" || row.previousSlug == row.slug {
		return
	}
	if _, err := s.db.ExecContext(ctx, portableSQL(`
		DELETE FROM seo_item_route_aliases WHERE restaurant_id = ? AND entity_type = ? AND slug = ?
	`), restaurantID, row.entityType, row.previousSlug); err != nil {
		log.Printf("[seo_item_slug_repair_v1] alias delete restaurant=%d slug=%s: %v", restaurantID, row.previousSlug, err)
		return
	}
	if _, err := s.db.ExecContext(ctx, portableSQL(`
		INSERT INTO seo_item_route_aliases (restaurant_id, entity_type, slug, route_id) VALUES (?, ?, ?, ?)
	`), restaurantID, row.entityType, row.previousSlug, row.id); err != nil {
		log.Printf("[seo_item_slug_repair_v1] alias insert restaurant=%d slug=%s: %v", restaurantID, row.previousSlug, err)
		return
	}
	log.Printf("[seo_item_slug_repair_v1] restaurant=%d %s -> %s", restaurantID, seoItemPath(row.entityType, row.previousSlug), seoItemPath(row.entityType, row.slug))
}

type seoRouteAlias struct {
	entityType string
	slug       string
	routeID    int64
}

func (s *Server) loadSeoItemRouteAliases(ctx context.Context, restaurantID int) ([]seoRouteAlias, error) {
	rows, err := s.db.QueryContext(ctx, portableSQL(`
		SELECT entity_type, slug, route_id FROM seo_item_route_aliases WHERE restaurant_id = ? ORDER BY id ASC
	`), restaurantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []seoRouteAlias{}
	for rows.Next() {
		var a seoRouteAlias
		if err := rows.Scan(&a.entityType, &a.slug, &a.routeID); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// resolveSeoItemAliases adds the old slugs to the redirects of the public
// payload. A slug that is again a live route is left alone. Coordination id:
// seo_item_persistent_pages_v1 - every route keeps its page, so an alias always
// 301s to it (or to where the route itself redirects); 410 only when the route
// row no longer exists.
func resolveSeoItemAliases(aliases []seoRouteAlias, rows []seoRouteRow, redirects map[string]string, gone []string) []string {
	byID := make(map[int64]seoRouteRow, len(rows))
	live := make(map[string]bool, len(rows))
	for _, row := range rows {
		byID[row.id] = row
		live[seoItemPath(row.entityType, row.slug)] = true
	}
	for _, a := range aliases {
		path := seoItemPath(a.entityType, a.slug)
		if live[path] {
			continue
		}
		row, ok := byID[a.routeID]
		if !ok {
			gone = append(gone, path)
			continue
		}
		current := seoItemPath(row.entityType, row.slug)
		if target := redirects[current]; target != "" {
			redirects[path] = target
			continue
		}
		redirects[path] = current
	}
	return gone
}
