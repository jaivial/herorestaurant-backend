package api

// Coordination id: seo_item_slug_repair_v1 - rules that pick and repair the
// slug of a dish or wine route.
//
// A published URL does not change because the dish is renamed. Only a slug that
// is visibly unfinished is repaired at any time; one that merely looks shorter
// than the name is repaired while the route is new and being typed.
//
// Invariant: for a given name, every slug written by a repair is settled
// (settledSeoSlug), and a settled slug is never repaired. So a second sync with
// the same data changes nothing, also when the name is shared and the slug
// carries a numeric suffix (arroz-2 never becomes arroz-3).

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"preactvillacarmen/internal/sqldb"
)

// seoSlugConnectors are the words that say nothing at the end of a cut slug.
var seoSlugConnectors = map[string]bool{
	"a": true, "al": true, "con": true, "de": true, "del": true, "e": true, "el": true, "en": true,
	"la": true, "las": true, "los": true, "o": true, "sobre": true, "u": true, "un": true, "una": true, "y": true,
}

// newSeoItemSlug is the slug given to a new or repaired route. It is the name
// key (slugifySeoItem) without the connectors that the length limit left at the
// end. The key itself keeps them: it matches the name keys already stored, and
// the published routes keep their URL.
func newSeoItemSlug(name string) string {
	slug := slugifySeoItem(name)
	if len(seoItemWords(name)) <= seoItemSlugLimit {
		return slug // not cut: the name really ends like that
	}
	for {
		index := strings.LastIndex(slug, "-")
		if index < 0 || !seoSlugConnectors[slug[index+1:]] {
			return slug
		}
		slug = slug[:index]
	}
}

// numberedSeoSlug reports whether stored is base, or base plus the numeric
// suffix that resolved a collision.
func numberedSeoSlug(stored, base string) bool {
	rest, ok := strings.CutPrefix(stored, base)
	if !ok || rest == "" {
		return ok
	}
	number, ok := strings.CutPrefix(rest, "-")
	_, err := strconv.ParseUint(number, 10, 32)
	return ok && err == nil
}

// seoSlugWithoutNumber drops a collision suffix (-2 to -99).
func seoSlugWithoutNumber(slug string) string {
	index := strings.LastIndex(slug, "-")
	if index <= 0 {
		return slug
	}
	if number, err := strconv.Atoi(slug[index+1:]); err != nil || number < 2 || number > 99 {
		return slug
	}
	return slug[:index]
}

// settledSeoSlug reports whether a slug is already the one of the name.
func settledSeoSlug(stored, name string) bool {
	return numberedSeoSlug(stored, newSeoItemSlug(name)) || numberedSeoSlug(stored, slugifySeoItem(name))
}

// seoItemTypingWindow is how long a new route follows the name being typed.
const seoItemTypingWindow = 24 * time.Hour

// seoItemMinSlugLen is the shortest generated slug that is trusted as a
// finished name while the route is new.
const seoItemMinSlugLen = 6

func isSeoDigit(b byte) bool { return b >= '0' && b <= '9' }

