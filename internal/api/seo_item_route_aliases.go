package api

// Coordination id: seo_item_slug_repair_v1 - old slugs of a dish or wine
// route. When a slug is repaired (half-typed name, first algorithm) the old
// URL keeps answering: 301 to the current slug while the route lives, the
// redirect/410 of the route once it is unpublished.

import (
	"context"
	"database/sql"
)

// saveSeoItemRouteAlias stores the old slug of a route whose slug changed, in
// the same transaction as the change. An alias points at the route, not at a
// slug, so several changes in a row never build a chain of redirects. The new
// slug stops being an alias (a route can go back to one of its old slugs).
func saveSeoItemRouteAlias(ctx context.Context, tx *sql.Tx, restaurantID int, row seoRouteRow) error {
	if row.previousSlug == "" || row.previousSlug == row.slug {
		return nil
	}
	if _, err := tx.ExecContext(ctx, portableSQL(`
		DELETE FROM seo_item_route_aliases WHERE restaurant_id = ? AND entity_type = ? AND slug IN (?, ?)
	`), restaurantID, row.entityType, row.previousSlug, row.slug); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, portableSQL(`
		INSERT INTO seo_item_route_aliases (restaurant_id, entity_type, slug, route_id) VALUES (?, ?, ?, ?)
	`), restaurantID, row.entityType, row.previousSlug, row.id)
	return err
}

type seoRouteAlias struct {
	entityType string
	slug       string
	routeID    int64
}

func loadSeoItemRouteAliases(ctx context.Context, q seoRouteQuerier, restaurantID int) ([]seoRouteAlias, error) {
	rows, err := q.QueryContext(ctx, portableSQL(`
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
