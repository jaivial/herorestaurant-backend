package api

import (
	"context"
	"testing"
)

func TestBotQuickAckGiftCardsNeutral(t *testing.T) {
	s := &Server{}
	for _, m := range []string{"cuanto dinero emos echo", "kmbia el precio d la qa bot a 45", "la vc-qabt-001 sta usada?", "q tarjetas d regalo ai", "cuantas vendims"} {
		if got := s.botQuickAckText(context.Background(), 1, botWebhookMessage{Text: m}); got != botQuickAckGiftCards {
			t.Errorf("%q → %q", m, got)
		}
	}
	if botQuickAckIsGiftCards("tienes mesa el sabado") {
		t.Error("reservation message must not use the gift-card ack")
	}
}
