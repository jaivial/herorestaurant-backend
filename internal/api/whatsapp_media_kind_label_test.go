package api

import "testing"

func TestBotMediaKindLabelTextTypes(t *testing.T) {
	for _, mt := range []string{"conversation", "extendedTextMessage", "text", ""} {
		if got := botMediaKindLabel(mt); got != "" {
			t.Errorf("botMediaKindLabel(%q) = %q, want empty (a bare @mention is text)", mt, got)
		}
	}
	if got := botMediaKindLabel("imageMessage"); got != "una imagen" {
		t.Errorf("image label = %q", got)
	}
}
