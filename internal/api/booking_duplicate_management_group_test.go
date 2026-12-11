package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"preactvillacarmen/internal/sqldb"
)

// bo_booking_idempotent_create_v1: the identical-booking lookup compares
// every stored column null-safely and only inside the short dedup window,
// so a double submit returns the existing booking while a booking that
// differs in any field is still created.
func TestBoRecentIdenticalBookingQuery(t *testing.T) {
	booking := boNormalizedBooking{
		ReservationDate: "2026-12-26", ReservationTime: "14:15:00", PartySize: 5,
		CustomerName: "Cliente Prueba", ContactPhone: "600000000", ContactPhoneCountryCode: "34",
		Commentary: sql.NullString{String: "terraza", Valid: true},
	}
	cols := boBookingColumns(1, booking)
	if len(cols) != 26 {
		t.Fatalf("cols=%d want 26 (every inserted column)", len(cols))
	}

	defer func(prev sqldb.Dialect) { sqlDialect = prev }(sqlDialect)

	sqlDialect = sqldb.MySQL
	query, args := boRecentIdenticalBookingQuery(cols)
	if len(args) != len(cols) || strings.Count(query, "?") != len(cols) {
		t.Fatalf("mysql placeholders/args mismatch: %q args=%d", query, len(args))
	}
	for _, want := range []string{"customer_name <=> ?", "commentary <=> ?", "added_date >= NOW() - INTERVAL 120 SECOND"} {
		if !strings.Contains(query, want) {
			t.Fatalf("mysql query missing %q: %s", want, query)
		}
	}

	sqlDialect = sqldb.Postgres
	query, args = boRecentIdenticalBookingQuery(cols)
	if len(args) != len(cols) {
		t.Fatalf("pg args=%d want %d", len(args), len(cols))
	}
	for _, want := range []string{
		"reservation_date IS NOT DISTINCT FROM CAST($2 AS date)",
		"commentary IS NOT DISTINCT FROM CAST($9 AS text)",
		`"babyStrollers" IS NOT DISTINCT FROM CAST($12 AS integer)`,
		"added_date >= now() - make_interval(secs => 120)",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("pg query missing %q: %s", want, query)
		}
	}
}

// wa_bot_management_group_v1: a repeat verdict without same_topic /
// same_request evidence (Laya heads) only suppresses the group message
// while the handoff is fresh; a new request the next day is not a duplicate.
func TestBotRepeatVerdictTrusted(t *testing.T) {
	now := time.Date(2026, 12, 11, 11, 17, 0, 0, time.UTC)
	fresh := &botHandoffState{UpdatedAt: now.Add(-30 * time.Minute).UnixMilli()}
	stale := &botHandoffState{UpdatedAt: now.Add(-20 * time.Hour).UnixMilli()}
	jev := func(raw string) botPipelineDecision {
		return botPipelineDecision{Jev: json.RawMessage(raw)}
	}
	cases := []struct {
		name string
		d    botPipelineDecision
		h    *botHandoffState
		want bool
	}{
		{"evidence same_topic high, stale handoff", jev(`{"same_topic":0.9}`), stale, true},
		{"evidence same_request high, stale handoff", jev(`{"same_request":0.8}`), stale, true},
		{"evidence same_topic low", jev(`{"same_topic":0.1,"same_request":0.2}`), fresh, false},
		{"no evidence, fresh handoff (insisting)", jev(`{"intent":"menu_content"}`), fresh, true},
		{"no evidence, stale handoff (new request next day)", jev(`{"intent":"menu_content"}`), stale, false},
		{"no evidence, no handoff", botPipelineDecision{}, nil, false},
		{"empty jev, stale handoff", botPipelineDecision{}, stale, false},
	}
	for _, c := range cases {
		if got := botRepeatVerdictTrusted(c.d, c.h, now); got != c.want {
			t.Errorf("%s: trusted=%t want %t", c.name, got, c.want)
		}
	}
}

// wa_bot_management_group_v1: a request whose group message failed
// (group_sent=false) never dedups a later message.
func TestBotPipelineForwardedFactExcludesUnsent(t *testing.T) {
	store, err := newBotConversationStore(filepath.Join(t.TempDir(), "context.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	if err := store.AddManagementRequest(ctx, 1, "34600000001", "agent_contact", "aviso que sí salió", true); err != nil {
		t.Fatal(err)
	}
	if err := store.AddManagementRequest(ctx, 1, "34600000001", "agent_contact", "aviso que falló", false); err != nil {
		t.Fatal(err)
	}
	s := &Server{botConversation: store}
	fact := s.botPipelineForwardedFact(ctx, 1, "34600000001")
	if len(fact) != 1 || fact[0]["summary"] != "aviso que sí salió" {
		t.Fatalf("forwarded fact=%+v want only the sent request", fact)
	}
}

func TestBotForwardedResultParsing(t *testing.T) {
	if !botContactForwardedFromResult(`{"sent":true,"forwarded_to_management":true,"phone":"management_group"}`) {
		t.Fatal("forwarded send_contact not detected")
	}
	if botContactForwardedFromResult(`{"sent":true,"forwarded_to_management":false,"phone":"management_group"}`) {
		t.Fatal("failed group send reported as forwarded")
	}
	if !botManagementHandoffForwarded(`{"blocked":true,"forwarded":true}`) {
		t.Fatal("forwarded handoff not detected")
	}
	if botManagementHandoffForwarded(`{"blocked":true,"forwarded":false}`) {
		t.Fatal("failed handoff reported as forwarded")
	}
}
