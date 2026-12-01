package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Coordination id: wa_bot_group_mention_v1
//
// The bot answers inside the restaurant's management WhatsApp group ("Bot
// Alqueria") when a member mentions it. WhatsApp groups are noisy: every
// message from every member arrives on the same webhook, so the bot MUST stay
// silent unless it is explicitly addressed.
//
// Three rules make that safe and deterministic:
//
//  1. Only the configured management group is served. The JID comes from the
//     tenant config (management_group_jid) or from a name lookup against the
//     instance (botManagementGroupJID, which defaults to "Bot Alqueria").
//     Any other group is ignored, so a restaurant can never have its customer
//     data answered in an unrelated group.
//  2. The bot only answers messages that mention it. A group message carries
//     mentionText[] and the sender's participant JID; the bot's own JIDs are
//     resolved once per restaurant from the instance owner/participants. The
//     own phone number is also accepted (staff often type "@34600111222" or
//     "bot" instead of tapping the mention), and a quote of a previous bot
//     message counts as addressed.
//  3. Replies are addressed to the GROUP JID (@g.us), never to the member's
//     phone, and the transcript is keyed by the group so several members share
//     one coherent thread instead of polluting each other's 1:1 history.
//
// Group conversations are a management surface: the same tools are available,
// but the special-date policy still applies (wa_bot_special_date_policy_v1) and
// CRUD is restricted to the special menus offered for the date.

// botGroupMentionPrefix marks a synthetic conversation key for group threads.
// The SQLite transcript store keys rows by digitsOnly(userPhone), which would
// collapse a group JID into its digits and mix it with a phone number, so
// group threads get a namespaced key instead.
const botGroupMentionPrefix = "group:"

// botGroupIsGroupJID reports whether a WhatsApp id addresses a group chat.
func botGroupIsGroupJID(jid string) bool {
	return strings.HasSuffix(strings.TrimSpace(jid), "@g.us")
}

// botGroupConversationKey returns the transcript/session key for a group
// thread. Group ids are stable, so the same key survives across turns.
func botGroupConversationKey(groupJID string) string {
	jid := strings.TrimSpace(groupJID)
	if jid == "" {
		return ""
	}
	return botGroupMentionPrefix + jid
}

// botGroupOwnJIDs returns the phone digits that address the bot, taken from
// the linked number of the restaurant's instance. It is the cheap, always
// available source; botGroupFetchOwnJIDs falls back to the provider's group
// owners when the instance has not reported a number yet.
func (s *Server) botGroupOwnJIDs(ctx context.Context, restaurantID int) []string {
	rec, found, err := s.loadRestaurantUAZAPIInstance(ctx, restaurantID)
	if err != nil || !found {
		return nil
	}
	if v := botWhatsappIDDigits(rec.ConnectedPhone); v != "" {
		return []string{v}
	}
	return nil
}

// botGroupMentionsBot reports whether the bot is addressed in this group
// message. ownedJIDs are the bot's own phone digits; participant is the
// member who wrote (empty for the bot's own messages).
func botGroupMentionsBot(mentions []string, quotedFrom []string, text string, ownedJIDs []string) bool {
	owned := make(map[string]struct{}, len(ownedJIDs))
	for _, j := range ownedJIDs {
		if d := botWhatsappIDDigits(j); d != "" {
			owned[d] = struct{}{}
		}
	}
	match := func(candidate string) bool {
		d := botWhatsappIDDigits(candidate)
		if d == "" {
			return false
		}
		_, ok := owned[d]
		return ok
	}
	for _, m := range mentions {
		if match(m) {
			return true
		}
	}
	// Quoting a previous bot message is the desktop/web way of addressing it
	// when the mention chip is not rendered.
	for _, q := range quotedFrom {
		if match(q) {
			return true
		}
	}
	// A raw "@<botdigits>" typed in the body (staff habit).
	return botGroupTextMentionsOwnJID(text, owned)
}

// botGroupMentionRe matches an explicit "@<digits>" inside a message body.
var botGroupMentionRe = regexp.MustCompile(`@(\d{6,20})`)

