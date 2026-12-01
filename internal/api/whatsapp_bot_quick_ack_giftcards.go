package api

import "strings"

const botQuickAckGiftCards = "Vale, lo miro ahora mismo."

var botQuickAckGiftCardsStems = []string{
	"tarjet", "regalo", "vc-", "canje", "descanj", "vendi", "vendim", "condicion", "festiv", "navid",
	"qa bot", "anula", "reenvi", "stock", "seo", "archiv", "borra", "dinero", "ingres", "bono", "vale regalo",
}

// botQuickAckIsGiftCards reports a gift-card topic in a (possibly sloppy,
// accent-less) message.
func botQuickAckIsGiftCards(text string) bool {
	t := botFoldText(text)
	for _, st := range botQuickAckGiftCardsStems {
		if strings.Contains(t, st) {
			return true
		}
	}
	return false
}
