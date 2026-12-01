package api

import (
	"context"
	"testing"
)

func TestBotTextAsksConditions(t *testing.T) {
	if !botTextAsksConditions("kmbia la frase d la validez") || !botTextAsksConditions("ponle d condiciones q solo vale findes") {
		t.Fatal("want conditions intent")
	}
	if botTextAsksConditions("pon q no vale en navidá") || botTextAsksConditions("kmbia el precio a 45") {
		t.Fatal("want no conditions intent")
	}
}

func TestBotConditionsDiff(t *testing.T) {
	d := botConditionsDiff("- a\n- b", "- a\n- c")
	if d != "− - b\n+ - c" {
		t.Fatalf("diff = %q", d)
	}
	if !botForceProposal(botWithForceProposal(context.Background())) || botForceProposal(context.Background()) {
		t.Fatal("force proposal flag")
	}
}
