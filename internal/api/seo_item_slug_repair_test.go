package api

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"

	"preactvillacarmen/internal/sqldb"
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

// seoTestRoute is a route published long ago.
func seoTestRoute(id, dishID int64, slug string, active bool) seoRouteRow {
	return seoRouteRow{id: id, entityType: seoItemTypeDish, entityID: dishID, slug: slug, active: active, age: 48 * time.Hour}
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
		{"flautas-de-ajo", "Flautas de ajoarriero con miel", "flautas-de-ajoarriero-con-miel"},
		{"tortitas-co", "Tortitas con sirope de dulce de leche y nata", "tortitas-con-sirope-de-dulce-de-leche-y-nata"},
		{"macedonia-de-frutas-naturales-con", "Macedonia de frutas naturales con yogur", "macedonia-de-frutas-naturales-con-yogur"},
		{"plato", seoTestCoctel, seoTestCoctelSlug},
		{"arroz-del-senyoret", "Paella de marisco", "arroz-del-senyoret"}, // renamed
		{"arroz-del-senyoret", "Arroz", "arroz-del-senyoret"},             // being deleted
		{"pan", "P", "pan"},
		// A finished URL survives a longer or different name.
		{"paella", "Paella valenciana", "paella"},
		{"flan", "Tarta de queso", "flan"},
		{"cono", "Cono crujiente de pollo", "cono"},
		{"calamar", "Calamar de playa", "calamar"},
		{"chivas-12", "Chivas 18", "chivas-12"},
		{"rioja-20", "Rioja 21", "rioja-20"},
		{"rioja-20", "Rioja 2019", "rioja-20"},
		{"plato-12", "Plato 18", "plato-12"},
		// Nor does the plural.
		{"croqueta", "Croquetas de jamón", "croqueta"},
		{"calamar", "Calamares a la romana", "calamar"},
		{"arroz-con-gamba", "Arroz con gambas", "arroz-con-gamba"},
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

// A new route follows the name for 24 hours; after that its URL is published.
func TestSeoItemRoutesTypingWindow(t *testing.T) {
	cases := []struct{ stored, name, want string }{
		{"paella", "Paella valenciana", "paella-valenciana"},
		{"flan", "Tarta de queso", "tarta-de-queso"},
		{"chivas-12", "Chivas 18", "chivas-12"},
		{"croqueta", "Croquetas de jamón", "croquetas-de-jamon"},
		{"zambur", seoTestZambur, seoTestZamburSlug},
	}
	for _, c := range cases {
		for _, active := range []bool{true, false} {
			for _, age := range []time.Duration{24*time.Hour - time.Second, 24 * time.Hour} {
				want := c.want
				if age == 24*time.Hour && c.stored != "zambur" {
					want = c.stored
				}
				row := seoTestRoute(1, 10, c.stored, active)
				row.age = age
				g := &seoRegistry{t: t, rows: []seoRouteRow{row}}
				live, off := []seoItemSource{seoTestDish(10, c.name)}, []seoItemSource(nil)
				if !active {
					live, off = nil, live
				}
				g.sync(live, off)
				if g.rows[0].slug != want {
					t.Fatalf("%s age=%v active=%v -> %s, want %s", c.stored, age, active, g.rows[0].slug, want)
				}
			}
		}
	}
}

// The number is a collision suffix only when another route has the plain slug
// and the name does not go on with a number.
func TestSeoSlugNumberOfACollision(t *testing.T) {
	cases := []struct{ other, stored, name, want string }{
		{"zambur", "zambur-2", seoTestZambur, seoTestZamburSlug},
		{"plato", "plato-2", seoTestCoctel, seoTestCoctelSlug},
		{"pan", "zambur-2", seoTestZambur, "zambur-2"},
		{"chivas", "chivas-12", "Chivas 18", "chivas-12"},
	}
	for _, c := range cases {
		other := seoTestRoute(1, 10, c.other, true)
		other.slugLocked = true
		g := &seoRegistry{t: t, rows: []seoRouteRow{other, seoTestRoute(2, 11, c.stored, true)}}
		live := []seoItemSource{seoTestDish(10, "Otro plato"), seoTestDish(11, c.name)}
		g.sync(live, nil)
		if g.rows[1].slug != c.want {
			t.Fatalf("%s -> %s, want %s", c.stored, g.rows[1].slug, c.want)
		}
		if writes := g.sync(live, nil); writes != 0 {
			t.Fatalf("%s: second sync wrote %d rows", c.stored, writes)
		}
	}
}

// The first algorithm split the accented words; a whole slug over the current
// limit is a correct URL.
func TestSeoItemRoutesRepairFirstAlgorithmSlugs(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("arroz meloso ", 6))
	for _, c := range []struct{ stored, name, want string }{
		{"c-ctel-de-pulpo", "Cóctel de pulpo", "coctel-de-pulpo"},
		{seoItemWords(long), long, seoItemWords(long)},
	} {
		g := &seoRegistry{t: t, rows: []seoRouteRow{seoTestRoute(1, 10, c.stored, true)}}
		g.sync([]seoItemSource{seoTestDish(10, c.name)}, nil)
		if g.rows[0].slug != c.want {
			t.Fatalf("%s -> %s", c.stored, g.rows[0].slug)
		}
	}
}

