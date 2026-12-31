package api

import "testing"

func TestIncompleteSeoSlugInANewRoute(t *testing.T) {
	cases := []struct {
		stored, name string
		want         bool
	}{
		{"fide", "Fideuá de pescado", true},
		{"fideg", "Fideuá de secreto con setas", true},
		{"fude", "Fideuá de secreto y ajetes", true},
		{"fideua-de", "Fideuá de pescado", true},
		{"elige", "Elige tu lasaña artesanal favorita", true},
		{"fideua-de-pescado", "Fideuá de pescado", false},
		{"fideua-de-pescado-2", "Fideuá de pescado", false},
		{"arroz-a-banda", "Arroz del senyoret", false}, // renamed: keeps its URL
	}
	for _, c := range cases {
		row := seoRouteRow{id: 1, entityType: seoItemTypeDish, slug: c.stored}
		if got := newSeoSlugOwners([]seoRouteRow{row}).incomplete(row, c.name); got != c.want {
			t.Fatalf("%s/%q = %v", c.stored, c.name, got)
		}
	}
}

func TestSeoItemRoutesRepairsHalfTypedSlug(t *testing.T) {
	existing := []seoRouteRow{{id: 7, entityType: seoItemTypeDish, entityID: 1031, slug: "fide", active: true}}
	sources := []seoItemSource{{entityType: seoItemTypeDish, entityID: 1031, name: "Fideuá de pescado"}}
	routes, _, updates, _ := seoItemRoutes(existing, sources)
	if len(updates) != 1 || updates[0].slug != "fideua-de-pescado" || updates[0].previousSlug != "fide" {
		t.Fatalf("updates=%+v", updates)
	}
	if routes[0].Path != "/platos/fideua-de-pescado" {
		t.Fatalf("path=%s", routes[0].Path)
	}
}

func TestResolveSeoItemAliases(t *testing.T) {
	rows := []seoRouteRow{
		{id: 1, entityType: seoItemTypeDish, slug: "fideua-de-pescado", active: true},
		{id: 2, entityType: seoItemTypeDish, slug: "old-dish"},
	}
	aliases := []seoRouteAlias{{seoItemTypeDish, "fide", 1}, {seoItemTypeDish, "olddi", 2}, {seoItemTypeDish, "ghost", 99}}
	redirects := map[string]string{}
	gone := resolveSeoItemAliases(aliases, rows, redirects, nil)
	// Coordination id: seo_item_persistent_pages_v1 - an unpublished route keeps
	// its page, so its alias 301s to it; only a missing route row is gone.
	if redirects["/platos/fide"] != "/platos/fideua-de-pescado" || redirects["/platos/olddi"] != "/platos/old-dish" || len(gone) != 1 {
		t.Fatalf("redirects=%v gone=%v", redirects, gone)
	}
}
