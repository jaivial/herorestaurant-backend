package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Coordination id: wa_bot_dup_history_v1
//
// Duplicate-vs-new is decided with evidence from the real WhatsApp
// conversation, fetched from Evolution (POST /chat/findMessages/{instance}),
// not only from the pipeline verdict. The fetch only happens when a handoff
// is open or a request was already forwarded, is cached briefly per
// conversation (a burst reuses one fetch; a later message refetches), and
// any failure falls back to the local verdict with doubt resolved as NEW:
// a request must never be suppressed by default.
// Privacy: history text is used in memory for the decision and as pipeline
// context; logs only carry decision metadata, never message content or
// full phone numbers.

const (
	botDupHistoryLimit    = 50
	botDupHistoryWindow   = 7 * 24 * time.Hour
	botDupHistoryTimeout  = 6 * time.Second
	botDupHistoryCacheTTL = 90 * time.Second
	// A cached fetch is reused inside a burst; once a new message arrives
	// after this age the history is refetched so intermediate messages
	// (e.g. a manual staff reply) are never missed for long.
	botDupHistoryCacheFresh = 20 * time.Second
)

type botDupHistoryMessage struct {
	ID     string
	FromMe bool
	At     time.Time
	Text   string
}

var botDupHistoryCache = struct {
	sync.Mutex
	byKey map[string]botDupHistoryCacheEntry
}{byKey: map[string]botDupHistoryCacheEntry{}}

type botDupHistoryCacheEntry struct {
	at       time.Time
	messages []botDupHistoryMessage
}

// botFetchConversationHistory returns the recent Evolution history for a
// customer, newest last. ok=false when Evolution is unavailable, the
// gateway is not Evolution, or the response cannot be parsed.
func (s *Server) botFetchConversationHistory(ctx context.Context, restaurantID int, sender, currentMessageID string) ([]botDupHistoryMessage, bool) {
	digits := digitsOnly(sender)
	if digits == "" {
		return nil, false
	}
	key := strconv.Itoa(restaurantID) + "|" + digits
	botDupHistoryCache.Lock()
	if e, hit := botDupHistoryCache.byKey[key]; hit && time.Since(e.at) < botDupHistoryCacheTTL {
		fresh := time.Since(e.at) < botDupHistoryCacheFresh
		containsCurrent := currentMessageID == ""
		for _, m := range e.messages {
			if m.ID == currentMessageID {
				containsCurrent = true
				break
			}
		}
		if fresh || containsCurrent {
			msgs := e.messages
			botDupHistoryCache.Unlock()
			return msgs, true
		}
	}
	botDupHistoryCache.Unlock()

	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		return nil, false
	}
	evo, ok := gw.(*evolutionGateway)
	if !ok {
		return nil, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, botDupHistoryTimeout)
	defer cancel()
	header := map[string]string{"apikey": evo.apiKey}
	if parsed, err := url.Parse(strings.TrimRight(evo.baseURL, "/")); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		header["Origin"] = parsed.Scheme + "://" + parsed.Host
	}
	payload := map[string]any{
		"where":  map[string]any{"key": map[string]any{"remoteJid": digits + "@s.whatsapp.net"}},
		"page":   1,
		"offset": botDupHistoryLimit,
	}
	_, code, raw, err := s.uazapiJSONRequest(reqCtx, strings.TrimRight(evo.baseURL, "/")+"/chat/findMessages/"+evo.instanceName, http.MethodPost, header, payload)
	if err != nil || code < 200 || code >= 300 {
		botCheckpoint("wa_bot_dup_history_v1", "restaurant_id=%d history_fetch_failed code=%d", restaurantID, code)
		return nil, false
	}
	msgs, ok := botParseEvolutionHistory(raw, time.Now().Add(-botDupHistoryWindow))
	if !ok {
		botCheckpoint("wa_bot_dup_history_v1", "restaurant_id=%d history_parse_failed=true", restaurantID)
		return nil, false
	}
	botDupHistoryCache.Lock()
	if len(botDupHistoryCache.byKey) > 512 {
		for k, e := range botDupHistoryCache.byKey {
			if time.Since(e.at) > botDupHistoryCacheTTL {
				delete(botDupHistoryCache.byKey, k)
			}
		}
	}
	botDupHistoryCache.byKey[key] = botDupHistoryCacheEntry{at: time.Now(), messages: msgs}
	botDupHistoryCache.Unlock()
	return msgs, true
}