func botGroupTextMentionsOwnJID(text string, owned map[string]struct{}) bool {
	if len(owned) == 0 {
		return false
	}
	for _, m := range botGroupMentionRe.FindAllStringSubmatch(text, -1) {
		if len(m) > 1 {
			if _, ok := owned[m[1]]; ok {
				return true
			}
		}
	}
	return false
}

// botGroupStripMentions removes the mention tokens from the body so the LLM
// never sees "@34600111222 hola" as the customer's own words, and drops the
// leading separators left behind.
func botGroupStripMentions(text string, mentions []string) string {
	out := text
	if len(mentions) > 0 {
		for _, m := range mentions {
			if strings.TrimSpace(m) == "" {
				continue
			}
			out = strings.ReplaceAll(out, m, " ")
		}
	}
	// Any remaining raw mention of the bot's own number is noise too.
	out = botGroupMentionRe.ReplaceAllString(out, " ")
	out = strings.TrimSpace(out)
	// Tidy the separators a mention leaves at the start of the text.
	out = strings.TrimLeft(out, " \t:,-–—")
	return strings.TrimSpace(out)
}

// botGroupDecisionTTL bounds how long a group verdict is reused. A group
// message that is not ours must not trigger a fresh Evolution round trip on
// every single message, so both outcomes are cached briefly (the positive case
// is already cached for 30 min by botManagementGroupJID).
const botGroupDecisionTTL = 5 * time.Minute

var botGroupDecisionCache = struct {
	sync.Mutex
	byKey map[string]botGroupDecisionEntry
}{byKey: map[string]botGroupDecisionEntry{}}

type botGroupDecisionEntry struct {
	allowed bool
	at      time.Time
}

// botGroupIsManagementGroup reports whether jid is the group the bot answers
// in. Used by the webhook to gate group turns.
//
// The verdict (yes and no) is cached for a few minutes: a busy unrelated group
// must not make every message perform a provider round trip, and a restaurant
// must not pay that cost to be ignored.
func (s *Server) botGroupIsManagementGroup(ctx context.Context, restaurantID int, jid string, tenant botTenantConfig) bool {
	jid = strings.TrimSpace(jid)
	if !botGroupIsGroupJID(jid) {
		return false
	}
	// A pinned JID in the tenant config is authoritative and needs no lookup.
	if pinned := strings.TrimSpace(tenant.ManagementGroupJID); pinned != "" && pinned == jid {
		return true
	}
	key := fmt.Sprintf("%d:%s", restaurantID, jid)
	botGroupDecisionCache.Lock()
	if e, ok := botGroupDecisionCache.byKey[key]; ok && time.Since(e.at) < botGroupDecisionTTL {
		botGroupDecisionCache.Unlock()
		if !e.allowed {
			botCheckpoint("wa_bot_group_mention_v1", "restaurant_id=%d group_not_ours jid=%s", restaurantID, jid)
		}
		return e.allowed
	}
	botGroupDecisionCache.Unlock()

	want := s.botManagementGroupJID(ctx, restaurantID, tenant)
	allowed := want != "" && want == jid
	botGroupDecisionCache.Lock()
	botGroupDecisionCache.byKey[key] = botGroupDecisionEntry{allowed: allowed, at: time.Now()}
	botGroupDecisionCache.Unlock()
	if !allowed {
		botCheckpoint("wa_bot_group_mention_v1", "restaurant_id=%d group_not_configured jid=%s", restaurantID, jid)
	}
	return allowed
}

// botGroupMessageAudit is the single observability record for every group
// event, so a silent bot in a group is diagnosable from the logs alone.
func botGroupMessageAudit(restaurantID int, groupJID, participant, reason string) {
	botCheckpoint("wa_bot_group_mention_v1", "restaurant_id=%d group=%s participant=%s decision=%s",
		restaurantID, groupJID, participant, reason)
}

// botOwnJIDsTTL bounds how long the bot's own identifiers are reused. The
// mapping phone <-> LID is stable for the life of a linked instance, so it does
// not need refreshing per message; without a cache this would add a provider
// round trip (~0.5-0.7s, 10s timeout) to EVERY inbound webhook, 1:1 included,
// just to answer a group mention.
const botOwnJIDsTTL = 30 * time.Minute

var botOwnJIDsCache = struct {
	sync.Mutex
	byRID map[int]botOwnJIDsEntry
}{byRID: map[int]botOwnJIDsEntry{}}

