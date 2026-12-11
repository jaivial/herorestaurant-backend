package api

import (
	"testing"
	"time"
)

func TestBotAnalyzeDuplicateHistory(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	forwardedAt := now.Add(-26 * time.Hour)
	handoff := &botHandoffState{Topic: "reserva para el sabado a las 14:00 para 4 personas", Reason: "human", UpdatedAt: forwardedAt.UnixMilli()}
	forwarded := []botManagementRequest{{ID: 1, Reason: "human", Summary: "reserva sabado 14:00 4 personas", GroupSent: true, CreatedAt: forwardedAt.UnixMilli()}}
	history := []botDupHistoryMessage{
		{ID: "a1", FromMe: false, At: forwardedAt.Add(-time.Minute), Text: "Hola, quiero reservar el sabado a las 14:00 para 4 personas"},
		{ID: "a2", FromMe: true, At: forwardedAt, Text: "El equipo ya tiene su solicitud"},
	}
	cases := []struct {
		name    string
		current string
		history []botDupHistoryMessage
		want    bool
		reason  string
	}{
		{"insistence next day", "Hola, alguna novedad de mi solicitud?", history, true, "insistence"},
		{"restated identical", "quiero reservar el sabado a las 14:00 para 4 personas", history, true, "restated"},
		{"new request next day", "Buenas, esta vez es para celebrar un cumpleanos con tarta y flores en la terraza", history, false, "different_topic"},
		{"changed people is new data", "Al final seremos 6 personas en vez de las de antes", history, false, "new_data"},
		{"changed time is new data", "Podemos moverlo a las 15:30?", history, false, "new_data"},
		{"different question", "Teneis parking cerca del restaurante?", history, false, "different_topic"},
		{"detailed dissimilar", "Mi madre usa silla de ruedas y necesitamos acceso sin escalones y una mesa amplia junto a la ventana", history, false, "no_duplicate_evidence"},
	}
	for _, c := range cases {
		ev := botAnalyzeDuplicateHistory(c.current, handoff, forwarded, c.history, "cur", now)
		if ev.Duplicate != c.want || ev.Reason != c.reason {
			t.Errorf("%s: got duplicate=%t reason=%s, want %t/%s", c.name, ev.Duplicate, ev.Reason, c.want, c.reason)
		}
	}

	// Manual staff reply after the forward: next customer message is new.
	botRememberOutboundID("bot1")
	withStaff := append(append([]botDupHistoryMessage{}, history...),
		botDupHistoryMessage{ID: "staff1", FromMe: true, At: forwardedAt.Add(time.Hour), Text: "Perfecto, queda confirmado por aqui"})
	ev := botAnalyzeDuplicateHistory("quiero reservar el sabado a las 14:00 para 4 personas", handoff, forwarded, withStaff, "cur", now)
	if ev.Duplicate || ev.Reason != "staff_replied" {
		t.Errorf("staff replied: got %+v", ev)
	}
	// Bot's own outbound echo does not count as staff.
	withBot := append(append([]botDupHistoryMessage{}, history...),
		botDupHistoryMessage{ID: "bot1", FromMe: true, At: forwardedAt.Add(time.Hour), Text: "El equipo ya tiene su solicitud"})
	ev = botAnalyzeDuplicateHistory("alguna novedad?", handoff, forwarded, withBot, "cur", now)
	if !ev.Duplicate {
		t.Errorf("bot echo: got %+v", ev)
	}
	// No history evidence at all: never suppress by default.
	ev = botAnalyzeDuplicateHistory("Hola, queria preguntar una cosa", nil, nil, nil, "cur", now)
	if ev.Duplicate {
		t.Errorf("no evidence: got %+v", ev)
	}
}

func TestBotParseEvolutionHistory(t *testing.T) {
	raw := `{"messages":{"records":[
		{"key":{"id":"m2","remoteJid":"34600000000@s.whatsapp.net","fromMe":true},"messageTimestamp":1765454400,"message":{"conversation":"respuesta"}},
		{"key":{"id":"m1","remoteJid":"34600000000@s.whatsapp.net","fromMe":false},"messageTimestamp":"1765450800000","message":{"extendedTextMessage":{"text":"pregunta"}}},
		{"key":{"id":"old","fromMe":false},"messageTimestamp":1700000000,"message":{"conversation":"viejo"}}
	]}}`
	msgs, ok := botParseEvolutionHistory(raw, time.Unix(1765400000, 0))
	if !ok || len(msgs) != 2 {
		t.Fatalf("parse: ok=%t len=%d", ok, len(msgs))
	}
	if msgs[0].ID != "m1" || msgs[1].ID != "m2" || !msgs[1].FromMe {
		t.Fatalf("order/fromMe: %+v", msgs)
	}
	if _, ok := botParseEvolutionHistory("not json", time.Now()); ok {
		t.Fatal("bad json must fail")
	}
	// Bare array shape.
	msgs, ok = botParseEvolutionHistory(`[{"key":{"id":"x","fromMe":false},"messageTimestamp":1765454400,"message":{"conversation":"hola"}}]`, time.Unix(1765400000, 0))
	if !ok || len(msgs) != 1 {
		t.Fatalf("array shape: ok=%t len=%d", ok, len(msgs))
	}
}
