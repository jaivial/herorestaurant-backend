package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"preactvillacarmen/internal/httpx"
)

// Coordination id: wa_bot_dspy_pipeline_v1
//
// Every inbound turn is routed through the DSPy decision pipeline (sidecar
// service "bot-pipeline", pipeline/app.py). Go computes the deterministic DB
// facts (same-day booking, extras, allergen regex) and the sidecar combines
// them with Jev categorization into an explicit if/else tree. The result picks
// a handoff guard or the agent route, the RAG knowledge tags, and a short
// route directive. The visited node ids are stored per turn so the backoffice
// can draw the real path taken (/app/config -> Pipeline).
//
// If the sidecar is unreachable the legacy regex guards run unchanged, so the
// bot never goes silent because of the pipeline.

type botPipelineDecision struct {
	Intent     string          `json:"intent"`
	Confidence float64         `json:"confidence"`
	Classifier string          `json:"classifier"`
	Jev        json.RawMessage `json:"jev,omitempty"`
	Action     string          `json:"action"`
	Node       string          `json:"node"`
	Routes     []string        `json:"routes"`
	Directive  string          `json:"directive"`
	Path       []string        `json:"path"`
	ElapsedMS  int             `json:"elapsed_ms"`
	// v2 meters and handoff metadata (wa_bot_dspy_pipeline_v2).
	Anger          float64 `json:"anger"`
	CanHandle      float64 `json:"can_handle"`
	HandoffReason  string  `json:"handoff_reason,omitempty"`
	HandoffText    string  `json:"handoff_text,omitempty"`
	HandoffTopic   string  `json:"handoff_topic,omitempty"`
	HandoffCleared bool    `json:"handoff_cleared,omitempty"`
	SpecialDate    string  `json:"special_date,omitempty"`
	Language       string  `json:"language,omitempty"`
	// DuplicateRequest: Jev judged the message the same issue as one already
	// forwarded to management (wa_bot_management_group_v1).
	DuplicateRequest bool `json:"duplicate_request,omitempty"`
	// v3 (wa_bot_dspy_pipeline_v3): fixed reply for off-topic / manipulation
	// messages, conversation stage, booking operation and missing slots.
	ReplyText    string   `json:"reply_text,omitempty"`
	Stage        string   `json:"stage,omitempty"`
	BookingOp    string   `json:"booking_op,omitempty"`
	MissingSlots []string `json:"missing_slots,omitempty"`
}

// botRepeatHandoffMinConfidence (wa_bot_dup_decision_v1): the minimum
// classifier confidence for which a "repeat" derivation (duplicate verdict or
// handoff_human with reason "repeat") is trusted. Below it the message is a
// NEW query: a low-confidence classification (prod: "Hoka", confidence=0.00,
// node=handoff_repeat) must never forward "the team already has your request".
const botRepeatHandoffMinConfidence = 0.25

// Coordination id: wa_bot_management_group_v1 - a "repeat" verdict is only
// trusted with evidence. The self-hosted Laya heads do not answer the
// dynamic same_topic / same_request questions, and the pipeline used to
// default same_topic=1.0, so EVERY message from a customer with an open
// handoff (7 days, refreshed on each repeat) was suppressed as a duplicate
// and never reached the management group - including a brand-new request
// the next day. Without same_topic/same_request evidence the verdict is
// only trusted while the handoff is fresh (the customer insisting right
// after the forward); after botStickyRepeatWindow it is a new query.
const botStickyRepeatWindow = 2 * time.Hour

// Thresholds mirror pipeline/app.py SAME_TOPIC_MIN / SAME_REQUEST_MIN.
const (
	botSameTopicMin   = 0.55
	botSameRequestMin = 0.6
)

