package api

import (
	"encoding/json"
	"testing"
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
