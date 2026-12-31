package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// seoRegistry applies the planned changes like the database does, so a test
// can run several syncs in a row.
type seoRegistry struct {
	t    *testing.T
	rows []seoRouteRow
}

func (g *seoRegistry) apply(updates []seoRouteRow) {
	g.t.Helper()
	for _, update := range updates {
		for i := range g.rows {
			row := &g.rows[i]
			if update.previousSlug != "" {
				kept := []string{}
				for _, alias := range row.aliases {
					if alias != update.slug && alias != update.previousSlug {
						kept = append(kept, alias)
					}
				}
				row.aliases = kept
			}
			if row.id != update.id {
				if row.entityType == update.entityType && row.slug == update.slug {
					g.t.Fatalf("slug %s repeated in routes %d and %d", update.slug, row.id, update.id)
				}
				continue
			}
			row.slug, row.entityID, row.slugLocked = update.slug, update.entityID, update.slugLocked
			if update.previousSlug != "" && update.previousSlug != update.slug {
				row.aliases = append(row.aliases, update.previousSlug)
			}
		}
	}
}

// sync runs one request: the dishes in the carta and then the ones out of it.
// It returns how many rows it wrote.
func (g *seoRegistry) sync(live, off []seoItemSource) int {
	g.t.Helper()
	_, inserts, updates, usedKeys := seoItemRoutes(g.rows, live)
	g.apply(updates)
	for _, row := range inserts {
		row.id = int64(len(g.rows) + 1)
		g.rows = append(g.rows, row)
	}
	used := map[string]bool{}
	for _, key := range usedKeys {
		used[key] = true
	}
	for i := range g.rows {
		g.rows[i].active = used[seoRouteKey(g.rows[i].entityType, g.rows[i].entityID)]
	}
	g.saveSnapshots(live)
	sources := map[string]seoItemSource{}
	for _, source := range append(append([]seoItemSource{}, live...), off...) {
		sources[seoRouteKey(source.entityType, source.entityID)] = source
	}
	inactive := seoInactiveSlugRepairs(g.rows, sources)
	g.apply(inactive)
	return len(inserts) + len(updates) + len(inactive)
}

func (g *seoRegistry) saveSnapshots(live []seoItemSource) {
	for _, update := range seoItemSnapshotUpdates(g.rows, live) {
		for i := range g.rows {
			if g.rows[i].id == update.id {
				g.rows[i].snapshot, g.rows[i].nameKey = update.snapshot, update.nameKey
			}
		}
	}
}

func (g *seoRegistry) redirects() map[string]string {
	aliases := []seoRouteAlias{}
	for _, row := range g.rows {
		for _, alias := range row.aliases {
			aliases = append(aliases, seoRouteAlias{row.entityType, alias, row.id})
		}
	}
	out := map[string]string{}
	resolveSeoItemAliases(aliases, g.rows, out, nil)
	return out
}

func seoTestDish(id int64, name string) seoItemSource {
	return seoItemSource{entityType: seoItemTypeDish, entityID: id, name: name}
}

func seoTestRoute(id, dishID int64, slug string, active bool) seoRouteRow {
	return seoRouteRow{id: id, entityType: seoItemTypeDish, entityID: dishID, slug: slug, active: active}
}

const (
	seoTestCoctel     = "Cóctel de pulpo y patata revolcona con mayonesa de bogavante"
	seoTestCoctelSlug = "coctel-de-pulpo-y-patata-revolcona-con-mayonesa-de-bogavante"
	seoTestZambur     = "Zamburiñas a la plancha con panceta ibérica, en salsa de mango, yuzu y Hoissin."
	seoTestZamburSlug = "zamburinas-a-la-plancha-con-panceta-iberica-en-salsa-de-mango-yuzu"
)

