package api

import (
	"context"
	"strings"
)

type botForceProposalKey struct{}

// botWithForceProposal makes botProposalPersist send a proposal with an OK
// code even when the tenant enables privileged direct writes.
func botWithForceProposal(ctx context.Context) context.Context {
	return context.WithValue(ctx, botForceProposalKey{}, true)
}

func botForceProposal(ctx context.Context) bool {
	v, _ := ctx.Value(botForceProposalKey{}).(bool)
	return v
}

var botConditionsStems = []string{"condicion", "frase", "texto", "linea", "escrib", "redact", "parrafo", "q diga", "que diga", "que ponga", "q ponga"}

// botTextAsksConditions: does the user's message ask to change the conditions text?
func botTextAsksConditions(text string) bool {
	t := botFoldText(text)
	for _, st := range botConditionsStems {
		if strings.Contains(t, st) {
			return true
		}
	}
	return false
}

// botConditionsDiff is a line diff for WhatsApp: "− " removed, "+ " added.
func botConditionsDiff(before, after string) string {
	split := func(s string) []string {
		var out []string
		for _, l := range strings.Split(s, "\n") {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
		return out
	}
	b, a := split(before), split(after)
	inA, inB := map[string]bool{}, map[string]bool{}
	for _, l := range a {
		inA[l] = true
	}
	for _, l := range b {
		inB[l] = true
	}
	var sb strings.Builder
	for _, l := range b {
		if !inA[l] {
			sb.WriteString("− " + l + "\n")
		}
	}
	for _, l := range a {
		if !inB[l] {
			sb.WriteString("+ " + l + "\n")
		}
	}
	return strings.TrimRight(sb.String(), "\n")
}