// botRepeatVerdictTrusted reports whether a duplicate/repeat verdict from
// the pipeline may suppress a new management-group message.
func botRepeatVerdictTrusted(d botPipelineDecision, h *botHandoffState, now time.Time) bool {
	var jev struct {
		SameTopic   *float64 `json:"same_topic"`
		SameRequest *float64 `json:"same_request"`
	}
	if len(d.Jev) > 0 {
		_ = json.Unmarshal(d.Jev, &jev)
	}
	if jev.SameTopic != nil || jev.SameRequest != nil {
		return (jev.SameTopic != nil && *jev.SameTopic >= botSameTopicMin) ||
			(jev.SameRequest != nil && *jev.SameRequest >= botSameRequestMin)
	}
	// No evidence either way (Laya heads): only a fresh handoff counts as
	// the customer insisting on the issue that was just forwarded.
	if h == nil || h.UpdatedAt <= 0 {
		return false
	}
	return now.Sub(time.UnixMilli(h.UpdatedAt)) <= botStickyRepeatWindow
}

type botPipelineLM struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	APIKey   string `json:"api_key"`
}

func (s *Server) botPipelineURL() string {
	u := strings.TrimRight(strings.TrimSpace(s.cfg.BotPipelineURL), "/")
	if u == "" {
		u = "http://127.0.0.1:18195"
	}
	return u
}

// botPipelineFacts evaluates the deterministic, DB-backed checks once so the
// pipeline and the handoff actions agree on the same facts.
func (s *Server) botPipelineFacts(ctx context.Context, restaurantID int, msg botWebhookMessage) map[string]any {
	extraNames := make([]string, 0, 8)
	if extras, err := s.loadRestaurantBookingExtras(restaurantID); err == nil {
		for _, extra := range extras {
			extraNames = append(extraNames, extra.Name)
		}
	}
	normalized := normalizeBotIntentText(msg.Text)
	handoff := s.botPipelineHandoffFact(ctx, restaurantID, msg.Sender)
	forwarded := s.botPipelineForwardedFact(ctx, restaurantID, msg.Sender)
	// Coordination id: wa_bot_dup_history_v1 - when a topic is open or a
	// request was already forwarded, feed the pipeline the real Evolution
	// conversation (including manual staff replies) so same_topic /
	// same_request are judged on evidence, not on the bot transcript alone.
	var conversationHistory []string
	if handoff != nil || len(forwarded) > 0 {
		if history, ok := s.botFetchConversationHistory(ctx, restaurantID, msg.Sender, msg.MessageID); ok {
			conversationHistory = botDupHistoryLines(history, msg.MessageID, time.Now())
		}
	}
	return map[string]any{
		"same_day_intent":       s.botSameDayIntentApplies(ctx, restaurantID, msg) != "",
		"regex_extras_mutation": botExtrasMutationIntent(msg.Text, extraNames),
		"mentions_extras":       botTextMentionsExtras(normalized, extraNames),
		"regex_allergen":        normalized != "" && botAllergenIntentRe.MatchString(normalized),
		"regex_booking_note":    botBookingNoteRe.MatchString(normalized),
		"regex_intent":          botBookingIntentFromText(msg.Text),
		"bookings":              s.botPipelineBookingFacts(ctx, restaurantID, msg.Sender),
		"special_dates":         s.botPipelineSpecialDateFacts(ctx, restaurantID),
		"handoff":               handoff,
		"forwarded_requests":    forwarded,
		"conversation_history":  conversationHistory,
	}
}

// botPipelineBookingFacts: the customer's upcoming bookings with the staff
// commentary signals, event and special-date flags (wa_bot_booking_context_v2).
func (s *Server) botPipelineBookingFacts(ctx context.Context, restaurantID int, sender string) []map[string]any {
	bookings, err := s.botFindBookings(ctx, restaurantID, sender)
	if err != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(bookings))
	for _, b := range bookings {
		out = append(out, map[string]any{
			"booking_id": b.ID, "date": b.Date, "time": b.Time, "people": b.People,
			"is_event": b.IsEvent, "is_special_booking": b.IsSpecialBooking || b.SpecialDateTitle != "",
			"special_date_title": b.SpecialDateTitle, "commentary_signals": botCommentarySignals(b.Commentary),
		})
	}
	return out
}