func TestSeoItemRoutesWaitForARealName(t *testing.T) {
	g := &seoRegistry{t: t}
	for _, name := range []string{"", "  ", "...", "Nuevo plato", "New dish"} {
		if writes := g.sync([]seoItemSource{seoTestDish(1, name)}, nil); writes != 0 || len(g.rows) != 0 {
			t.Fatalf("%q created %+v", name, g.rows)
		}
	}
	g.sync([]seoItemSource{seoTestDish(1, "Calamar de playa")}, nil)
	if len(g.rows) != 1 || g.rows[0].slug != "calamar-de-playa" {
		t.Fatalf("rows=%+v", g.rows)
	}
	// Erasing the name later neither renames the page nor loses its content.
	before := g.rows[0].snapshot
	g.sync([]seoItemSource{seoTestDish(1, "")}, nil)
	if g.rows[0].slug != "calamar-de-playa" || g.rows[0].snapshot != before {
		t.Fatalf("rows=%+v", g.rows)
	}
}

func TestSeoItemRoutesRepairHalfTypedSlugs(t *testing.T) {
	cases := []struct{ stored, name, want string }{
		{"coctel-de", seoTestCoctel, seoTestCoctelSlug},
		{"zambur", seoTestZambur, seoTestZamburSlug},
		{"zambur-2", seoTestZambur, seoTestZamburSlug},
		{"plato", seoTestCoctel, seoTestCoctelSlug},
		{"plato-2", seoTestCoctel, seoTestCoctelSlug},
		{"arroz-del-senyoret", "Paella de marisco", "arroz-del-senyoret"}, // renamed
		{"arroz-del-senyoret", "Arroz", "arroz-del-senyoret"},             // being deleted
		{"pan", "P", "pan"},
	}
	for _, c := range cases {
		for _, active := range []bool{true, false} {
			row := seoTestRoute(1, 10, c.stored, active)
			// An earlier repair from a provisional name does not block this one.
			row.aliases = []string{"nuevo-plato"}
			g := &seoRegistry{t: t, rows: []seoRouteRow{row}}
			live, off := []seoItemSource{seoTestDish(10, c.name)}, []seoItemSource(nil)
			if !active {
				live, off = nil, live
			}
			g.sync(live, off)
			if g.rows[0].slug != c.want {
				t.Fatalf("%s active=%v -> %s, want %s", c.stored, active, g.rows[0].slug, c.want)
			}
			if c.stored != c.want && g.redirects()["/platos/"+c.stored] != "/platos/"+c.want {
				t.Fatalf("%s: redirects=%v", c.stored, g.redirects())
			}
			if g.redirects()["/platos/nuevo-plato"] != "/platos/"+c.want {
				t.Fatalf("%s: chained alias %v", c.stored, g.redirects())
			}
			if writes := g.sync(live, off); writes != 0 {
				t.Fatalf("%s active=%v: the second sync wrote %d rows", c.stored, active, writes)
			}
		}
	}
}

// A dish typed little by little, with a sync in every pause.
func TestSeoItemRoutesFollowTheNameWhileTyping(t *testing.T) {
	g := &seoRegistry{t: t}
	for _, name := range []string{"", "Za", "Zambur", "Zamburiñas a la", seoTestZambur} {
		g.sync([]seoItemSource{seoTestDish(1, name)}, nil)
	}
	if len(g.rows) != 1 || g.rows[0].slug != seoTestZamburSlug {
		t.Fatalf("rows=%+v", g.rows)
	}
	want := map[string]string{}
	for _, old := range []string{"za", "zambur", "zamburinas-a-la"} {
		want["/platos/"+old] = "/platos/" + seoTestZamburSlug
	}
	if got := g.redirects(); !reflect.DeepEqual(got, want) {
		t.Fatalf("redirects=%v", got)
	}
}

func TestSeoInactiveRepairOfADeletedDishUsesItsSnapshot(t *testing.T) {
	row := seoTestRoute(1, 10, "zambur", false)
	row.snapshot = encodeSeoItemSnapshot(seoTestDish(10, seoTestZambur))
	g := &seoRegistry{t: t, rows: []seoRouteRow{row}}
	g.sync(nil, nil)
	if g.rows[0].slug != seoTestZamburSlug {
		t.Fatalf("slug=%s", g.rows[0].slug)
	}
}

