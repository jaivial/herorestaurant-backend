package api

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Coordination id: wa_bot_gift_cards_v1 (write_intent) - QA prod 2026-12-01:
// "pasa las condiciones d la d grupo" (a question) made the model COPY the
// conditions onto another product; privileged chats write directly, so a
// write must be backed by a user message that asks for a change (or confirms).

var botWriteIntentStems = []string{
	"camb", "kmb", "pon", "quit", "activ", "desactiv", "crea", "crear", "canje", "descanje", "deshaz", "anul",
	"reenvi", "mand", "envi", "borr", "elimin", "archiv", "sub", "baj", "anad", "agreg", "edit", "modific",
	"actualiz", "dej", "haz", "hacer", "valg", "aplic", "guard", "restaur", "vuelv", "reviert", "revert",
	"sustitu", "reemplaz", "renombr", "ajust", "fij", "marc", "rebaj", "increment", "habilit", "deshabilit",
	"permit", "prohib", "excluy", "inclu",
}

var botWriteIntentWords = map[string]bool{
	"si": true, "ok": true, "okey": true, "vale": true, "dale": true, "adelante": true, "confirmo": true,
	"venga": true, "claro": true, "perfecto": true, "hecho": true, "yes": true,
}

func botFoldText(s string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// botTextHasWriteIntent: does the user's message ask for (or confirm) a change?
func botTextHasWriteIntent(text string) bool {
	for _, w := range strings.FieldsFunc(botFoldText(text), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if botWriteIntentWords[w] {
			return true
		}
		for _, st := range botWriteIntentStems {
			if strings.HasPrefix(w, st) {
				return true
			}
		}
	}
	return false
}