func (s *Server) botPipelineSpecialDateFacts(ctx context.Context, restaurantID int) []map[string]any {
	dates := s.botUpcomingSpecialDates(ctx, restaurantID)
	out := make([]map[string]any, 0, len(dates))
	for _, d := range dates {
		out = append(out, map[string]any{
			"key": "sd_" + strings.ReplaceAll(d.Date, "-", "_"), "date": d.Date,
			"label": d.Title + " (" + botFormatISODateES(d.Date) + ")", "prereserva": d.PrereservaEnabled && !d.WhatsAppOnly,
			// Coordination id: special_date_whatsapp_only_v1 - no web booking for this date.
			"whatsapp_only": d.WhatsAppOnly,
		})
	}
	return out
}

// botHandoffTTL: an open human topic expires after 7 days of silence, so an
// old conversation resumed with a new topic is not blocked forever.
const botHandoffTTL = 7 * 24 * time.Hour

func (s *Server) botPipelineHandoffFact(ctx context.Context, restaurantID int, sender string) map[string]any {
	h, err := s.botConversation.GetHandoff(ctx, restaurantID, sender)
	// A cleared event loop is a marker, not an open handoff (wa_bot_event_menu_sticky_v1).
	if err != nil || h == nil || h.Reason == botReasonEventCleared || time.Since(time.UnixMilli(h.UpdatedAt)) > botHandoffTTL {
		return nil
	}
	return map[string]any{"topic": h.Topic, "reason": h.Reason, "repeats": h.Repeats, "updated_at_ms": h.UpdatedAt}
}

// botPipelineHistory renders the last turns as short "Rol: texto" lines.
// Consecutive messages of a role arrive merged into one turn, so a long turn
// keeps its start and its end: the end is the newest message (e.g. a campaign
// sent after a booking confirmation, wa_bot_campaign_context_v1), the one the
// customer is answering.
func botPipelineHistory(history []botMessage, max int) []string {
	out := make([]string, 0, max)
	start := len(history) - max
	if start < 0 {
		start = 0
	}
	for _, m := range history[start:] {
		if len(m.Content) == 0 {
			continue
		}
		role := "Cliente"
		if m.Role == "assistant" {
			role = "Restaurante"
		}
		out = append(out, role+": "+botHeadTail(strings.TrimSpace(m.Content[0].Text), 200))
	}
	return out
}

// botHeadTail shortens s to its first and last n runes.
func botHeadTail(s string, n int) string {
	r := []rune(s)
	if len(r) <= 2*n {
		return s
	}
	return string(r[:n]) + " [\u2026] " + string(r[len(r)-n:])
}

// botRunPipeline asks the DSPy sidecar for the route. ok=false means the
// caller must fall back to the legacy guards.
func (s *Server) botRunPipeline(ctx context.Context, restaurantID int, msg botWebhookMessage, routing botAIRouting, history []botMessage, facts map[string]any) (botPipelineDecision, bool) {
	lms := make([]botPipelineLM, 0, 2)
	for _, ref := range []string{routing.PrimaryModel, routing.FallbackModel} {
		provider, model := botSplitModelRef(ref)
		// A reference without a model ("minimax/") is not a model: sending it
		// to the pipeline makes it build an LM with no model id and answer
		// 500, killing the decision for the whole turn.
		// Coordination id: wa_bot_dspy_pipeline_v1
		if model == "" {
			continue
		}
		if key := s.botProviderKey(ctx, restaurantID, provider); key != "" {
			lms = append(lms, botPipelineLM{Provider: provider, Model: model, APIKey: key})
		}
	}
	// History already contains the inbound message as its last user turn.
	hist := history
	if n := len(hist); n > 0 && hist[n-1].Role == "user" {
		hist = hist[:n-1]
	}
	body, _ := json.Marshal(map[string]any{
		"restaurant_id": restaurantID,
		"session_id":    botSessionID(restaurantID, msg.Sender),
		"text":          msg.Text,
		"history":       botPipelineHistory(hist, 6),
		"facts":         facts,
		"jev_api_key":   s.botProviderKey(ctx, restaurantID, botProviderJev),
		"lms":           lms,
	})
	reqCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.botPipelineURL()+"/decide", bytes.NewReader(body))
	if err != nil {
		return botPipelineDecision{}, false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		botCheckpoint("wa_bot_dspy_pipeline_v1", "restaurant_id=%d sender=%s unavailable err=%v", restaurantID, msg.Sender, err)
		return botPipelineDecision{}, false
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var d botPipelineDecision
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &d) != nil || d.Action == "" {
		botCheckpoint("wa_bot_dspy_pipeline_v1", "restaurant_id=%d sender=%s bad_response status=%d", restaurantID, msg.Sender, resp.StatusCode)
		return botPipelineDecision{}, false
	}
	// Coordination id: wa_bot_dspy_pipeline_v1 - why the turn took its route:
	// intent, confidence, node, and the repeat/handoff meters that decide a
	// derivation (handoff_reason=repeat / duplicate_request=true).
	botCheckpoint("wa_bot_dspy_pipeline_v1", "restaurant_id=%d sender=%s intent=%s confidence=%.2f classifier=%s node=%s handoff_reason=%s duplicate_request=%t anger=%.2f can_handle=%.2f ms=%d",
		restaurantID, msg.Sender, d.Intent, d.Confidence, d.Classifier, d.Node, d.HandoffReason, d.DuplicateRequest, d.Anger, d.CanHandle, d.ElapsedMS)
	return d, true
}

