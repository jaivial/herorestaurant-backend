package api

import "testing"

func TestBotValidModelRefMiniMaxM4Selectable(t *testing.T) {
	for _, ref := range []string{"minimax/MiniMax-M4", "minimax/MiniMax-M3.1-Flash"} {
		if !botValidModelRef(ref) {
			t.Errorf("botValidModelRef(%q) = false, want true (selectable as primary and fallback)", ref)
		}
	}
	for _, ref := range []string{"minimax/MiniMax-M9", "other/MiniMax-M4", "minimax/", ""} {
		if botValidModelRef(ref) {
			t.Errorf("botValidModelRef(%q) = true, want false", ref)
		}
	}
}

func TestBotDefaultRoutingUnchangedByM4(t *testing.T) {
	if botDefaultPrimaryModel != "minimax/MiniMax-M3.1-Flash" {
		t.Errorf("botDefaultPrimaryModel = %q, want minimax/MiniMax-M3.1-Flash", botDefaultPrimaryModel)
	}
	if botDefaultFallbackModel != "" {
		t.Errorf("botDefaultFallbackModel = %q, want empty", botDefaultFallbackModel)
	}
}
