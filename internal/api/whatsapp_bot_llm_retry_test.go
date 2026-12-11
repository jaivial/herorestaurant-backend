package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// wa_bot_llm_retry_v1 / wa_bot_llm_cooldown_v1 regression tests: prod
// 2026-12-11 17:01 MiniMax-M4 answered 529 overloaded three turns in a row
// with no retry, a wrap-up call against the same provider and no cooldown,
// leaving the customer without an answer.

func withShortRetryBackoffs(t *testing.T, backoffs []time.Duration) {
	t.Helper()
	old := botLLMRetryBackoffs
	botLLMRetryBackoffs = backoffs
	t.Cleanup(func() { botLLMRetryBackoffs = old })
}

func providerErr(status int) error {
	return &botProviderHTTPError{Status: status, msg: "provider http error"}
}

func TestBotCallWithTransientRetry_529ThenSuccess(t *testing.T) {
	withShortRetryBackoffs(t, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	attempts := 0
	resp, err := botCallWithTransientRetry(context.Background(), 1, "minimax/MiniMax-M4", func() (botLLMResponse, error) {
		attempts++
		if attempts < 3 {
			return botLLMResponse{}, providerErr(529)
		}
		return botLLMResponse{StopReason: "end_turn", Content: []botBlock{{Type: "text", Text: "hola"}}}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if attempts != 3 {
		t.Errorf("attempts = %d, want 3 (529, 529, ok)", attempts)
	}
	if len(resp.Content) != 1 || resp.Content[0].Text != "hola" {
		t.Errorf("resp = %+v", resp)
	}
}

func TestBotCallWithTransientRetry_400NotRetried(t *testing.T) {
	withShortRetryBackoffs(t, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	for _, status := range []int{400, 401, 403, 404} {
		attempts := 0
		_, err := botCallWithTransientRetry(context.Background(), 1, "minimax/MiniMax-M4", func() (botLLMResponse, error) {
			attempts++
			return botLLMResponse{}, providerErr(status)
		})
		if attempts != 1 {
			t.Errorf("status %d: attempts = %d, want 1 (no retry)", status, attempts)
		}
		if botProviderTransientExhausted(err) {
			t.Errorf("status %d: must not be marked transient-exhausted", status)
		}
		if got, ok := botProviderHTTPStatus(err); !ok || got != status {
			t.Errorf("status %d: extracted (%d,%t)", status, got, ok)
		}
	}
}

func TestBotCallWithTransientRetry_Persistent429Exhausts(t *testing.T) {
	withShortRetryBackoffs(t, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond})
	attempts := 0
	_, err := botCallWithTransientRetry(context.Background(), 1, "minimax/MiniMax-M4", func() (botLLMResponse, error) {
		attempts++
		return botLLMResponse{}, providerErr(http.StatusTooManyRequests)
	})
	if attempts != 4 {
		t.Errorf("attempts = %d, want 4 (1 + 3 retries)", attempts)
	}
	if !botProviderTransientExhausted(err) {
		t.Errorf("err = %v, want transient-exhausted", err)
	}
	if !errors.Is(err, errBotProviderTransientExhausted) {
		t.Errorf("errors.Is(err, errBotProviderTransientExhausted) = false")
	}
	if got, ok := botProviderHTTPStatus(err); !ok || got != http.StatusTooManyRequests {
		t.Errorf("status extracted (%d,%t), want (429,true)", got, ok)
	}
}

func TestBotCallWithTransientRetry_NoBudgetNoHang(t *testing.T) {
	// A backoff that cannot fit the remaining turn budget must not be slept.
	withShortRetryBackoffs(t, []time.Duration{30 * time.Second, 30 * time.Second, 30 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	attempts := 0
	start := time.Now()
	_, err := botCallWithTransientRetry(ctx, 1, "minimax/MiniMax-M4", func() (botLLMResponse, error) {
		attempts++
		return botLLMResponse{}, providerErr(529)
	})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, want immediate stop (no budget for the wait)", elapsed)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1", attempts)
	}
	if !botProviderTransientExhausted(err) {
		t.Errorf("err = %v, want transient-exhausted", err)
	}
}

func TestBotCallWithTransientRetry_ContextCancelDuringWait(t *testing.T) {
	withShortRetryBackoffs(t, []time.Duration{30 * time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := botCallWithTransientRetry(ctx, 1, "minimax/MiniMax-M4", func() (botLLMResponse, error) {
		return botLLMResponse{}, providerErr(503)
	})
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("took %v, want abort on context cancel", elapsed)
	}
	if !botProviderTransientExhausted(err) {
		t.Errorf("err = %v, want transient-exhausted", err)
	}
}

func TestBotProviderTransports_TypedHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(529)
		_, _ = w.Write([]byte(`{"error":"overloaded"}`))
	}))
	defer srv.Close()
	s := newBotTestServer(srv.URL)

	_, err := s.botAnthropicCall(context.Background(), srv.URL, "k", "MiniMax-M4", "sys", []botMessage{botUserText("x")}, nil, 0)
	if got, ok := botProviderHTTPStatus(err); !ok || got != 529 {
		t.Errorf("anthropic transport: status (%d,%t) err=%v, want (529,true)", got, ok, err)
	}

	_, err = s.botOpenAICall(context.Background(), botAIProvider{ID: "test", BaseURL: srv.URL, Wire: "openai"}, "k", "m", "sess", "sys", []botMessage{botUserText("x")}, nil, 0)
	if got, ok := botProviderHTTPStatus(err); !ok || got != 529 {
		t.Errorf("openai transport: status (%d,%t) err=%v, want (529,true)", got, ok, err)
	}
}

