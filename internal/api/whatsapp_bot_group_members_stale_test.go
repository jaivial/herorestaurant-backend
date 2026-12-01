package api

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDecodeGiftCardsBotArgsMenusWrapper(t *testing.T) {
	var a giftCardsBotArgs
	if err := decodeGiftCardsBotArgs(json.RawMessage(`{"action":"save_product","product":{"name":"Q","menus":{"item":{"id":"3","name":"Level"}}}}`), &a); err != nil || len(a.Product.Menus) != 1 || a.Product.Menus[0].ID != 3 {
		t.Fatalf("menus wrapper: %v %+v", err, a.Product)
	}
}

func TestBotGroupMembersStaleIfError(t *testing.T) {
	m := newBotGroupMembers()
	m.phones["34600000000"] = struct{}{}
	botGroupMembersRememberGood("i|g", m)
	if got, ok := botGroupMembersLastGood("i|g"); !ok || !botGroupSenderInMembers(got, "34600000000@s.whatsapp.net") {
		t.Fatal("want last good list")
	}
	botGroupMembersGoodMu.Lock()
	botGroupMembersGoodByKey["i|g"] = botGroupMembersGood{members: m, at: time.Now().Add(-2 * time.Hour)}
	botGroupMembersGoodMu.Unlock()
	if _, ok := botGroupMembersLastGood("i|g"); ok {
		t.Fatal("stale beyond 1h must not be used")
	}
}