// botSessionID is the stable per-conversation id shared by the LLM provider
// session header, the pipeline log and the stored decision trace.
func botSessionID(restaurantID int, sender string) string {
	return fmt.Sprintf("wa-%d-%s", restaurantID, digitsOnly(sender))
}

// ---------- backoffice: graph + recent decisions ----------

// GET /api/admin/bot/pipeline/{restaurantId}
func (s *Server) handleBOBotPipelineGet(w http.ResponseWriter, r *http.Request) {
	rid, ok := botSettingsRestaurantID(r)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "restaurantId inválido")
		return
	}
	graph := s.botPipelineGetJSON(r.Context(), "/graph")
	online := graph != nil
	decisions, err := s.botConversation.RecentDecisions(r.Context(), rid, 200)
	if err != nil {
		botCheckpoint("wa_bot_dspy_pipeline_v1", "restaurant_id=%d decisions_error=%v", rid, err)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "online": online, "graph": graph, "decisions": decisions,
		"stats": botPipelineStats(decisions), "management": s.botConversation.ManagementRequestStats(r.Context(), rid),
		"dspy": s.botPipelineGetJSON(r.Context(), fmt.Sprintf("/dspy?restaurant_id=%d", rid))})
}

// botApplyPipelineHandoff executes the handoff actions of the decision tree.
// Every human handoff opens (or refreshes) the sticky topic so consecutive
// messages on the same topic keep getting the contact card
// (wa_bot_sticky_handoff_v1). Returns true when the turn is fully handled.
func (s *Server) botApplyPipelineHandoff(ctx context.Context, restaurantID int, msg botWebhookMessage, tenant botTenantConfig, d botPipelineDecision) bool {
	topic := strings.TrimSpace(d.HandoffTopic)
	open := func(reason string) {
		if topic == "" {
			topic = truncate(msg.Text, 160)
		}
		s.botOpenHandoff(ctx, restaurantID, msg.Sender, topic, reason, d.HandoffReason == "repeat")
		botCheckpoint("wa_bot_sticky_handoff_v1", "restaurant_id=%d sender=%s reason=%s repeat=%t", restaurantID, msg.Sender, reason, d.HandoffReason == "repeat")
	}
	// Coordination id: wa_bot_management_group_v1 - the sticky handoff only
	// opens when the group message actually went out (or, for a trusted
	// repeat, was already out). Opening it after a failed group send would
	// suppress every later message as a "duplicate" of a request the team
	// never received.
	openIfForwarded := func(forwarded bool, reason string) {
		if !forwarded {
			botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s handoff_not_opened group_send_failed=true pending=true", restaurantID, msg.Sender, reason)
			return
		}
		if msg.DuplicateRequest && d.HandoffReason != "repeat" {
			return // already open for the forwarded issue; keep its topic
		}
		open(reason)
	}
	switch d.Action {
	case "reply":
		// Deterministic answer (spam / wrong chat / manipulation attempt): no
		// agent turn and no management request (wa_bot_dspy_pipeline_v3).
		if text := strings.TrimSpace(d.ReplyText); text != "" {
			if gw, ok := s.botGatewayFor(ctx, restaurantID); ok {
				_ = s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, text, "pipeline_fixed_reply")
			}
			botCheckpoint("wa_bot_dspy_pipeline_v3", "restaurant_id=%d sender=%s node=%s fixed_reply=true", restaurantID, msg.Sender, d.Node)
			return true
		}
		return false
	case "handoff_same_day":
		return s.botSameDayIntentGuard(ctx, restaurantID, msg, tenant)
	case "handoff_extras":
		botCheckpoint("booking_extras_change_blocked", "restaurant_id=%d sender=%s", restaurantID, msg.Sender)
		openIfForwarded(s.botBlockExtrasChange(ctx, restaurantID, msg, tenant), "extras")
		return true
	case "handoff_allergens":
		openIfForwarded(s.botSendAllergenNotice(ctx, restaurantID, msg, tenant), "allergens")
		return true
	case "handoff_event":
		openIfForwarded(botManagementHandoffForwarded(s.botManagementHandoff(ctx, restaurantID, msg, tenant, botLocalizedHandoff(botEventHandoffText, botEventHandoffTextEN, d.Language), "event_booking", d.Intent)), "event")
		return true
	case "handoff_special_booking":
		openIfForwarded(botManagementHandoffForwarded(s.botManagementHandoff(ctx, restaurantID, msg, tenant, botLocalizedHandoff(botSpecialBookingHandoffText, botSpecialBookingHandoffTextEN, d.Language), "special_date_booking", d.Intent)), "special_date_booking")
		return true
	case "handoff_human":
		text := strings.TrimSpace(d.HandoffText)
		if text == "" {
			text = botContactIntroText("")
		}
		openIfForwarded(botManagementHandoffForwarded(s.botManagementHandoff(ctx, restaurantID, msg, tenant, text, "human_"+d.HandoffReason, d.Intent)), d.HandoffReason)
		return true
	}
	return false
}

