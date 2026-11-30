package api

import (
	"encoding/json"
	"testing"

	"preactvillacarmen/internal/giftcards"
)

func TestDecodeGiftCardsBotArgsLenient(t *testing.T) {
	in := json.RawMessage(`{"action":"save_product","product_id":"1","product":{"name":"Menú","priceCents":"4000","stock":"","isActive":"true","menus":["Menú de grupo Level"],"menuIds":["3"],"seo":{"noindex":"false"},"conditionsMd":"- a\n- b"}}`)
	var a giftCardsBotArgs
	if err := decodeGiftCardsBotArgs(in, &a); err != nil {
		t.Fatalf("lenient decode failed: %v", err)
	}
	if a.ProductID != 1 || a.Product == nil || a.Product.PriceCents != 4000 || !a.Product.IsActive || a.Product.Stock != nil || len(a.Product.MenuIDs) != 1 || a.Product.MenuIDs[0] != 3 {
		t.Fatalf("unexpected decode: %+v / %+v", a, a.Product)
	}
	var b giftCardsBotArgs
	if err := decodeGiftCardsBotArgs(json.RawMessage(`{"action":"save_product","product":{"priceCents":{"x":1}}}`), &b); err == nil {
		t.Fatal("want an error for an object price")
	}
}

func TestDecodeGiftCardsBotArgsHolidayString(t *testing.T) {
	var a giftCardsBotArgs
	if err := decodeGiftCardsBotArgs(json.RawMessage(`{"action":"save_product","product":{"name":"X","holidayExceptions":""}}`), &a); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(a.Product.HolidayExceptions) != 0 {
		t.Fatalf("want no exceptions, got %v", a.Product.HolidayExceptions)
	}
}

func TestDecodeGiftCardsBotArgsObjectsAndStrings(t *testing.T) {
	var a giftCardsBotArgs
	in := json.RawMessage(`{"action":"save_product","product_id":1,"product":{"allowDateSelection":"false","maxPerOrder":"20","menuIds":[{"id":3,"name":"Level"}],"holidayExceptions":[{"date":"2026-12-25"}],"seo":"x","conditionsMd":"c"}}`)
	raw, err := decodeGiftCardsBotArgsRaw(in, &a)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if a.Product.MaxPerOrder != 20 || a.Product.AllowDateSelection || len(a.Product.MenuIDs) != 1 || a.Product.MenuIDs[0] != 3 || len(a.Product.HolidayExceptions) != 1 {
		t.Fatalf("unexpected: %+v", a.Product)
	}
	m, err := mergeGiftCardsBotProduct(giftcards.Product{Slug: "s", SEO: giftcards.SEO{Title: "T"}}, raw)
	if err != nil || m.SEO.Title != "T" || m.Slug != "s" || m.ConditionsMD != "c" {
		t.Fatalf("merge: %v %+v", err, m)
	}
}

func TestMergeGiftCardsBotProductKeepsOmittedFields(t *testing.T) {
	cur := giftcards.Product{ID: 1, Slug: "menu-grupo-level-1-persona", Name: "Menú de grupo Level · 1 persona", PriceCents: 4000, ConditionsMD: "- desde la compra", ImageURL: "https://cdn/x.webp", IsActive: true,
		Menus: []giftcards.MenuRef{{ID: 3, Name: "Level"}}, SEO: giftcards.SEO{Title: "T", JSONLDEnabled: true}}
	var a giftCardsBotArgs
	raw, err := decodeGiftCardsBotArgsRaw(json.RawMessage(`{"action":"save_product","product_id":1,"product":{"name":"Menú de grupo Level · 1 persona","conditionsMd":"- desde la fecha de compra"}}`), &a)
	if err != nil {
		t.Fatal(err)
	}
	m, err := mergeGiftCardsBotProduct(cur, raw)
	if err != nil {
		t.Fatal(err)
	}
	if m.Slug != cur.Slug || m.ConditionsMD != "- desde la fecha de compra" || m.ImageURL != cur.ImageURL || !m.IsActive || m.PriceCents != 4000 || m.SEO.Title != "T" || len(m.Menus) != 1 {
		t.Fatalf("merge lost fields: %+v", m)
	}
}
