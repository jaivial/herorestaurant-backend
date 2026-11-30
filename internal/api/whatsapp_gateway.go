package api

import (
	"context"
	"strings"
)

// WhatsAppGateway isolates the provider-varying operations behind the
// multi-tenant WhatsApp bot so UAZAPI can be swapped for another gateway
// (Evolution API) without touching callers. `to` is always plain E.164 digits;
// each implementation formats the provider-specific chat id / jid.
//
// Inbound parsing methods are stateless (ignore credentials) so they can be
// called on a provider-only gateway obtained via gatewayForProvider.
type WhatsAppGateway interface {
	// Outbound sends.
	SendText(ctx context.Context, to, text string) error
	SendMenu(ctx context.Context, to, text string, choices []string) error
	SendPoll(ctx context.Context, to, question string, options []string, maxChoices int) error
	SendMedia(ctx context.Context, to string, m waMedia) error
	SendLocation(ctx context.Context, to string, loc waLocation) error
	SendContact(ctx context.Context, to string, c waContact) error

	// Instance lifecycle (credential-bound).
	Provision(ctx context.Context, instanceName string) (waProvision, error)
	Connect(ctx context.Context, phone string) (waConnState, error)
	Status(ctx context.Context) (waConnState, error)
	Disconnect(ctx context.Context) error
	Delete(ctx context.Context) error
	RegisterWebhook(ctx context.Context, callbackURL string, events []string) error

	// Inbound parsing (stateless).
	ParseInboundMessage(body []byte) (waInbound, bool)
	ParseConnectionEvent(body []byte) (waConnEvent, bool)
}

// Normalized, provider-agnostic value types.

type waMedia struct {
	Kind     string // "image" | "document"
	URL      string
	Caption  string
	Filename string
}

type waLocation struct {
	Lat, Lng float64
	Name     string
	Address  string
}

type waContact struct {
	FullName     string
	Phone        string
	Organization string
}

// waConnState is the normalized connection state (Status uses the canonical
// values from normalizeUAZAPIConnectionStatus).
type waConnState struct {
	Status         string
	ConnectedPhone string
	QR             string
	PairCode       string
}

// waProvision is what a freshly provisioned instance yields. SessionRef is the
// per-instance credential/id stored in restaurant_uazapi_instances.instance_token;
// ProviderInstanceID is the provider-side instance name/id.
type waProvision struct {
	SessionRef         string
	ProviderInstanceID string
	InstanceName       string
}

// waInbound is a normalized inbound chat message.
type waInbound struct {
	Sender string
	Text   string
	// ButtonID is the id of the reply button the customer tapped (its label
	// is in Text). Campaign buttons carry campaignReplyButtonPrefix ids and are
	// answered before the bot. Coordination id: campaign_whatsapp_reply_buttons_v1
	ButtonID string
	// Caption of a photo or document (campaign_tools_v1): in an allowed
	// (privileged) chat it is the text of the message ("ponla en la portada").
	Caption    string
	PushName   string
	MessageID  string
	FromMe     bool
	SessionRef string // instance token (uazapi) or instance name (evolution) for tenant routing
	IsAudio    bool   // voice note
	// AudioB64 is the inline voice-note payload (Evolution webhookBase64) used
	// for transcription. Coordination id: wa_bot_audio_transcription_v1
	AudioB64 string
	// ImageB64/ImageMime carry an inline imageMessage payload, OCR-read into
	// the turn. Coordination id: wa_bot_attachment_read_v1
	ImageB64  string
	ImageMime string
	// Ignored marks non-conversational events (reactions, edits, deletes, poll
	// votes) that must never reach the bot pipeline nor trigger a fallback.
	// Coordination id: wa_bot_ignore_non_conversational_v1
	Ignored bool
	// MediaKind is a human label for a non-text message ("una tarjeta de
	// contacto", "una imagen", ...), used to record staff-sent media.
	MediaKind string
	// ChatJID is the conversation the message belongs to: the member's
	// @s.whatsapp.net JID for 1:1 chats, or the @g.us group JID when a group
	// member addressed the bot. Replies must go back to this id.
	// Coordination id: wa_bot_group_mention_v1
	ChatJID string
	// ChatJIDAlt is the OTHER identity of the same 1:1 conversation, when the
	// provider knows it: WhatsApp addresses a 1:1 chat by its opaque @lid and
	// keeps the phone JID aside (or the other way round).
	//
	// It is empty for groups (a group has a single id) and for a conversation
	// the provider only knows by one form.
	//
	// The privileged gate needs both: the operator selects a conversation from
	// the provider's chat list, which is keyed by the @lid, while the inbound
	// message is keyed by the phone. A selection made on one form has to match
	// the other, or the privilege would never apply.
	// Coordination id: wa_bot_privileged_contacts_v1
	ChatJIDAlt string
	// ParticipantJID is the member who wrote inside a group (empty in 1:1).
	ParticipantJID string
	// ParticipantRawJID is the raw key.participant of the inbound webhook:
	// WhatsApp may address the member by its opaque LID (…:59@lid) while
	// ParticipantJID keeps the phone form the booking tools key on.
	// Coordination id: wa_bot_group_reaction_lid_v1
	ParticipantRawJID string
	// Mentioned reports that the bot was explicitly addressed in a group.
	// Group messages without a mention are dropped: the group is noisy and
	// the bot must never answer an unaddressed message.
	Mentioned bool
	// MentionJIDs are the JIDs mentioned in the message body (group only).
	MentionJIDs []string
	// DocumentB64/DocumentName carry an inline documentMessage payload
	// (webhookBase64=true, bounded ~11 MB). Extraction only happens for
	// privileged group turns (wa_bot_privileged_group_v1); everywhere else the
	// fields are inert.
	DocumentB64  string
	DocumentName string
	// QuotedJIDs are the authors of the messages this one replies to
	// (group only); quoting the bot counts as addressing it.
	QuotedJIDs []string
	// OwnJIDs are the JIDs that address the bot itself, resolved by the
	// caller from the instance so the parser stays provider-agnostic.
	OwnJIDs []string
}