func TestNewSeoItemSlugLimit(t *testing.T) {
	name := "Coctel de pulpo y langostino con mayonesa de bogavante y rochos y falso caviar de gambón."
	published := "coctel-de-pulpo-y-langostino-con-mayonesa-de-bogavante-y-rochos-y"
	for _, c := range []struct{ name, want string }{
		{name, strings.TrimSuffix(published, "-y")},
		{"Carrillada al vino tinto cocinada a baja temperatura en el horno, sobre la parrilla de brasa", "carrillada-al-vino-tinto-cocinada-a-baja-temperatura-en-el-horno"},
		{"Arroz con", "arroz-con"}, // not cut by the limit
	} {
		got := newSeoItemSlug(c.name)
		if got != c.want || len(got) > seoItemSlugLimit {
			t.Fatalf("%q -> %s", c.name, got)
		}
	}
	// A route already published with the connector keeps its URL...
	for _, active := range []bool{true, false} {
		g := &seoRegistry{t: t, rows: []seoRouteRow{seoTestRoute(1, 10, published, active)}}
		if active {
			g.sync([]seoItemSource{seoTestDish(10, name)}, nil)
		} else {
			g.sync(nil, []seoItemSource{seoTestDish(10, name)})
		}
		if g.rows[0].slug != published || len(g.rows[0].aliases) != 0 {
			t.Fatalf("active=%v rows=%+v", active, g.rows)
		}
	}
	// ...and a dish added again with the same name gets it back.
	g := &seoRegistry{t: t, rows: []seoRouteRow{seoTestRoute(1, 10, published, false)}}
	g.sync([]seoItemSource{seoTestDish(11, name)}, nil)
	if len(g.rows) != 1 || g.rows[0].entityID != 11 || g.rows[0].slug != published {
		t.Fatalf("rows=%+v", g.rows)
	}
	// Two different names that are cut to the same text are two pages.
	g = &seoRegistry{t: t}
	base := "Coctel de pulpo y langostino con mayonesa de bogavante y rochos "
	live := []seoItemSource{seoTestDish(1, base+"y falso caviar"), seoTestDish(2, base+"con falso caviar"), seoTestDish(3, base+"y falso caviar")}
	g.sync(live, nil)
	if len(g.rows) != 2 || g.rows[1].slug != g.rows[0].slug+"-2" {
		t.Fatalf("rows=%+v", g.rows)
	}
	if writes := g.sync(live, nil); writes != 0 {
		t.Fatalf("second sync wrote %d rows: %+v", writes, g.rows)
	}
}

// Regression of 3749286: a repeated name takes a numeric suffix and the route
// was renamed again in every request (-2, -3...).
func TestSeoItemRoutesRepeatedNamesAreStable(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("arroz meloso ", 6)) // over 72, under 90
	for _, name := range []string{"Arroz a banda", seoTestZambur, long} {
		words := seoItemWords(name)
		g := &seoRegistry{t: t, rows: []seoRouteRow{
			seoTestRoute(1, 10, newSeoItemSlug(name), true),
			seoTestRoute(2, 11, words[:8], true),
			seoTestRoute(3, 12, words[:7]+"-2", false),
			seoTestRoute(4, 13, words[:6], false),
		}}
		live := []seoItemSource{seoTestDish(10, name), seoTestDish(11, name), seoTestDish(14, name)}
		off := []seoItemSource{seoTestDish(12, name+"\nvariante"), seoTestDish(13, name)}
		for run := 1; run <= 4; run++ {
			writes := g.sync(live, off)
			if run > 1 && writes != 0 {
				t.Fatalf("%s: run %d wrote %d rows: %+v", name, run, writes, g.rows)
			}
		}
		// The dishes leave the carta: the pages that redirected to the live one
		// are repaired once.
		g.sync(nil, append(live, off...))
		if writes := g.sync(nil, append(live, off...)); writes != 0 {
			t.Fatalf("%s: off run wrote %d rows: %+v", name, writes, g.rows)
		}
	}
}