// botPipelineForwardedFact lists the issues already forwarded to management
// in the dedup window, for Jev's "same issue" question. Only requests whose
// group message actually went out count: a failed send (group_sent=false)
// must never dedup a later message, or the request is lost in silence
// (wa_bot_management_group_v1).
func (s *Server) botPipelineForwardedFact(ctx context.Context, restaurantID int, sender string) []map[string]any {
	reqs, err := s.botConversation.RecentManagementRequests(ctx, restaurantID, sender, time.Now().Add(-botManagementDedupWindow))
	if err != nil {
		return nil
	}
	out := make([]map[string]any, 0, len(reqs))
	for _, r := range reqs {
		if !r.GroupSent {
			continue
		}
		out = append(out, map[string]any{"id": r.ID, "reason": r.Reason, "summary": r.Summary})
	}
	return out
}

// botManagementHandoffForwarded extracts the forwarded flag from a
// botManagementHandoff JSON result.
func botManagementHandoffForwarded(raw string) bool {
	var out struct {
		Forwarded bool `json:"forwarded"`
	}
	return json.Unmarshal([]byte(raw), &out) == nil && out.Forwarded
}

// botIsDuplicateRequest is the per-turn dedup verdict (set from the pipeline).
func (s *Server) botIsDuplicateRequest(msg botWebhookMessage) bool {
	return msg.DuplicateRequest
}