// botIgnoredMessageTypes are provider message types that are not a customer
// turn: answering them (e.g. a 👍 reaction) makes the bot look broken.
var botIgnoredMessageTypes = map[string]bool{
	"reactionmessage": true, "protocolmessage": true, "pollupdatemessage": true,
	"editedmessage": true, "senderkeydistributionmessage": true, "keepinchatmessage": true,
	"pininchatmessage": true, "encreactionmessage": true,
}

// botIsIgnoredMessageType reports whether a provider messageType is a
// non-conversational event (matches Evolution and UAZAPI spellings).
func botIsIgnoredMessageType(messageType string) bool {
	t := strings.ToLower(strings.TrimSpace(messageType))
	return botIgnoredMessageTypes[t] || strings.Contains(t, "reaction")
}

// botMediaKindLabel maps a provider messageType to a Spanish label for the
// conversation transcript. Empty for text/unknown types.
func botMediaKindLabel(messageType string) string {
	t := strings.ToLower(messageType)
	switch {
	case t == "conversation" || strings.Contains(t, "text"):
		// wa_bot_empty_mention_v1: text types are not media (a bare "@bot" in a
		// group arrives as extendedTextMessage with empty text after stripping).
		return ""
	case strings.Contains(t, "contact"):
		return "una tarjeta de contacto"
	case strings.Contains(t, "image"):
		return "una imagen"
	case strings.Contains(t, "video") || strings.Contains(t, "ptv"):
		return "un vídeo"
	case strings.Contains(t, "audio"):
		return "un audio"
	case strings.Contains(t, "document"):
		return "un documento"
	case strings.Contains(t, "sticker"):
		return "un sticker"
	case strings.Contains(t, "location"):
		return "una ubicación"
	case t == "":
		return ""
	}
	return "un archivo"
}

// waConnEvent is a normalized connection lifecycle event.
type waConnEvent struct {
	SessionRef     string
	Owner          string
	Status         string
	ConnectedPhone string
	QR             string
	PairCode       string
}

// botGatewayFor returns a credentialed gateway for a restaurant's active
// instance, dispatching on the provisioned server's provider. Falls back to the
// legacy UAZAPI credential chokepoint (restaurant_integrations / env) when the
// restaurant has no provisioned instance row.
func (s *Server) botGatewayFor(ctx context.Context, restaurantID int) (WhatsAppGateway, bool) {
	if rec, found, err := s.loadRestaurantUAZAPIInstance(ctx, restaurantID); err == nil && found {
		return s.gatewayForInstance(rec), true
	}
	base, token := s.uazapiBaseAndToken(ctx, restaurantID)
	if base == "" {
		return nil, false
	}
	return &uazapiGateway{s: s, baseURL: base, instanceToken: token}, true
}

// gatewayForInstance builds a credentialed gateway from a provisioned instance
// record (provider-aware).
func (s *Server) gatewayForInstance(rec uazapiInstanceRecord) WhatsAppGateway {
	if rec.Provider == "evolution" {
		return &evolutionGateway{s: s, baseURL: rec.ServerBaseURL, apiKey: rec.ServerAdminToken, instanceName: rec.ProviderInstanceID}
	}
	return &uazapiGateway{s: s, baseURL: rec.ServerBaseURL, adminToken: rec.ServerAdminToken, instanceToken: rec.InstanceToken}
}

// gatewayForServer builds an admin-capable gateway used at provision time
// (before an instance row exists).
func (s *Server) gatewayForServer(server uazapiServerRecord, instanceName string) WhatsAppGateway {
	if server.Provider == "evolution" {
		return &evolutionGateway{s: s, baseURL: server.BaseURL, apiKey: server.AdminToken, instanceName: instanceName}
	}
	return &uazapiGateway{s: s, baseURL: server.BaseURL, adminToken: server.AdminToken}
}

// gatewayForProvider returns a stateless gateway usable only for inbound
// parsing / degradation helpers.
func (s *Server) gatewayForProvider(provider string) WhatsAppGateway {
	if provider == "evolution" {
		return &evolutionGateway{s: s}
	}
	return &uazapiGateway{s: s}
}