// incomplete reports whether the slug of a route was generated from a name that
// was still being typed. At any time: a placeholder, or the beginning of the
// name stopped inside a word (zambur) or after a connector (coctel-de). Only in
// a new route: any other beginning of the name (arroz, or croqueta for
// "Croquetas"), or a very short slug that does not match the name (fude).
func (o seoSlugOwners) incomplete(row seoRouteRow, name string) bool {
	if seoPlaceholderName(name) || settledSeoSlug(row.slug, name) {
		return false
	}
	words, target := seoItemWords(name), newSeoItemSlug(name)
	typed := row.slug
	if base := seoSlugWithoutNumber(typed); base != typed && !o.available(row.entityType, base, row.id) {
		// The number resolved a collision, because another route has the slug
		// without it. When the name goes on with a number too (chivas-12,
		// "Chivas 18") it belongs to the name.
		if next, ok := strings.CutPrefix(words, base+"-"); !ok || !isSeoDigit(next[0]) {
			typed = base
		}
	}
	if seoPlaceholderSlugs[typed] {
		return true
	}
	recent := row.age < seoItemTypingWindow
	rest, begins := strings.CutPrefix(words, typed)
	if !begins || rest == "" {
		// A name that is being deleted is not a reason to rename its page.
		return recent && len(row.slug) < seoItemMinSlugLen && !strings.HasPrefix(row.slug, target)
	}
	if rest[0] != '-' && !(isSeoDigit(rest[0]) && isSeoDigit(typed[len(typed)-1])) {
		// A published singular (croqueta) is a whole word when the name only
		// turns it into a plural.
		ending, _, _ := strings.Cut(rest, "-")
		return recent || (ending != "s" && ending != "es")
	}
	// Longer than the target means that the limit cut the name before the point
	// reached while typing: the slug is as complete as it can be.
	return len(typed) < len(target) && (recent || seoSlugConnectors[typed[strings.LastIndex(typed, "-")+1:]])
}

// seoNewRouteOwner owns the slugs of the routes that have no id yet.
const seoNewRouteOwner = -1

// seoSlugOwners maps every slug in use to its route: the published ones and the
// old ones that 301 to a route, so no other page can take over a redirect.
type seoSlugOwners map[string]int64

func newSeoSlugOwners(rows []seoRouteRow) seoSlugOwners {
	owners := make(seoSlugOwners, len(rows))
	for _, row := range rows {
		for _, alias := range row.aliases {
			owners[seoSlugKey(row.entityType, alias)] = row.id
		}
	}
	// A live slug wins over an old alias with the same text.
	for _, row := range rows {
		owners[seoSlugKey(row.entityType, row.slug)] = row.id
	}
	return owners
}

func (o seoSlugOwners) available(entityType, slug string, routeID int64) bool {
	owner, taken := o[seoSlugKey(entityType, slug)]
	return !taken || (routeID > 0 && owner == routeID)
}

// claim reserves the slug of the name for a route, numbered when it is taken.
func (o seoSlugOwners) claim(entityType, name string, routeID int64) string {
	slug := newSeoItemSlug(name)
	candidate := slug
	for suffix := 2; !o.available(entityType, candidate, routeID); suffix++ {
		candidate = slug + "-" + strconv.Itoa(suffix)
	}
	o[seoSlugKey(entityType, candidate)] = routeID
	return candidate
}

// repair moves a route to the slug of its name and keeps the old one in
// previousSlug, which becomes its alias.
func (o seoSlugOwners) repair(row seoRouteRow, name string) seoRouteRow {
	row.previousSlug = row.slug
	row.slug = o.claim(row.entityType, name, row.id)
	return row
}

// seoInactiveSlugRepairs returns the routes out of the carta whose public page
// still has a half-typed slug. The name is the one of the dish or, when it was
// deleted or its name erased, the last one published. A route whose name is
// live under another page is left alone: it already redirects there.
func seoInactiveSlugRepairs(rows []seoRouteRow, sources map[string]seoItemSource) []seoRouteRow {
	liveNames := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.active {
			liveNames[seoSlugKey(row.entityType, seoRowNameKey(row))] = true
		}
	}
	owners := newSeoSlugOwners(rows)
	var updates []seoRouteRow
	for _, row := range rows {
		if row.active || row.slugLocked {
			continue
		}
		name := sources[seoRouteKey(row.entityType, row.entityID)].name
		if seoPlaceholderName(name) {
			snap, _ := decodeSeoItemSnapshot(row.snapshot)
			name = snap.Name
		}
		if owners.incomplete(row, name) && !liveNames[seoSlugKey(row.entityType, slugifySeoItem(name))] {
			updates = append(updates, owners.repair(row, name))
		}
	}
	return updates
}

