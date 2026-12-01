package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"preactvillacarmen/internal/giftcards"
)

func TestDecodeGiftCardsBotArgsItemWrapper(t *testing.T) {
	var a giftCardsBotArgs
	in := json.RawMessage(`{"action":"save_product","product":{"name":"QA","menuIds":{"item":"1"},"holidayExceptions":{"item":["2026-12-31"]}}}`)
	if err := decodeGiftCardsBotArgs(in, &a); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(a.Product.MenuIDs) != 1 || a.Product.MenuIDs[0] != 1 || len(a.Product.HolidayExceptions) != 1 {
		t.Fatalf("unexpected: %+v", a.Product)
	}
}

func TestBotGiftCardsHolidaySummary(t *testing.T) {
	var m giftCardsBotArgs
	if err := decodeGiftCardsBotArgs(json.RawMessage(`{"action":"save_product","product":{"name":"Q","menus":[{"id":"2","name":"Med"}]}}`), &m); err != nil || len(m.Product.Menus) != 1 || m.Product.Menus[0].ID != 2 {
		t.Fatalf("menus string id: %v %+v", err, m.Product)
	}
	if s := botGiftCardsHolidaySummary(&giftcards.Product{AllowHolidays: false, HolidayExceptions: []string{"2026-12-31"}}); !strings.Contains(s, "salvo 2026-12-31") {
		t.Fatal(s)
	}
	if s := botGiftCardsHolidaySummary(&giftcards.Product{AllowHolidays: true}); !strings.Contains(s, "TODOS") {
		t.Fatal(s)
	}
}

func TestBotGiftCardsUnknownActionIsNotUnauthorized(t *testing.T) {
	s := &Server{}
	out, _ := s.botToolManageGiftCards(t.Context(), 1, botWebhookMessage{}, json.RawMessage(`{"action":"fly"}`))
	if !strings.Contains(out, "acción no válida") {
		t.Fatalf("got %s", out)
	}
}

func TestBotPrivilegedAuthCache(t *testing.T) {
	botPrivilegedAuthRemember(9, "g", "a")
	if !botPrivilegedAuthCached(9, "g", "a") || botPrivilegedAuthCached(9, "g", "b") {
		t.Fatal("cache")
	}
	botPrivilegedAuthSeen.Store(botPrivilegedAuthKey(9, "g", "a"), time.Now().Add(-4*time.Minute))
	if botPrivilegedAuthCached(9, "g", "a") {
		t.Fatal("expired entry still valid")
	}
}