func TestBotRunAgentLoop_ProviderExhaustedCannedApologyNoWrapUp(t *testing.T) {
	// After tools ran, an exhausted transient provider failure must close
	// with the canned apology and spend NO further model call (the grounded
	// wrap-up against the same overloaded provider is what failed in prod).
	calls := 0
	call := func(ctx context.Context, system string, msgs []botMessage, tools []botToolDef) (botLLMResponse, string, error) {
		calls++
		if calls == 1 {
			return botLLMResponse{StopReason: "tool_use", Content: []botBlock{
				{Type: "tool_use", ID: "tu_1", Name: "get_rice_menu", Input: json.RawMessage(`{}`)},
			}}, "minimax/MiniMax-M4", nil
		}
		return botLLMResponse{}, "", &botProviderExhaustedError{err: providerErr(529)}
	}
	s := newBotTestServer("http://unused.invalid")
	exec := func(ctx context.Context, name string, input json.RawMessage) (string, error) {
		return `{"rices":["marisco"]}`, nil
	}
	result, err := s.botRunAgentLoopWith(context.Background(), call, "SYS", []botMessage{botUserText("hola")}, nil, exec)
	if err != nil {
		t.Fatalf("loop error: %v", err)
	}
	if calls != 2 {
		t.Errorf("llm calls = %d, want 2 (loop + failed; no wrap-up call)", calls)
	}
	if !result.Interrupted || !result.ProviderExhausted {
		t.Errorf("Interrupted=%t ProviderExhausted=%t, want both true", result.Interrupted, result.ProviderExhausted)
	}
	if got := botFinalAssistantText(result.Messages); got != botProviderFailureText {
		t.Errorf("final text = %q, want canned provider apology", got)
	}
}

func TestBotBurstCooldown_PerConversation(t *testing.T) {
	oldWindow := botBurstWindow
	botBurstWindow = 5 * time.Millisecond
	t.Cleanup(func() { botBurstWindow = oldWindow })

	c := newBotBurstCoalescer()
	// Cooldown armed with no queue at all (worker already drained): the next
	// message of that conversation still waits, and is not lost.
	c.markCooldown("1:alice", 150*time.Millisecond)
	c.enqueue("1:alice", botWebhookMessage{Sender: "alice", Text: "quiero reservar"})
	c.enqueue("1:bob", botWebhookMessage{Sender: "bob", Text: "hola"})

	start := time.Now()
	burst := c.take("1:bob")
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Errorf("other conversation waited %v, want no cooldown", elapsed)
	}
	if len(burst) != 1 || burst[0].Text != "hola" {
		t.Fatalf("bob burst = %+v", burst)
	}

	start = time.Now()
	burst = c.take("1:alice")
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Errorf("cooled conversation waited %v, want >= ~150ms cooldown", elapsed)
	}
	if len(burst) != 1 || burst[0].Text != "quiero reservar" {
		t.Fatalf("alice burst = %+v, want the queued message kept", burst)
	}
}

func TestBotProviderNoticeClaim_Dedup(t *testing.T) {
	c := newBotBurstCoalescer()
	if !c.claimProviderNotice("1:alice") {
		t.Fatal("first claim must succeed")
	}
	if c.claimProviderNotice("1:alice") {
		t.Error("second claim inside the window must be deduped")
	}
	if !c.claimProviderNotice("1:bob") {
		t.Error("another conversation must not be deduped")
	}
	c.releaseProviderNotice("1:alice")
	if !c.claimProviderNotice("1:alice") {
		t.Error("claim after release (failed send) must succeed again")
	}
}