var (
	errSeoRouteNotFound = errors.New("seo route not found")
	errSeoSlugInUse     = errors.New("seo slug in use")
)

// seoManualSlugChange moves one route to the slug written in the backoffice
// and locks it. A slug in use by another route, as its page or as one of its
// redirects, is refused.
func seoManualSlugChange(rows []seoRouteRow, routeID int64, value string) ([]seoRouteRow, error) {
	for _, row := range rows {
		if row.id != routeID {
			continue
		}
		slug := newSeoItemSlug(value)
		if !newSeoSlugOwners(rows).available(row.entityType, slug, routeID) {
			return nil, errSeoSlugInUse
		}
		row.previousSlug, row.slug, row.slugLocked = row.slug, slug, true
		return []seoRouteRow{row}, nil
	}
	return nil, errSeoRouteNotFound
}

// seoWriteAttempts bounds the retries of a registry write.
const seoWriteAttempts = 6

// retrySeoWrite runs a registry write again when it lost against a concurrent
// request, with a growing random pause so that they do not collide again.
func retrySeoWrite(ctx context.Context, retryable func(error) bool, write func() error) error {
	for attempt := 1; ; attempt++ {
		err := write()
		if err == nil || attempt == seoWriteAttempts || !retryable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(rand.N(time.Duration(attempt) * 20 * time.Millisecond)):
		}
	}
}

// changeSeoItemSlugs applies the slug changes that plan computes from the
// registry. The rows are locked and read again before planning, so a request
// that waited for another one sees its result and has nothing left to do. The
// slugs, their aliases and the optional also are saved together or not at all.
func (s *Server) changeSeoItemSlugs(ctx context.Context, restaurantID int, plan func([]seoRouteRow) ([]seoRouteRow, error), also func(*sql.Tx) error) error {
	// A new route can take the slug between the read and the write: the
	// unique key rejects it and the next attempt sees that route.
	return retrySeoWrite(ctx, func(err error) bool { return sqldb.IsUniqueViolation(err) || sqldb.IsDeadlock(err) }, func() error {
		return s.changeSeoItemSlugsOnce(ctx, restaurantID, plan, also)
	})
}

func (s *Server) changeSeoItemSlugsOnce(ctx context.Context, restaurantID int, plan func([]seoRouteRow) ([]seoRouteRow, error), also func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockSeoRouteRows(ctx, tx, restaurantID); err != nil {
		return err
	}
	rows, err := loadSeoRouteRowsFrom(ctx, tx, restaurantID)
	if err != nil {
		return err
	}
	updates, err := plan(rows)
	if err != nil {
		return err
	}
	for _, row := range updates {
		// Coordination id: seo_item_persistent_pages_v1 - entity_id moves too
		// when a re-added dish takes over its old page.
		if _, err := tx.ExecContext(ctx, portableSQL(`
			UPDATE seo_item_routes SET slug = ?, slug_locked = ?, entity_id = ? WHERE restaurant_id = ? AND id = ?
		`), row.slug, boolToTinyint(row.slugLocked), row.entityID, restaurantID, row.id); err != nil {
			return err
		}
		if err := saveSeoItemRouteAlias(ctx, tx, restaurantID, row); err != nil {
			return err
		}
	}
	if also != nil {
		if err := also(tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, row := range updates {
		if row.previousSlug != "" && row.previousSlug != row.slug {
			log.Printf("[seo_item_slug_repair_v1] restaurant=%d route=%d locked=%t %s -> %s", restaurantID, row.id, row.slugLocked, seoItemPath(row.entityType, row.previousSlug), seoItemPath(row.entityType, row.slug))
		}
	}
	return nil
}

func lockSeoRouteRows(ctx context.Context, tx *sql.Tx, restaurantID int) error {
	rows, err := tx.QueryContext(ctx, portableSQL(`
		SELECT id FROM seo_item_routes WHERE restaurant_id = ? ORDER BY id ASC FOR UPDATE
	`), restaurantID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}
