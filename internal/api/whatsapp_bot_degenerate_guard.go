package api

import (
	"context"
	"strings"
	"unicode"
)

// Coordination id: wa_bot_degenerate_v1 - prod 2026-11-30 22:26 (Bot Alquería):
// MiniMax answered a gift-card question with "Tarjets Tarjets Tarjets ..." and
// "Wow. Wow. W..." loops (tool_calls=0) and the garbage reached the group. A
// degenerate text-only reply is retried once; if it is still degenerate the
// customer gets a fixed, honest text instead of the loop.

const botDegenerateFallbackText = "Perdona, no he podido generar una respuesta clara. ¿Me lo puedes repetir?"

// botTextDegenerate reports a reply stuck in a token loop: the same word
// repeated 6+ times in a row, or one word (3+ letters) making up over 60 % of
// a 20+ word text (lists like "Mesa 1, Mesa 2…" stay around 50 %).
func botTextDegenerate(text string) bool {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(words) < 6 {
		return false
	}
	counts := map[string]int{}
	run, top := 1, 0
	for i, w := range words {
		if i > 0 && w == words[i-1] {
			run++
			if run >= 6 {
				return true
			}
		} else {
			run = 1
		}
		if len([]rune(w)) < 3 {
			continue
		}
		counts[w]++
		if counts[w] > top {
			top = counts[w]
		}
	}
	return len(words) >= 20 && top*10 > len(words)*6
}

// botResponseDegenerate judges only text-only replies; a reply that asks for a
// tool is left to the loop.
func botResponseDegenerate(resp botLLMResponse) bool {
	var sb strings.Builder
	for _, block := range resp.Content {
		if block.Type == "tool_use" {
			return false
		}
		if block.Type == "text" {
			sb.WriteString(block.Text)
			sb.WriteString(" ")
		}
	}
	return botTextDegenerate(sb.String())
}

// botCallWithDegenerateGuard retries a degenerate reply once and falls back to
// a fixed text when the retry is degenerate too.
func botCallWithDegenerateGuard(call botModelCaller) botModelCaller {
	return func(ctx context.Context, system string, messages []botMessage, tools []botToolDef) (botLLMResponse, string, error) {
		resp, used, err := call(ctx, system, messages, tools)
		if err != nil || !botResponseDegenerate(resp) {
			return resp, used, err
		}
		botCheckpointCtx(ctx, "wa_bot_degenerate_v1", "model=%s decision=retry", used)
		resp2, used2, err2 := call(ctx, system, messages, tools)
		if err2 == nil && !botResponseDegenerate(resp2) {
			botCheckpointCtx(ctx, "wa_bot_degenerate_v1", "model=%s decision=retry_ok", used2)
			return resp2, used2, nil
		}
		botCheckpointCtx(ctx, "wa_bot_degenerate_v1", "model=%s decision=fallback_text", used)
		return botLLMResponse{StopReason: "end_turn", Content: []botBlock{{Type: "text", Text: botDegenerateFallbackText}}}, used, nil
	}
}
