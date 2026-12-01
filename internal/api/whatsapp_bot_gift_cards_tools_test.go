package api

import (
	"strings"
	"testing"
)

func TestManageGiftCardsPrivilegedOnly(t *testing.T) {
	if !botPrivilegedControlToolNames["manage_gift_cards"] {
		t.Fatal("manage_gift_cards must be a privileged-only tool (refused in normal chats)")
	}
	for _, d := range botToolDefsPrivilegedControl() {
		if d.Name == "manage_gift_cards" {
			desc := strings.ToLower(d.Description)
			for _, w := range []string{"tarjetas regalo", "gift card", "vales", "canje", "qr"} {
				if !strings.Contains(desc, w) {
					t.Errorf("description must mention %q", w)
				}
			}
			return
		}
	}
	t.Fatal("manage_gift_cards not registered in the privileged catalog")
}

func TestManageGiftCardsWritesNeedProposal(t *testing.T) {
	for _, a := range []string{"save_product", "set_product_active", "redeem", "unredeem", "void_card", "void_order", "resend"} {
		if !botGiftCardsWriteActions[a] {
			t.Errorf("%s must go through propose+OK", a)
		}
	}
	for _, a := range []string{"list_products", "get_product", "stats", "card_status", "search_orders", "holidays"} {
		if botGiftCardsWriteActions[a] {
			t.Errorf("%s is a read", a)
		}
	}
}

func TestAdminCatalogGiftHint(t *testing.T) {
	for _, q := range []string{"tarjeta regalo", "gift", "vale", "canje", "QR", "tarjetas"} {
		if !forkyGiftQuery(q) {
			t.Errorf("%q should hint manage_gift_cards", q)
		}
	}
	if forkyGiftQuery("reservas") || forkyGiftQuery("") {
		t.Error("non-gift query must not hint")
	}
}