// botParseEvolutionHistory normalizes the findMessages response shapes
// (bare array, {records:[...]}, {messages:{records:[...]}}) into sorted
// text messages newer than since.
func botParseEvolutionHistory(raw string, since time.Time) ([]botDupHistoryMessage, bool) {
	var root any
	if err := json.Unmarshal([]byte(raw), &root); err != nil {
		return nil, false
	}
	records := botEvolutionHistoryRecords(root)
	if records == nil {
		return nil, false
	}
	out := make([]botDupHistoryMessage, 0, len(records))
	for _, rec := range records {
		m, ok := rec.(map[string]any)
		if !ok {
			continue
		}
		key, _ := m["key"].(map[string]any)
		at := botEvolutionTimestamp(m["messageTimestamp"])
		if at.IsZero() || at.Before(since) {
			continue
		}
		text := botEvolutionMessageText(m["message"])
		if strings.TrimSpace(text) == "" {
			continue
		}
		id, _ := key["id"].(string)
		fromMe, _ := key["fromMe"].(bool)
		out = append(out, botDupHistoryMessage{ID: id, FromMe: fromMe, At: at, Text: strings.TrimSpace(text)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	if len(out) > botDupHistoryLimit {
		out = out[len(out)-botDupHistoryLimit:]
	}
	return out, true
}

func botEvolutionHistoryRecords(root any) []any {
	switch v := root.(type) {
	case []any:
		return v
	case map[string]any:
		if recs, ok := v["records"].([]any); ok {
			return recs
		}
		if msgs, ok := v["messages"].(map[string]any); ok {
			if recs, ok := msgs["records"].([]any); ok {
				return recs
			}
		}
		if recs, ok := v["messages"].([]any); ok {
			return recs
		}
	}
	return nil
}

func botEvolutionTimestamp(v any) time.Time {
	var n float64
	switch t := v.(type) {
	case float64:
		n = t
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		if err != nil {
			return time.Time{}
		}
		n = f
	default:
		return time.Time{}
	}
	if n <= 0 {
		return time.Time{}
	}
	if n > 1e12 { // milliseconds
		return time.UnixMilli(int64(n))
	}
	return time.Unix(int64(n), 0)
}

func botEvolutionMessageText(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	if s, ok := m["conversation"].(string); ok && s != "" {
		return s
	}
	for _, kind := range []string{"extendedTextMessage", "imageMessage", "videoMessage", "documentMessage"} {
		if sub, ok := m[kind].(map[string]any); ok {
			if s, ok := sub["text"].(string); ok && s != "" {
				return s
			}
			if s, ok := sub["caption"].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

// botDupHistoryLines renders history as pipeline context lines with a
// relative age, so same_topic/same_request are judged on the real
// conversation (including manual staff replies the bot never saw).
func botDupHistoryLines(history []botDupHistoryMessage, currentMessageID string, now time.Time) []string {
	out := make([]string, 0, len(history))
	for _, m := range history {
		if currentMessageID != "" && m.ID == currentMessageID {
			continue
		}
		role := "Cliente"
		if m.FromMe {
			role = "Restaurante"
			if m.ID != "" && !botIsOwnOutboundID(m.ID) {
				role = "Restaurante (manual)"
			}
		}
		age := now.Sub(m.At).Round(time.Minute)
		out = append(out, role+" (hace "+age.String()+"): "+botHeadTail(m.Text, 200))
	}
	if len(out) > 20 {
		out = out[len(out)-20:]
	}
	return out
}

type botDupEvidence struct {
	Duplicate   bool
	Reason      string
	HistoryUsed bool
	Messages    int
}

var botDupStopwords = map[string]bool{
	"hola": true, "gracias": true, "por": true, "favor": true, "para": true,
	"una": true, "uno": true, "unos": true, "unas": true, "con": true,
	"los": true, "las": true, "del": true, "que": true, "quiero": true,
	"quisiera": true, "puedo": true, "puede": true, "podria": true,
	"reserva": true, "reservar": true, "mesa": true, "personas": true,
	"dia": true, "dias": true, "the": true, "and": true, "for": true,
	"please": true, "table": true, "booking": true, "book": true,
}

func botDupTokens(text string) map[string]bool {
	out := map[string]bool{}
	for _, tok := range strings.FieldsFunc(normalizeBotIntentText(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	}) {
		if len(tok) < 3 || botDupStopwords[tok] {
			continue
		}
		out[tok] = true
	}
	return out
}

var botDupNumberRe = regexp.MustCompile(`\d+(?:[.:/]\d+)*`)

func botDupNumbers(text string) map[string]bool {
	out := map[string]bool{}
	for _, n := range botDupNumberRe.FindAllString(text, -1) {
		out[strings.Trim(n, ".:/")] = true
	}
	return out
}

func botDupJaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	inter := 0
	for tok := range a {
		if b[tok] {
			inter++
		}
	}
	union := len(a) + len(b) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

// botDupIntentCategory buckets a message into a coarse request kind so a
// different kind than the forwarded issue reads as a new request.
func botDupIntentCategory(text string) string {
	n := " " + normalizeBotIntentText(text) + " "
	switch {
	case strings.Contains(n, "cancel"):
		return "cancel"
	case strings.Contains(n, "modific") || strings.Contains(n, "cambiar") || strings.Contains(n, "cambio de"):
		return "modify"
	case strings.Contains(n, "alerg") || strings.Contains(n, "celiac") || strings.Contains(n, "gluten"):
		return "allergy"
	case strings.Contains(n, "evento") || strings.Contains(n, "boda") || strings.Contains(n, "comunion") || strings.Contains(n, "cumpleanos"):
		return "event"
	case strings.Contains(n, "menu") || strings.Contains(n, "precio") || strings.Contains(n, "cuesta"):
		return "menu"
	case strings.Contains(n, "parking") || strings.Contains(n, "aparcar") || strings.Contains(n, "donde esta") || strings.Contains(n, "ubicacion"):
		return "info"
	case strings.Contains(n, "extra") || strings.Contains(n, "tarta") || strings.Contains(n, "flores"):
		return "extras"
	}
	return ""
}

var botDupInsistPhrases = []string{
	"alguna novedad", "novedades", "sigo esperando", "estoy esperando",
	"me confirm", "confirmarme", "confirmadme", "sabeis algo", "se sabe algo",
	"habeis podido", "pudisteis", "mi solicitud", "mi peticion", "lo mio",
	"any news", "still waiting", "update on my",
}

// botAnalyzeDuplicateHistory decides duplicate vs new from the real
// conversation. Duplicate requires clear evidence: same request restated
// or insisted on with no new data. New data, a different kind of request,
// a manual staff reply since the forward, or a detailed dissimilar
// request all read as NEW. No evidence also reads as new.
func botAnalyzeDuplicateHistory(current string, handoff *botHandoffState, forwarded []botManagementRequest, history []botDupHistoryMessage, currentMessageID string, now time.Time) botDupEvidence {
	ev := botDupEvidence{HistoryUsed: true, Messages: len(history)}
	curNorm := normalizeBotIntentText(current)
	curTokens := botDupTokens(current)
	curNumbers := botDupNumbers(current)

	var forwardedAt time.Time
	priorTexts := []string{}
	if handoff != nil {
		priorTexts = append(priorTexts, handoff.Topic)
		if handoff.UpdatedAt > 0 {
			forwardedAt = time.UnixMilli(handoff.UpdatedAt)
		}
	}
	for _, r := range forwarded {
		if !r.GroupSent {
			continue
		}
		priorTexts = append(priorTexts, r.Summary)
		if r.CreatedAt > 0 {
			if t := time.UnixMilli(r.CreatedAt); forwardedAt.IsZero() || t.After(forwardedAt) {
				forwardedAt = t
			}
		}
	}

	priorCustomer := []botDupHistoryMessage{}
	staffReplied := false
	for _, m := range history {
		if currentMessageID != "" && m.ID == currentMessageID {
			continue
		}
		if m.FromMe {
			// A manual staff reply after the forward closes the loop: the
			// next customer message starts a new exchange.
			if !forwardedAt.IsZero() && m.At.After(forwardedAt) && m.ID != "" && !botIsOwnOutboundID(m.ID) {
				staffReplied = true
			}
			continue
		}
		priorCustomer = append(priorCustomer, m)
		priorTexts = append(priorTexts, m.Text)
	}
	priorJoined := strings.Join(priorTexts, " \n ")
	priorNumbers := botDupNumbers(priorJoined)

	// New booking data (date, time, people) not seen before = new info.
	for n := range curNumbers {
		if !priorNumbers[n] {
			ev.Reason = "new_data"
			return ev
		}
	}
	// A different kind of request than the forwarded issue = new.
	if cat := botDupIntentCategory(current); cat != "" {
		priorCat := botDupIntentCategory(priorJoined)
		if priorCat != cat {
			ev.Reason = "different_topic"
			return ev
		}
	}
	closing := strings.Contains(curNorm, "gracias") && len(curTokens) <= 3
	if staffReplied && !closing {
		ev.Reason = "staff_replied"
		return ev
	}
	// Pure insistence on the open issue, no new data.
	for _, p := range botDupInsistPhrases {
		if strings.Contains(curNorm, p) {
			ev.Duplicate = true
			ev.Reason = "insistence"
			return ev
		}
	}
	// Restatement of a prior customer message or of the forwarded summary.
	best := 0.0
	for _, t := range priorTexts {
		if sim := botDupJaccard(curTokens, botDupTokens(t)); sim > best {
			best = sim
		}
	}
	if best >= 0.5 {
		ev.Duplicate = true
		ev.Reason = "restated"
		return ev
	}
	// Short follow-up right after the forward with nothing new in it.
	if !forwardedAt.IsZero() && now.Sub(forwardedAt) <= botStickyRepeatWindow && len(curTokens) <= 6 {
		ev.Duplicate = true
		ev.Reason = "fresh_followup"
		return ev
	}
	ev.Reason = "no_duplicate_evidence"
	return ev
}