// botOwnJIDsDegradedTTL bounds how long a degraded answer (the provider could
// not be read, so only the database phone is known) is reused. The phone alone
// never matches a mention by LID, which is the form every Baileys group uses,
// so a degraded answer cached for the full botOwnJIDsTTL silenced the bot in
// its groups for up to 30 minutes after one provider blip. A short TTL turns
// that into one retry shortly after, not one per message.
const botOwnJIDsDegradedTTL = 45 * time.Second

type botOwnJIDsEntry struct {
	jids     []string
	at       time.Time
	degraded bool
	// good is the last set that included a provider-verified identity (the LID
	// of the bot's own participant). It is the bot's own identities only and
	// is reused when a later read of the provider fails.
	good []string
	// goodAt is when good was verified by the provider. A degraded refresh
	// never renews it; good is reusable only for botOwnJIDsTTL after goodAt.
	goodAt time.Time
	// goodFP binds good to the instance and stored phone it was verified for.
	goodFP string
}

// botOwnJIDsFingerprint identifies the instance and stored bot phone an
// identity set belongs to, without putting either in logs.
func botOwnJIDsFingerprint(baseURL, instance string, own []string) string {
	digits := make([]string, 0, len(own))
	for _, v := range own {
		if d := botWhatsappIDDigits(v); d != "" {
			digits = append(digits, d)
		}
	}
	sort.Strings(digits)
	sum := sha256.Sum256([]byte(baseURL + "|" + instance + "|" + strings.Join(digits, ",")))
	return hex.EncodeToString(sum[:6])
}

// botOwnJIDsCached returns the previously learned identities for the restaurant
// when they are still fresh. A degraded entry is fresh only for
// botOwnJIDsDegradedTTL.
func botOwnJIDsCached(restaurantID int) []string {
	botOwnJIDsCache.Lock()
	defer botOwnJIDsCache.Unlock()
	e, ok := botOwnJIDsCache.byRID[restaurantID]
	if !ok {
		return nil
	}
	ttl := botOwnJIDsTTL
	if e.degraded {
		ttl = botOwnJIDsDegradedTTL
	}
	if time.Since(e.at) >= ttl {
		return nil
	}
	return e.jids
}

// botOwnJIDsRemember stores the identities learned from the provider.
func botOwnJIDsRemember(restaurantID int, jids []string, fp string) {
	if len(jids) == 0 {
		return
	}
	botOwnJIDsCache.Lock()
	botOwnJIDsCache.byRID[restaurantID] = botOwnJIDsEntry{jids: jids, at: time.Now(), good: jids, goodAt: time.Now(), goodFP: fp}
	botOwnJIDsCache.Unlock()
}

// botOwnJIDsRememberDegraded stores an answer built without the provider. The
// last provider-verified set (if any) is merged in, so a transient outage does
// not drop the LID the bot is mentioned by. Only the bot's own identities are
// ever in either set.
func botOwnJIDsRememberDegraded(restaurantID int, own []string, reason, fp string) []string {
	botOwnJIDsCache.Lock()
	defer botOwnJIDsCache.Unlock()
	prev := botOwnJIDsCache.byRID[restaurantID]
	merged := own
	reuse := fp != "" && prev.goodFP == fp && len(prev.good) > 0 && time.Since(prev.goodAt) < botOwnJIDsTTL
	if reuse {
		seen := map[string]struct{}{}
		merged = make([]string, 0, len(prev.good)+len(own))
		for _, v := range append(append([]string{}, prev.good...), own...) {
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			merged = append(merged, v)
		}
	}
	botCheckpoint("wa_bot_own_jids_v1", "restaurant_id=%d degraded=true reason=%s own=%d verified_reused=%t",
		restaurantID, reason, len(merged), reuse)
	if len(merged) > 0 {
		botOwnJIDsCache.byRID[restaurantID] = botOwnJIDsEntry{jids: merged, at: time.Now(), degraded: true, good: prev.good, goodAt: prev.goodAt, goodFP: prev.goodFP}
	}
	return merged
}

