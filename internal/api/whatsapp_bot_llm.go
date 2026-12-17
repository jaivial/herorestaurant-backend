package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"preactvillacarmen/internal/config"
)

// botBlock is a single content block in the Anthropic-compatible Messages API
// that MiniMax exposes. It covers text, tool_use and tool_result blocks.
//
// Thinking is the reasoning block of a reasoning model (MiniMax-M3.1-Flash
// answers with one): it is never shown to the customer and never executed,
// but it is parsed so a turn that only reasoned can be told apart from a turn
// that returned nothing at all.
type botBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  string          `json:"thinking,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
}

// errBotThinkingBudget marks the failure of a reasoning model that spent the
// whole output budget thinking and returned no text and no tool call.
// Coordination id: wa_bot_thinking_budget_v1
//
// MiniMax-M3.1-Flash is a reasoning model: on a big prompt (the privileged
// group merges the bot catalog with the whole forky one, ~18k tokens) the
// reasoning block can eat the entire max_tokens budget, so the turn ends with
// stop_reason=max_tokens and nothing to show. The turn is not lost: the same
// request is retried with a bigger budget.
var errBotThinkingBudget = errors.New("bot thinking budget exhausted")

// botProviderHTTPError is a non-2xx answer from an LLM provider transport
// (Anthropic- or OpenAI-compatible). It carries the HTTP status so callers
// can tell a transient overload (429/529/5xx) from a terminal 4xx without
// parsing the error string. msg keeps the historical error text.
// Coordination id: wa_bot_llm_retry_v1
type botProviderHTTPError struct {
	Status int
	msg    string
}

func (e *botProviderHTTPError) Error() string { return e.msg }

// errBotProviderTransientExhausted marks a transient provider failure that
// already went through every retry in botCallWithTransientRetry. Callers
// must NOT spend another model call on it (no grounded wrap-up against a
// provider that just failed four times): the customer gets the canned
// apology, the conversation cools down and management is notified.
// Coordination id: wa_bot_llm_retry_v1
var errBotProviderTransientExhausted = errors.New("bot provider transient failure after retries")

type botProviderExhaustedError struct{ err error }

func (e *botProviderExhaustedError) Error() string {
	return errBotProviderTransientExhausted.Error() + ": " + e.err.Error()
}

func (e *botProviderExhaustedError) Unwrap() []error {
	return []error{errBotProviderTransientExhausted, e.err}
}

// botProviderHTTPStatus extracts the provider HTTP status from an error.
func botProviderHTTPStatus(err error) (int, bool) {
	var he *botProviderHTTPError
	if errors.As(err, &he) {
		return he.Status, true
	}
	return 0, false
}

// botTransientProviderStatus reports whether a provider HTTP status is worth
// retrying: rate limit, provider overload (529, MiniMax) or any 5xx. Other
// 4xx (400/401/403/404...) will answer the same way on a retry.
func botTransientProviderStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == 529 || status >= 500
}

// botProviderQuotaExhausted reports a 429 caused by a spent plan quota
// (e.g. MiniMax "Token Plan usage limit reached"), not a short rate limit.
func botProviderQuotaExhausted(err error) bool {
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"usage limit", "quota", "insufficient", "purchase credits"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// botProviderTransientExhausted reports whether err is a transient provider
// failure whose retries are already spent.
func botProviderTransientExhausted(err error) bool {
	return errors.Is(err, errBotProviderTransientExhausted)
}

// botLLMRetryBackoffs is the wait before each transient retry (3 retries,
// 4 attempts in total), plus up to 25% jitter. A var so tests can shrink it.
// Prod 2026-12-11 17:01: MiniMax-M4 answered 529 overloaded three turns in
// a row with no retry at all, and the customer was left without an answer
// even though the provider was back two minutes later.
// Coordination id: wa_bot_llm_retry_v1
var botLLMRetryBackoffs = []time.Duration{2 * time.Second, 5 * time.Second, 12 * time.Second}

// botCallWithTransientRetry runs call, retrying transient provider HTTP
// failures (429/529/5xx) with the backoff above. It respects the turn
// context: no retry starts when the remaining budget cannot cover the wait
// plus a minimal attempt, and the wait itself aborts on cancellation. A
// transient failure that cannot be retried any more is returned wrapped in
// errBotProviderTransientExhausted; any other error passes through as-is.
func botCallWithTransientRetry(ctx context.Context, restaurantID int, ref string, call func() (botLLMResponse, error)) (botLLMResponse, error) {
	for attempt := 0; ; attempt++ {
		resp, err := call()
		if err == nil {
			return resp, nil
		}
		status, ok := botProviderHTTPStatus(err)
		if !ok || !botTransientProviderStatus(status) {
			return resp, err
		}
		if botProviderQuotaExhausted(err) {
			// wa_bot_provider_chain_v1: a spent subscription quota will not come
			// back in seconds; move on to the next provider right away.
			botCheckpointCtx(ctx, "wa_bot_llm_retry_v1", "restaurant_id=%d model=%s status=%d decision=quota_exhausted", restaurantID, ref, status)
			return resp, &botProviderExhaustedError{err: err}
		}
		if attempt >= len(botLLMRetryBackoffs) {
			botCheckpointCtx(ctx, "wa_bot_llm_retry_v1", "restaurant_id=%d model=%s status=%d decision=exhausted attempts=%d", restaurantID, ref, status, attempt+1)
			return resp, &botProviderExhaustedError{err: err}
		}
		wait := botLLMRetryBackoffs[attempt]
		wait += time.Duration(rand.Int64N(int64(wait)/4 + 1)) // up to +25% jitter
		if deadline, hasDeadline := ctx.Deadline(); hasDeadline && time.Until(deadline) <= wait+2*time.Second {
			// The turn budget cannot cover the wait plus another attempt:
			// stop here instead of hanging the turn past its deadline.
			botCheckpointCtx(ctx, "wa_bot_llm_retry_v1", "restaurant_id=%d model=%s status=%d decision=no_budget attempts=%d", restaurantID, ref, status, attempt+1)
			return resp, &botProviderExhaustedError{err: err}
		}
		botCheckpointCtx(ctx, "wa_bot_llm_retry_v1", "restaurant_id=%d model=%s status=%d decision=retry retry=%d wait_ms=%d", restaurantID, ref, status, attempt+1, wait.Milliseconds())
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return resp, &botProviderExhaustedError{err: err}
		case <-timer.C:
		}
	}
}

// botMessage is one conversation turn sent to the LLM.
type botMessage struct {
	Role    string     `json:"role"`
	Content []botBlock `json:"content"`
}

// botToolDef mirrors an Anthropic tool definition.
type botToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// botLLMResponse is the parsed Messages API response.
type botLLMResponse struct {
	StopReason string       `json:"stop_reason"`
	Content    []botBlock   `json:"content"`
	Usage      botWireUsage `json:"usage"`
	Error      *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// botWireUsage is the Anthropic-compatible usage block (MiniMax and most
// gateways). OpenAI-compatible usage is mapped separately.
type botWireUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

func botUserText(text string) botMessage {
	return botMessage{Role: "user", Content: []botBlock{{Type: "text", Text: text}}}
}

func botToolResult(toolUseID string, content string) botMessage {
	return botMessage{Role: "user", Content: []botBlock{{
		Type:      "tool_result",
		ToolUseID: toolUseID,
		Content:   content,
	}}}
}

// botLLMCall performs one Messages API request with tools against MiniMax
// using the same credentials as the translation system. modelOverride, when
// non-empty, takes precedence over the configured BotModel (per-tenant knob).
// Kept for the legacy MiniMax-only call sites; the WhatsApp agent loop uses
// botLLMCallRouted (primary + fallback providers).
func (s *Server) botLLMCall(ctx context.Context, restaurantID int, modelOverride string, system string, messages []botMessage, tools []botToolDef) (botLLMResponse, error) {
	apiKey := s.resolveMiniMaxKey(ctx, restaurantID)
	if apiKey == "" {
		return botLLMResponse{}, errors.New("minimax api key not configured")
	}

	model := strings.TrimSpace(modelOverride)
	if model == "" {
		m := s.resolvedMiniMax(ctx, restaurantID).Model // DB config when present
		if m == "" {
			m = strings.TrimSpace(s.cfg.BotModel)
		}
		if m == "" {
			m = strings.TrimSpace(s.cfg.MiniMaxModel)
		}
		if m == "" {
			m = "MiniMax-M3.1-Flash"
		}
		model = m
	}
	resp, err := s.botAnthropicCall(ctx, strings.TrimRight(s.cfg.MiniMaxBaseURL, "/"), apiKey, model, system, messages, tools, 0)
	if err == nil {
		s.recordAIUsage(ctx, restaurantID, aiFeatureWhatsAppBot, botProviderMiniMax, model,
			helperAnthropicUsage(resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadInputTokens, resp.Usage.CacheCreationInputTokens), false)
	}
	return resp, err
}

// botAnthropicCall performs one Anthropic-compatible Messages API request.
// maxTokensOverride replaces the configured output budget when it is > 0: the
// reasoning-budget retry needs more room than the tenant default.
func (s *Server) botAnthropicCall(ctx context.Context, baseURL, apiKey, model, system string, messages []botMessage, tools []botToolDef, maxTokensOverride int) (botLLMResponse, error) {
	maxTokens := s.cfg.BotMaxTokens
	if maxTokensOverride > 0 {
		maxTokens = maxTokensOverride
	}
	if maxTokens <= 0 {
		maxTokens = config.BotDefaultMaxTokens
	}

	reqBody := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"system":     system,
		"messages":   messages,
	}
	if len(tools) > 0 {
		reqBody["tools"] = tools
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return botLLMResponse{}, err
	}

	url := baseURL + "/v1/messages"
	timeout := s.botCallTimeout(ctx)
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return botLLMResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("x-api-key", apiKey)
	httpReq.Header.Set("anthropic-version", "2023-06-01")

	cli := &http.Client{Timeout: timeout}
	resp, err := cli.Do(httpReq)
	if err != nil {
		return botLLMResponse{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return botLLMResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return botLLMResponse{}, &botProviderHTTPError{Status: resp.StatusCode, msg: fmt.Sprintf("minimax bot http %d: %s", resp.StatusCode, truncate(string(body), 300))}
	}

	var parsed botLLMResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return botLLMResponse{}, err
	}
	if parsed.Error != nil {
		return botLLMResponse{}, fmt.Errorf("minimax bot error: %s", parsed.Error.Type)
	}
	kept := parsed.Content[:0]
	reasoning := 0
	for _, b := range parsed.Content {
		if b.Type == "text" || b.Type == "tool_use" {
			kept = append(kept, b)
		}
		reasoning += len(b.Thinking)
	}
	parsed.Content = kept
	if parsed.StopReason == "max_tokens" && len(kept) == 0 {
		// The model reasoned until the budget ran out and produced nothing to
		// deliver: the turn is recoverable with a bigger budget.
		return botLLMResponse{}, fmt.Errorf("minimax bot: token limit reached after %d reasoning chars: %w", reasoning, errBotThinkingBudget)
	}
	return parsed, nil
}

// botLLMCallRouted calls the restaurant's primary model and, when it fails
// (HTTP error, quota/token limit, timeout, missing key), retries the same turn
// on the fallback model so the customer always gets an answer.
// Coordination id: wa_bot_ai_providers_v1
//
// A turn that only failed because the reasoning model spent the whole output
// budget thinking is retried on the same model with a bigger budget before
// giving up (wa_bot_thinking_budget_v1): the request is never dropped for a
// reason the tenant can pay to fix.
func (s *Server) botLLMCallRouted(ctx context.Context, restaurantID int, routing botAIRouting, sessionID, system string, messages []botMessage, tools []botToolDef) (botLLMResponse, string, error) {
	// wa_bot_provider_chain_v1: primary, tenant fallback, then the default
	// three-provider chain (MiniMax -> Z.AI -> OpenCode Go), deduplicated.
	var refs []string
	seen := map[string]bool{}
	for _, ref := range append([]string{routing.PrimaryModel, routing.FallbackModel}, botDefaultProviderChain...) {
		if ref = strings.TrimSpace(ref); ref != "" && !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	var lastErr error
	anyExhausted := false
	for i, ref := range refs {
		// wa_bot_llm_retry_v1: transient provider failures (429/529/5xx) are
		// retried on the same model with backoff before the fallback (when
		// one is configured) is even considered. The thinking-budget retry
		// keeps its bigger budget across those attempts.
		maxTokensOverride := 0
		resp, err := botCallWithTransientRetry(ctx, restaurantID, ref, func() (botLLMResponse, error) {
			resp, err := s.botCallModelRef(ctx, restaurantID, ref, sessionID, system, messages, tools, maxTokensOverride)
			if errors.Is(err, errBotThinkingBudget) && maxTokensOverride == 0 {
				budget := s.botThinkingRetryBudget()
				botCheckpoint("wa_bot_thinking_budget_v1", "restaurant_id=%d model=%s retry_max_tokens=%d", restaurantID, ref, budget)
				maxTokensOverride = budget
				resp, err = s.botCallModelRef(ctx, restaurantID, ref, sessionID, system, messages, tools, budget)
			}
			return resp, err
		})
		if err == nil {
			provider, model := botSplitModelRef(ref)
			s.recordAIUsage(ctx, restaurantID, aiFeatureWhatsAppBot, provider, model,
				helperAnthropicUsage(resp.Usage.InputTokens, resp.Usage.OutputTokens, resp.Usage.CacheReadInputTokens, resp.Usage.CacheCreationInputTokens), i > 0)
			if i > 0 {
				botCheckpoint("wa_bot_llm_fallback_used", "restaurant_id=%d model=%s", restaurantID, ref)
			}
			return resp, ref, nil
		}
		status, _ := botProviderHTTPStatus(err)
		botCheckpoint("wa_bot_llm_call_failed", "restaurant_id=%d model=%s status=%d class=%s", restaurantID, ref, status, botErrClass(err))
		anyExhausted = anyExhausted || botProviderTransientExhausted(err)
		lastErr = err
	}
	if anyExhausted && !botProviderTransientExhausted(lastErr) {
		// One provider already burned its retries and the other failed too:
		// the turn still closes with the canned apology, not a wrap-up call.
		lastErr = &botProviderExhaustedError{err: lastErr}
	}
	return botLLMResponse{}, "", lastErr
}

// botThinkingRetryBudget is the output budget of the reasoning-budget retry:
// double the tenant budget, never above the model ceiling.
func (s *Server) botThinkingRetryBudget() int {
	budget := s.cfg.BotMaxTokens
	if budget <= 0 {
		budget = config.BotDefaultMaxTokens
	}
	if budget*2 > config.BotMaxTokensCeiling {
		return config.BotMaxTokensCeiling
	}
	return budget * 2
}

// botCallModelRef calls one model reference. maxTokensOverride replaces the
// configured output budget when it is > 0.
func (s *Server) botCallModelRef(ctx context.Context, restaurantID int, ref, sessionID, system string, messages []botMessage, tools []botToolDef, maxTokensOverride int) (botLLMResponse, error) {
	providerID, model := botSplitModelRef(ref)
	p, ok := botFindProvider(providerID)
	if !ok {
		return botLLMResponse{}, fmt.Errorf("unknown provider %q", providerID)
	}
	key := s.botProviderKey(ctx, restaurantID, p.ID)
	if key == "" {
		return botLLMResponse{}, fmt.Errorf("%s api key not configured", p.ID)
	}
	if p.Wire == "openai" {
		return s.botOpenAICall(ctx, p, key, model, sessionID, system, messages, tools, maxTokensOverride)
	}
	return s.botAnthropicCall(ctx, strings.TrimRight(s.cfg.MiniMaxBaseURL, "/"), key, model, system, messages, tools, maxTokensOverride)
}

// botCallTimeoutKey carries a per-call timeout for the bot LLM transports. A
// caller that legitimately needs longer than the WhatsApp turn budget (the
// campaign HTML builder rewriting a whole email) opts in with
// withBotCallTimeout; every other caller keeps BOT_MINIMAX_TIMEOUT_SECONDS.
type botCallTimeoutKey struct{}

func withBotCallTimeout(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, botCallTimeoutKey{}, d)
}

// botCallTimeout returns the timeout of one model call. It comes from the
// ctx when a caller sets it (the campaign builder, and any other caller that
// needs a different budget), and from the configuration otherwise.
//
// wa_bot_privileged_turn_budget_v1: a privileged staff turn is a multi-step
// backoffice job (catalogue -> describe -> write), so one model call can
// legitimately take longer than the fixed cap. Cutting it at the cap killed
// such a turn with budget left: prod 2026-10-27, the 4th call of the
// "create an invoice from this photo" turn was cut at 45s with 134s of the
// 3-minute turn left, and the invoice was never created. A privileged turn
// may use its remaining budget; a customer turn keeps the cap, because a
// customer waits for a chat, not for a job.
func (s *Server) botCallTimeout(ctx context.Context) time.Duration {
	if d, ok := ctx.Value(botCallTimeoutKey{}).(time.Duration); ok && d > 0 {
		return d
	}
	fixed := s.cfg.BotTimeout
	if fixed <= 0 {
		fixed = 45 * time.Second
	}
	if botTurnUsesRemainingBudget(ctx) {
		if deadline, ok := ctx.Deadline(); ok {
			if left := time.Until(deadline) - botGroundedWrapUpReserve; left > fixed {
				return left
			}
		}
	}
	return fixed
}

// botTurnBudgetKey marks a turn whose model calls may use the turn's
// remaining budget instead of the fixed per-call cap.
// Coordination id: wa_bot_privileged_turn_budget_v1
type botTurnBudgetKey struct{}

// withBotTurnBudget marks the context of a turn whose model calls may use
// the turn's remaining budget.
func withBotTurnBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, botTurnBudgetKey{}, true)
}

// botTurnUsesRemainingBudget reports whether the turn may spend its whole
// remaining budget on one model call.
func botTurnUsesRemainingBudget(ctx context.Context) bool {
	v, _ := ctx.Value(botTurnBudgetKey{}).(bool)
	return v
}