// botPipelineStats aggregates recent decisions for the backoffice graph:
// visits and average latency per node, terminal node counts, intents,
// classifiers, models and the Jev meters (wa_bot_pipeline_visual_v2).
func botPipelineStats(decisions []botDecisionRecord) map[string]any {
	type acc struct{ n, ms int }
	nodeVisits := map[string]int{}
	terminal := map[string]*acc{}
	intents := map[string]int{}
	classifiers := map[string]int{}
	models := map[string]int{}
	languages := map[string]int{}
	var pipeMS, turnMS []int
	angry, cannot, duplicates := 0, 0, 0
	for _, d := range decisions {
		var dec struct {
			Intent           string   `json:"intent"`
			Classifier       string   `json:"classifier"`
			Node             string   `json:"node"`
			Path             []string `json:"path"`
			ElapsedMS        int      `json:"elapsed_ms"`
			Anger            float64  `json:"anger"`
			CanHandle        float64  `json:"can_handle"`
			Language         string   `json:"language"`
			DuplicateRequest bool     `json:"duplicate_request"`
			Turn             struct {
				TotalMS int `json:"total_ms"`
			} `json:"turn"`
		}
		if json.Unmarshal(d.Decision, &dec) != nil {
			continue
		}
		for _, n := range dec.Path {
			nodeVisits[n]++
		}
		a := terminal[dec.Node]
		if a == nil {
			a = &acc{}
			terminal[dec.Node] = a
		}
		a.n++
		a.ms += dec.Turn.TotalMS
		intents[dec.Intent]++
		classifiers[dec.Classifier]++
		if d.ModelUsed != "" {
			models[d.ModelUsed]++
		}
		if dec.Language != "" {
			languages[dec.Language]++
		}
		pipeMS = append(pipeMS, dec.ElapsedMS)
		if dec.Turn.TotalMS > 0 {
			turnMS = append(turnMS, dec.Turn.TotalMS)
		}
		if dec.Anger >= 1.6 {
			angry++
		}
		if dec.CanHandle > 0 && dec.CanHandle < 0.3 {
			cannot++
		}
		if dec.DuplicateRequest {
			duplicates++
		}
	}
	term := map[string]map[string]int{}
	for k, a := range terminal {
		avg := 0
		if a.n > 0 {
			avg = a.ms / a.n
		}
		term[k] = map[string]int{"count": a.n, "avg_turn_ms": avg}
	}
	return map[string]any{
		"total": len(decisions), "node_visits": nodeVisits, "terminal": term, "intents": intents,
		"classifiers": classifiers, "models": models, "languages": languages,
		"pipeline_ms": botPercentiles(pipeMS), "turn_ms": botPercentiles(turnMS),
		"angry": angry, "cannot_handle": cannot, "duplicates": duplicates,
	}
}

func botPercentiles(v []int) map[string]int {
	if len(v) == 0 {
		return map[string]int{"p50": 0, "p90": 0, "max": 0}
	}
	c := append([]int(nil), v...)
	sort.Ints(c)
	return map[string]int{"p50": c[len(c)/2], "p90": c[int(float64(len(c))*0.9)], "max": c[len(c)-1]}
}

// runBotPipelineDemoLoop keeps the DSPy few-shot demos of the pipeline
// sidecar fed with real high-confidence Jev decisions: at start-up (once the
// sidecar answers) and every hour (wa_bot_dspy_compiled_v4).
func (s *Server) runBotPipelineDemoLoop(ctx context.Context) {
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		next := time.Hour
		if err := s.botPushPipelineDemos(ctx); err != nil {
			botCheckpoint("wa_bot_dspy_compiled_v4", "demos_push_error=%v", err)
			next = time.Minute
		}
		timer.Reset(next)
	}
}

func (s *Server) botPushPipelineDemos(ctx context.Context) error {
	ids, err := s.botConversation.DecisionRestaurants(ctx)
	if err != nil {
		return err
	}
	for _, rid := range ids {
		if err := s.botPushPipelineDemosFor(ctx, rid); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) botPushPipelineDemosFor(ctx context.Context, restaurantID int) error {
	demos, err := s.botConversation.DSPyDemoCandidates(ctx, restaurantID, 0.9, 200)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"restaurant_id": restaurantID, "demos": demos, "source": "pipeline_decisions (jev ≥ 0.9)"})
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.botPipelineURL()+"/demos", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	botCheckpoint("wa_bot_dspy_compiled_v4", "restaurant_id=%d demos_pushed=%d", restaurantID, len(demos))
	return nil
}

// botPipelineGetJSON fetches a JSON document from the sidecar (nil if offline).
func (s *Server) botPipelineGetJSON(ctx context.Context, path string) json.RawMessage {
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, s.botPipelineURL()+path, nil)
	if err != nil {
		return nil
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK || !json.Valid(raw) {
		return nil
	}
	return raw
}
