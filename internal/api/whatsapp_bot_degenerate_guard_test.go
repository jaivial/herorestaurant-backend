package api

import (
	"context"
	"strings"
	"testing"
)

func TestBotTextDegenerate(t *testing.T) {
	cases := map[string]bool{
		strings.Repeat("Tarjets ", 40):                                              true,
		"Vale. Menú decenter MakeNeog neste. Wow. Wow. Wow. Wow. Wow. Wow. W":       true,
		"Solo hay una tarjeta activa: «Menú de grupo Level · 1 persona», 40 €.":     false,
		"- Menú del día\n- Menú fin de semana\n- Menú de grupos\n- Menú de Navidad": false,
		"ok": false,
		"Mesa 1, Mesa 2, Mesa 3, Mesa 4, Mesa 5, Mesa 6, Mesa 7, Mesa 8, Mesa 9, Mesa 10, Mesa 11, Mesa 12": false,
	}
	for in, want := range cases {
		if got := botTextDegenerate(in); got != want {
			t.Errorf("botTextDegenerate(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestBotCallWithDegenerateGuard(t *testing.T) {
	bad := botLLMResponse{StopReason: "end_turn", Content: []botBlock{{Type: "text", Text: strings.Repeat("Tarjets ", 30)}}}
	good := botLLMResponse{StopReason: "end_turn", Content: []botBlock{{Type: "text", Text: "Una tarjeta activa a 40 €."}}}
	calls := 0
	seq := []botLLMResponse{bad, good}
	guarded := botCallWithDegenerateGuard(func(context.Context, string, []botMessage, []botToolDef) (botLLMResponse, string, error) {
		r := seq[calls]
		calls++
		return r, "m", nil
	})
	resp, _, _ := guarded(context.Background(), "", nil, nil)
	if calls != 2 || resp.Content[0].Text != good.Content[0].Text {
		t.Fatalf("retry: calls=%d text=%q", calls, resp.Content[0].Text)
	}
	calls, seq = 0, []botLLMResponse{bad, bad}
	resp, _, _ = guarded(context.Background(), "", nil, nil)
	if resp.Content[0].Text != botDegenerateFallbackText {
		t.Fatalf("fallback: got %q", resp.Content[0].Text)
	}
}