// A repair never takes a URL that redirects to another page.
func TestSeoItemRoutesDoNotTakeAnotherRouteAlias(t *testing.T) {
	first := seoTestRoute(1, 10, "arroz-de-la-casa", true)
	first.aliases, first.slugLocked = []string{"arroz-negro"}, true
	g := &seoRegistry{t: t, rows: []seoRouteRow{first, seoTestRoute(2, 11, "arroz-ne", true)}}
	g.sync([]seoItemSource{seoTestDish(10, "Arroz de la casa"), seoTestDish(11, "Arroz negro")}, nil)
	if g.rows[1].slug != "arroz-negro-2" || g.redirects()["/platos/arroz-negro"] != "/platos/arroz-de-la-casa" {
		t.Fatalf("rows=%+v redirects=%v", g.rows, g.redirects())
	}
}

func TestSeoManualSlugIsKeptAndRedirects(t *testing.T) {
	g := &seoRegistry{t: t, rows: []seoRouteRow{seoTestRoute(1, 10, "zambur", true), seoTestRoute(2, 11, "calamar", true)}}
	edit := func(routeID int64, slug string) error {
		updates, err := seoManualSlugChange(g.rows, routeID, slug)
		g.apply(updates)
		return err
	}
	for _, slug := range []string{"Zambu", "Zamburiñas mango", "Zambu"} {
		if err := edit(1, slug); err != nil {
			t.Fatal(err)
		}
	}
	// Back to an old slug: every other one points straight at it, no loop.
	want := map[string]string{"/platos/zambur": "/platos/zambu", "/platos/zamburinas-mango": "/platos/zambu"}
	if got := g.redirects(); !reflect.DeepEqual(got, want) {
		t.Fatalf("redirects=%v", got)
	}
	// Locked: neither in the carta nor out of it is it repaired.
	calamar := seoTestDish(11, "Calamar")
	g.sync([]seoItemSource{seoTestDish(10, seoTestZambur), calamar}, nil)
	g.sync([]seoItemSource{calamar}, []seoItemSource{seoTestDish(10, seoTestZambur)})
	if g.rows[0].slug != "zambu" {
		t.Fatalf("slug=%s", g.rows[0].slug)
	}
	if err := edit(2, "zambu"); !errors.Is(err, errSeoSlugInUse) {
		t.Fatalf("live slug: %v", err)
	}
	if err := edit(2, "zambur"); !errors.Is(err, errSeoSlugInUse) {
		t.Fatalf("alias of another route: %v", err)
	}
	if err := edit(99, "otro"); !errors.Is(err, errSeoRouteNotFound) {
		t.Fatalf("missing route: %v", err)
	}
}

// The 301 waits for the build that contains the new page.
func TestSeoLiveIndexHoldsTheRedirectUntilThePageExists(t *testing.T) {
	dir := t.TempDir()
	addPage := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path, "index.html"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := &seoLiveSnapshot{redirects: map[string]string{"/platos/zambur": "/platos/zamburinas", "/platos/nuevo-plato": "/menu/menu-del-dia"}}
	handler := newSeoLiveIndex(dir, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }),
		func(*http.Request) (*seoLiveSnapshot, error) { return snapshot, nil }, nil, nil)
	expect := func(path string, status int, location string) {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != status || !strings.HasSuffix(rec.Header().Get("Location"), location) {
			t.Fatalf("%s = %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
	}
	for _, page := range []string{"platos/zambur", "en/platos/zambur", "platos/nuevo-plato"} {
		addPage(page)
	}
	expect("/platos/zambur", http.StatusOK, "")
	expect("/en/platos/zambur", http.StatusOK, "")
	expect("/platos/nuevo-plato", http.StatusMovedPermanently, "/menu/menu-del-dia")
	addPage("platos/zamburinas")
	expect("/platos/zambur", http.StatusMovedPermanently, "/platos/zamburinas")
	expect("/en/platos/zambur", http.StatusOK, "")
	addPage("en/platos/zamburinas")
	expect("/en/platos/zambur", http.StatusMovedPermanently, "/en/platos/zamburinas")
}