// botGroupFetchOwnJIDs returns every identifier the bot answers to, so a
// mention of the linked number OR of the bot's Baileys LID is recognised.
//
// Both sources are needed and neither alone is sufficient:
//   - the database holds the phone number (restaurant_uazapi_instances
//     .connected_phone), but not the LID;
//   - the provider holds the LID (the group owner / participants[].id), and the
//     phone form of the same member (participants[].phoneNumber).
//
// The phone that ties both together is taken from the PROVIDER (the ownerJid
// of the instance), because the stored copy is written from a provider payload
// that can carry Baileys' device suffix ("34960255536:28@s.whatsapp.net"):
// glued to the number, it no longer matches the participant and the bot goes
// silent in its own group.
//
// An earlier version returned the database value and stopped, so on a
// LID-addressed instance the mention (a LID) never matched the stored phone and
// the bot stayed silent in its own group. Failures are not fatal: the raw
// "@<digits>" body fallback still works.
func (s *Server) botGroupFetchOwnJIDs(ctx context.Context, restaurantID int) []string {
	if cached := botOwnJIDsCached(restaurantID); len(cached) > 0 {
		return cached
	}
	own := s.botGroupOwnJIDs(ctx, restaurantID)
	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		// Short-lived: a missing gateway must not pin the phone-only set.
		return botOwnJIDsRememberDegraded(restaurantID, own, "no_gateway", "")
	}
	evo, ok := gw.(*evolutionGateway)
	if !ok {
		return botOwnJIDsRememberDegraded(restaurantID, own, "not_evolution", "")
	}
	// The number the instance really uses, asked from the instance itself.
	phone := botProviderInstanceOwnerPhone(ctx, evo.baseURL, evo.apiKey, evo.instanceName)
	if phone == "" {
		// Provider down (or an instance it does not know): the database copy
		// is the fallback.
		for _, v := range own {
			if d := botWhatsappIDDigits(v); d != "" {
				phone = d
				break
			}
		}
	}
	fp := botOwnJIDsFingerprint(evo.baseURL, evo.instanceName, own)
	raw, _ := botProviderFetchAllGroupsRetry(ctx, evo.baseURL, evo.apiKey, evo.instanceName, "own_jids")
	if len(raw) == 0 {
		// Provider down: the phone plus the last verified set, cached only
		// briefly so the next webhook retries the provider.
		return botOwnJIDsRememberDegraded(restaurantID, own, "provider_empty", fp)
	}
	// The LID is the form a mention actually uses, so it goes first, then the
	// phone forms as a fallback.
	merged := append(botGroupOwnJIDsFromGroups(raw, phone), own...)
	botOwnJIDsRemember(restaurantID, merged, fp)
	return merged
}