// seoRowsDB answers the registry query with one route and any other with none.
type seoRowsDB struct{ route []driver.Value }

func (d seoRowsDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d seoRowsDB) Driver() driver.Driver                        { return nil }
func (d seoRowsDB) Prepare(string) (driver.Stmt, error)          { return nil, driver.ErrSkip }
func (d seoRowsDB) Begin() (driver.Tx, error)                    { return nil, driver.ErrSkip }
func (d seoRowsDB) Close() error                                 { return nil }
func (d seoRowsDB) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM seo_item_routes") {
		return &seoRowsResult{columns: len(d.route), rows: [][]driver.Value{d.route}}, nil
	}
	return &seoRowsResult{columns: 3}, nil
}

type seoRowsResult struct {
	columns int
	rows    [][]driver.Value
}

func (r *seoRowsResult) Columns() []string { return make([]string, r.columns) }
func (r *seoRowsResult) Close() error      { return nil }
func (r *seoRowsResult) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

func TestLoadSeoRouteRowsWithoutCreationDate(t *testing.T) {
	previous := sqlDialect
	defer SetSQLDialect(previous)
	for _, dialect := range []sqldb.Dialect{sqldb.MySQL, sqldb.Postgres} {
		SetSQLDialect(dialect)
		for _, c := range []struct {
			seconds driver.Value
			want    string
		}{{nil, "paella"}, {int64(60), "paella-valenciana"}} {
			db := sql.OpenDB(seoRowsDB{route: []driver.Value{int64(1), "dish", int64(10), "paella", int64(0), "", "", int64(1), "", "", "", c.seconds}})
			rows, err := loadSeoRouteRowsFrom(context.Background(), db, 1)
			db.Close()
			if err != nil || len(rows) != 1 {
				t.Fatalf("dialect=%v seconds=%v rows=%+v err=%v", dialect, c.seconds, rows, err)
			}
			g := &seoRegistry{t: t, rows: rows}
			g.sync([]seoItemSource{seoTestDish(10, "Paella valenciana")}, nil)
			if g.rows[0].slug != c.want {
				t.Fatalf("dialect=%v seconds=%v -> %s, want %s", dialect, c.seconds, g.rows[0].slug, c.want)
			}
		}
	}
}

func TestRetrySeoWrite(t *testing.T) {
	deadlock := &mysql.MySQLError{Number: 1213}
	for _, c := range []struct {
		name  string
		err   error
		fails int
		calls int
		ok    bool
	}{
		{"mysql deadlock", deadlock, 2, 3, true},
		{"pg deadlock", &pgconn.PgError{Code: "40P01"}, 1, 2, true},
		{"always", deadlock, 100, seoWriteAttempts, false},
		{"another error", errSeoSlugInUse, 100, 1, false},
	} {
		calls := 0
		err := retrySeoWrite(context.Background(), sqldb.IsDeadlock, func() error {
			if calls++; calls <= c.fails {
				return c.err
			}
			return nil
		})
		if calls != c.calls || (err == nil) != c.ok {
			t.Fatalf("%s: calls=%d err=%v", c.name, calls, err)
		}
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

// An alias older than the build has no HTML: its 301 is in the image. After a
// second change it keeps going to the page of the image, not to a 404.
func TestSeoLiveIndexImageDecidesForAnOlderAlias(t *testing.T) {
	dir := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("404.html", "404")
	write("seo-routes.json", `{"redirects":{"/platos/a":"/platos/b"}}`)
	write("platos/b/index.html", "b")
	write("en/platos/b/index.html", "b")
	snapshot := &seoLiveSnapshot{redirects: map[string]string{"/platos/a": "/platos/c", "/platos/b": "/platos/c"}}
	expect := func(path string, status int, location string) {
		t.Helper()
		handler := newSeoLiveIndex(dir, SPAHandler(dir), func(*http.Request) (*seoLiveSnapshot, error) { return snapshot, nil }, nil, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != status || rec.Header().Get("Location") != location {
			t.Fatalf("%s = %d %q", path, rec.Code, rec.Header().Get("Location"))
		}
	}
	for _, lang := range []string{"", "/en"} {
		expect(lang+"/platos/a", http.StatusMovedPermanently, lang+"/platos/b")
		expect(lang+"/platos/b", http.StatusOK, "")
	}
	// The next build has the new page and both URLs go straight to it.
	write("seo-routes.json", `{"redirects":{"/platos/a":"/platos/c","/platos/b":"/platos/c"}}`)
	write("platos/c/index.html", "c")
	write("en/platos/c/index.html", "c")
	for _, lang := range []string{"", "/en"} {
		expect(lang+"/platos/a", http.StatusMovedPermanently, lang+"/platos/c")
		expect(lang+"/platos/b", http.StatusMovedPermanently, lang+"/platos/c")
		expect(lang+"/platos/c", http.StatusOK, "")
	}
}