// botGroupOwnJIDsFromGroups maps the bot's phone number to the LID the group
// uses for it, so a mention is recognised in either form.
//
// Baileys addresses members by opaque LID (262096671481918@lid) and keeps the
// real phone in participants[].phoneNumber (34960255536@s.whatsapp.net). The
// digits of a LID are NOT the phone number, so matching a mention only against
// the stored phone fails on every LID-addressed instance: the mention arrives as
// the LID and never equals the phone.
//
// phone is the authoritative bot number (the instance ownerJid, which equals
// restaurant_uazapi_instances.connected_phone). Only that participant is
// expanded, so a mention of any other member cannot trigger the bot. The
// group's owner/subjectOwner are deliberately NOT used: they identify the human
// who created the group, not the bot.
func botGroupOwnJIDsFromGroups(raw []byte, phone string) []string {
	var groups []struct {
		Participants []struct {
			ID          string `json:"id"`
			PhoneNumber string `json:"phoneNumber"`
			Jid         string `json:"jid"`
		} `json:"participants"`
	}
	if err := json.Unmarshal(raw, &groups); err != nil {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	add := func(v string) {
		if d := botWhatsappIDDigits(v); d != "" {
			if _, dup := seen[d]; dup {
				return
			}
			seen[d] = struct{}{}
			out = append(out, d)
		}
	}
	botPhone := botWhatsappIDDigits(phone)
	if botPhone == "" {
		return nil
	}
	for _, g := range groups {
		for _, p := range g.Participants {
			// The phone form: however the provider spells the member's number.
			memberPhone := botGroupPhoneDigits(p.PhoneNumber)
			if memberPhone == "" {
				memberPhone = botGroupPhoneDigits(p.Jid)
			}
			if memberPhone != botPhone {
				continue
			}
			// Same member: register both identifiers so a mention in
			// either form matches.
			add(p.PhoneNumber)
			add(p.Jid)
			add(p.ID)
		}
		// No other participant is registered: the group owner is the human
		// who CREATED the group, not the bot, and registering every member
		// would let a mention of any member trigger the bot.
	}
	return out
}

// evoGroupInput is the flattened group message the parser works with. It is
// built by evolutionGateway.ParseInboundMessage so the mention rules below
// stay free of provider JSON details (SOLID: the provider adapter only
// translates, this file decides).
type evoGroupInput struct {
	Instance  string
	GroupJID  string
	MessageID string
	FromMe    bool
	// Participant holds every field the provider gave us for the sender. The
	// phone JID may be in any of them (see botGroupParticipantJID), so they are
	// kept as a list rather than collapsed to the first non-empty value.
	Participants []string
	PushName     string
	MessageType  string
	Text         string
	// Caption is the text of a photo or of a document: the provider keeps
	// it in the wrapper, not in the body. Coordination id:
	// wa_bot_attachment_read_v1
	Caption     string
	MentionText []string
	// MentionedJID holds the mentioned members, in any of the forms the
	// provider writes them.
	MentionedJID []string
	// QuotedParticipant is the author of the quoted message, when the
	// message replies to another one. Empty otherwise.
	QuotedParticipant string
	// RawParticipant is the raw key.participant of the webhook: the identity
	// WhatsApp itself used for the sender (possibly an opaque LID). It is kept
	// verbatim so reactions can be keyed the same way WhatsApp keys the
	// message. Coordination id: wa_bot_group_reaction_lid_v1
	RawParticipant string
	AudioB64       string
	IsAudio        bool
	// DocumentB64/DocumentName: inline document payload, wa_bot_privileged_group_v1.
	DocumentB64  string
	DocumentName string
	// ImageB64/ImageMime: inline image payload, wa_bot_attachment_read_v1.
	ImageB64  string
	ImageMime string
	Ignored   bool
	OwnJIDs   []string
}

// parseEvolutionGroupMessage applies the group mention gate and returns the
// normalized inbound message. ok=false means "not a turn for the bot".
//
// The gate, in order:
//  1. non-conversational payloads (reactions, edits, deletes) never qualify;
//  2. the bot's own messages are echoes and are dropped (its replies are
//     recorded at send time, not replayed as a new turn);
//  3. the sender must be a real member (a participant JID is present and is
//     not the bot itself);
//  4. the bot must be explicitly mentioned.
//
// Every rejection is logged under the wa_bot_group_mention_v1 coordination id
// so a group that stays silent is diagnosable from the backend logs.
func parseEvolutionGroupMessage(in evoGroupInput) (waInbound, bool) {
	groupJID := strings.TrimSpace(in.GroupJID)
	if groupJID == "" {
		return waInbound{}, false
	}
	participantJID := botGroupParticipantJID(in.Participants...)
	participant := botGroupParticipantPhone(participantJID)
	if in.Ignored {
		botGroupMessageAudit(0, groupJID, participant, "ignored_non_conversational")
		return waInbound{}, false
	}
	if in.FromMe {
		// The bot's own message echoed back by the provider.
		botGroupMessageAudit(0, groupJID, participant, "dropped_from_me")
		return waInbound{}, false
	}
	if participant == "" {
		botGroupMessageAudit(0, groupJID, "", "dropped_without_participant")
		return waInbound{}, false
	}

	mentions := make([]string, 0, 2)
	for _, m := range append(append([]string{}, in.MentionText...), in.MentionedJID...) {
		if v := strings.TrimSpace(m); v != "" {
			mentions = append(mentions, v)
		}
	}
	// A reply that quotes the bot is the other way of addressing it: the
	// quoted message was written by the bot, so the sender is talking to the
	// bot.
	var quotedFrom []string
	if v := strings.TrimSpace(in.QuotedParticipant); v != "" {
		quotedFrom = []string{v}
	}
	mentioned := true
	if !botGroupMentionsBot(mentions, quotedFrom, in.Text, in.OwnJIDs) {
		// wa_bot_special_admin_v2: an exact "OK <code>" approval is not a
		// request to the model, so it needs no mention. It is passed on with
		// Mentioned=false and the webhook decides (scope, actor, code); any
		// other unmentioned message is still dropped here.
		_, shaped := botSpecialNormalizeOK(in.Text)
		switch {
		case shaped:
			mentioned = false
		case strings.TrimSpace(in.ImageB64) == "" && strings.TrimSpace(in.DocumentB64) == "":
			botGroupMessageAudit(0, groupJID, participant, "skipped_not_mentioned")
			botCheckpoint("wa_bot_group_mention_v1", "detail own_jids=%d mentions=%d quoted=%d",
				len(in.OwnJIDs), len(mentions), len(quotedFrom))
			return waInbound{}, false
		default:
			// wa_bot_group_media_context_v1: a media message without a
			// mention is not a turn, but it can still be the DATA of the
			// request that comes with it: the photo of the bill travels with
			// the caption that mentions the bot, and the mention is on THAT
			// photo, not on every one.
			//
			// It is passed on so the webhook can keep it as the context of a
			// privileged group (the turn that follows reads it); in any other
			// group the gate of the webhook drops it as before.
			botCheckpoint("wa_bot_group_mention_v1", "detail own_jids=%d mentions=%d quoted=%d kept_as_media_context=true",
				len(in.OwnJIDs), len(mentions), len(quotedFrom))
			mentioned = false
		}
	}

	// The LLM must read the request, not the mention chip: strip it.
	text := botGroupStripMentions(in.Text, mentions)

	pushName := strings.TrimSpace(in.PushName)
	if pushName == "" {
		pushName = "Cliente"
	}
	return waInbound{
		// Replies and the transcript both address the GROUP, never the member.
		Sender:            groupJID,
		ChatJID:           groupJID,
		ParticipantJID:    participantJID,
		ParticipantRawJID: in.RawParticipant, // wa_bot_group_reaction_lid_v1
		Text:              text,
		// The caption of a photo or of a document: in a privileged group it
		// is the request itself ("ponla en la portada"). Coordination id:
		// wa_bot_attachment_read_v1
		Caption:      in.Caption,
		PushName:     sanitizeBotPushName(pushName),
		MessageID:    in.MessageID,
		FromMe:       in.FromMe,
		SessionRef:   in.Instance,
		IsAudio:      in.IsAudio,
		Ignored:      in.Ignored,
		MediaKind:    botMediaKindLabel(in.MessageType),
		AudioB64:     in.AudioB64,
		DocumentB64:  in.DocumentB64,
		DocumentName: in.DocumentName,
		ImageB64:     in.ImageB64,
		ImageMime:    in.ImageMime,
		Mentioned:    mentioned,
		MentionJIDs:  mentions,
		OwnJIDs:      in.OwnJIDs,
	}, true
}

// botGroupParticipantJID returns the phone-number JID of the member who wrote
// in the group, or "" when only an opaque LID is known.
//
// Recent Baileys versions address group members by WhatsApp's opaque LID
// (2276688822233@lid) and keep the phone JID in a sibling field. The booking
// tools key on the phone, so the caller must try every participant field and
// keep the first one that is a real @s.whatsapp.net id — the same rule the 1:1
// path applies to remoteJid/remoteJidAlt.
func botGroupParticipantJID(participants ...string) string {
	for _, raw := range participants {
		raw = strings.TrimSpace(raw)
		if strings.HasSuffix(raw, "@s.whatsapp.net") {
			return raw
		}
	}
	return ""
}

// botGroupParticipantPhone returns the member's national/international phone
// used as the customer identity for bookings, or "" when the value is not a
// resolvable phone JID.
//
// It deliberately refuses anything that is not a @s.whatsapp.net id. digitsOnly
// on an opaque LID ("2276688822233@lid") yields digits that are NOT a phone
// number, and that value is only locally unique, so feeding it to an ownership
// check against contact_phone would either never match or collide with a real
// customer number. "" makes the caller refuse the turn instead.
func botGroupParticipantPhone(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasSuffix(raw, "@s.whatsapp.net") {
		return ""
	}
	return digitsOnly(strings.TrimSuffix(raw, "@s.whatsapp.net"))
}
