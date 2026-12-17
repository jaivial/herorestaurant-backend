package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/vault"
)

// Coordination id: wa_bot_ai_providers_v1
//
// The WhatsApp bot runs MiniMax models. Provider API keys (minimax, jev) are
// stored in restaurant_ai_provider_keys encrypted with VAULT_KEY and bound to
// restaurant+provider, so a ciphertext cannot be replayed on another tenant.

const (
	botProviderMiniMax = "minimax"
	botProviderJev     = "jev"
	botProviderZAI     = "zai"
	botProviderOCGo    = "opencode-go"

	// MiniMax M3.1 Flash stays the default primary model and there is no
	// default fallback. MiniMax-M4 is selectable per restaurant (primary or
	// fallback) once the provider makes it available; nothing switches to it
	// automatically. The global MINIMAX_API_KEY covers every tenant.
	botDefaultPrimaryModel  = "minimax/MiniMax-M3.1-Flash"
	botDefaultFallbackModel = ""
)

// botAIProvider describes one LLM provider and its selectable models. Wire is
// the request dialect: "openai" (chat/completions) or "anthropic" (messages).
type botAIProvider struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	BaseURL string   `json:"-"`
	Wire    string   `json:"-"`
	Models  []string `json:"models"`
}

// botAIProviders is the model catalog shown in /app/config (IA tab) and the
// allowlist botValidModelRef checks primary/fallback against. The backoffice
// selector renders whatever this catalog returns, so listing a model here is
// what makes it selectable by hand per restaurant.
var botAIProviders = []botAIProvider{
	{
		ID: botProviderMiniMax, Label: "MiniMax (Coding Plan)", Wire: "anthropic",
		Models: []string{"MiniMax-M3.1-Flash", "MiniMax-M4"},
	},
	{
		ID: botProviderZAI, Label: "Z.AI (GLM Coding Plan)", Wire: "openai",
		BaseURL: "https://api.z.ai/api/coding/paas/v4",
		Models:  []string{"glm-5.3-flash"},
	},
	{
		ID: botProviderOCGo, Label: "OpenCode Go", Wire: "openai",
		BaseURL: "https://opencode.ai/zen/go/v1",
		Models:  []string{"deepseek-v4.1-flash"},
	},
}

// botDefaultProviderChain (wa_bot_provider_chain_v1) is always appended after
// the restaurant's primary/fallback, so a provider outage or exhausted quota
// on one subscription never leaves a customer without an answer.
var botDefaultProviderChain = []string{
	"minimax/MiniMax-M4",
	"zai/glm-5.3-flash",
	"opencode-go/deepseek-v4.1-flash",
}

// botProviderEnvKeys: global env keys used when a restaurant has no stored key.
var botProviderEnvKeys = map[string][]string{
	botProviderZAI:  {"ZAI_API_KEY", "ZAI_CODING_PLAN"},
	botProviderOCGo: {"OPENCODE_GO_API_KEY", "OPENCODE_GO"},
}

// botKeyProviders are the providers whose API key can be configured.
var botKeyProviders = []string{botProviderMiniMax, botProviderZAI, botProviderOCGo, botProviderJev}

func botFindProvider(id string) (botAIProvider, bool) {
	for _, p := range botAIProviders {
		if p.ID == id {
			return p, true
		}
	}
	return botAIProvider{}, false
}

// botSplitModelRef parses "provider/model". A bare model (legacy tenant config
// like "MiniMax-M3") is treated as a MiniMax model.
func botSplitModelRef(ref string) (provider, model string) {
	ref = strings.TrimSpace(ref)
	if i := strings.Index(ref, "/"); i > 0 {
		return ref[:i], ref[i+1:]
	}
	return botProviderMiniMax, ref
}

func botValidModelRef(ref string) bool {
	provider, model := botSplitModelRef(ref)
	p, ok := botFindProvider(provider)
	if !ok || model == "" {
		return false
	}
	for _, m := range p.Models {
		if m == model {
			return true
		}
	}
	return false
}

func botProviderKeyAAD(restaurantID int, provider string) string {
	return fmt.Sprintf("restaurant:%d:ai_provider_key:%s", restaurantID, provider)
}

// botProviderKey returns the decrypted API key of a provider for a restaurant.
// MiniMax falls back to the existing MiniMax config (DB, then env) so the
// current production key keeps working with no migration step.
func (s *Server) botProviderKey(ctx context.Context, restaurantID int, provider string) string {
	var enc string
	err := s.db.QueryRowContext(ctx, nativeSQL(`SELECT api_key_encrypted FROM restaurant_ai_provider_keys WHERE restaurant_id = ? AND provider = ?`, `SELECT api_key_encrypted FROM restaurant_ai_provider_keys WHERE restaurant_id = ? AND app.norm(provider) = app.norm(?)`), restaurantID, provider).Scan(&enc)
	if err == nil && enc != "" {
		plain, derr := vault.DecryptBound(s.cfg.VaultKey, botProviderKeyAAD(restaurantID, provider), enc)
		if derr == nil && strings.TrimSpace(plain) != "" {
			return strings.TrimSpace(plain)
		}
		botCheckpoint("wa_bot_ai_providers_v1", "restaurant_id=%d provider=%s decrypt_failed", restaurantID, provider)
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) && !isSQLSchemaError(err) {
		botCheckpoint("wa_bot_ai_providers_v1", "restaurant_id=%d provider=%s load_error=%v", restaurantID, provider, err)
	}
	if provider == botProviderMiniMax {
		return s.resolveMiniMaxKey(ctx, restaurantID)
	}
	for _, name := range botProviderEnvKeys[provider] {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// botAIRouting is the resolved per-restaurant model routing.
type botAIRouting struct {
	PrimaryModel  string
	FallbackModel string
	Knowledge     []botKnowledgeChunk
}

func (s *Server) loadBotAIRouting(ctx context.Context, restaurantID int) botAIRouting {
	out := botAIRouting{PrimaryModel: botDefaultPrimaryModel, FallbackModel: botDefaultFallbackModel}
	var primary, fallback, knowledge sql.NullString
	err := s.db.QueryRowContext(ctx, portableSQL(`SELECT primary_model, fallback_model, knowledge_json FROM restaurant_bot_ai_config WHERE restaurant_id = ?`), restaurantID).Scan(&primary, &fallback, &knowledge)
	if err != nil {
		return out
	}
	if botValidModelRef(primary.String) {
		out.PrimaryModel = primary.String
	}
	if botValidModelRef(fallback.String) {
		out.FallbackModel = fallback.String
	}
	if strings.TrimSpace(knowledge.String) != "" {
		_ = json.Unmarshal([]byte(knowledge.String), &out.Knowledge)
	}
	return out
}

// ---------- backoffice endpoints (root-only IA tab) ----------

type botAIProviderStatus struct {
	Provider  string `json:"provider"`
	HasAPIKey bool   `json:"hasApiKey"`
	Mask      string `json:"mask"`
}

func (s *Server) botAIConfigPayload(ctx context.Context, restaurantID int) map[string]any {
	routing := s.loadBotAIRouting(ctx, restaurantID)
	keys := make([]botAIProviderStatus, 0, len(botKeyProviders))
	for _, p := range botKeyProviders {
		k := s.botProviderKey(ctx, restaurantID, p)
		keys = append(keys, botAIProviderStatus{Provider: p, HasAPIKey: k != "", Mask: maskAPIKey(k)})
	}
	knowledge := routing.Knowledge
	if len(knowledge) == 0 {
		knowledge = botDefaultKnowledge()
	}
	return map[string]any{
		"success":       true,
		"restaurantId":  restaurantID,
		"primaryModel":  routing.PrimaryModel,
		"fallbackModel": routing.FallbackModel,
		"providers":     botAIProviders,
		"keys":          keys,
		"knowledge":     knowledge,
	}
}

// GET /api/admin/bot/ai/{restaurantId}
func (s *Server) handleBOBotAIGet(w http.ResponseWriter, r *http.Request) {
	rid, ok := botSettingsRestaurantID(r)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "restaurantId inválido")
		return
	}
	httpx.WriteJSON(w, http.StatusOK, s.botAIConfigPayload(r.Context(), rid))
}

type botAIConfigPutRequest struct {
	PrimaryModel  string              `json:"primaryModel"`
	FallbackModel string              `json:"fallbackModel"`
	Knowledge     []botKnowledgeChunk `json:"knowledge"`
	// APIKeys: provider -> new key. Blank/absent keeps the stored ciphertext.
	APIKeys map[string]string `json:"apiKeys"`
}

// PUT /api/admin/bot/ai/{restaurantId}
func (s *Server) handleBOBotAIPut(w http.ResponseWriter, r *http.Request) {
	rid, ok := botSettingsRestaurantID(r)
	if !ok {
		httpx.WriteError(w, http.StatusBadRequest, "restaurantId inválido")
		return
	}
	var req botAIConfigPutRequest
	if err := readJSONBody(r, &req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "JSON inválido"})
		return
	}
	if !botValidModelRef(req.PrimaryModel) || (strings.TrimSpace(req.FallbackModel) != "" && !botValidModelRef(req.FallbackModel)) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Modelo no válido"})
		return
	}
	ctx := r.Context()
	for provider, key := range req.APIKeys {
		key = strings.TrimSpace(key)
		if key == "" || !botIsKeyProvider(provider) {
			continue
		}
		if strings.TrimSpace(s.cfg.VaultKey) == "" {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "VAULT_KEY no configurado"})
			return
		}
		enc, err := vault.EncryptBound(s.cfg.VaultKey, botProviderKeyAAD(rid, provider), key)
		if err != nil {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "No se pudo cifrar la clave"})
			return
		}
		if _, err := s.db.ExecContext(ctx, nativeSQL(`INSERT INTO restaurant_ai_provider_keys (restaurant_id, provider, api_key_encrypted) VALUES (?, ?, ?)
			ON DUPLICATE KEY UPDATE api_key_encrypted = VALUES(api_key_encrypted)`, `INSERT INTO restaurant_ai_provider_keys (restaurant_id, provider, api_key_encrypted) VALUES (?, ?, ?)
			ON CONFLICT (restaurant_id, provider) DO UPDATE SET api_key_encrypted = EXCLUDED.api_key_encrypted`), rid, provider, enc); err != nil {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error guardando la clave"})
			return
		}
		botCheckpoint("wa_bot_ai_providers_v1", "restaurant_id=%d provider=%s key_saved", rid, provider)
	}
	knowledge := botCleanKnowledge(req.Knowledge)
	rawKnowledge, _ := json.Marshal(knowledge)
	if _, err := s.db.ExecContext(ctx, nativeSQL(`INSERT INTO restaurant_bot_ai_config (restaurant_id, primary_model, fallback_model, knowledge_json) VALUES (?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE primary_model = VALUES(primary_model), fallback_model = VALUES(fallback_model), knowledge_json = VALUES(knowledge_json)`, `INSERT INTO restaurant_bot_ai_config (restaurant_id, primary_model, fallback_model, knowledge_json) VALUES (?, ?, ?, ?)
		ON CONFLICT (restaurant_id) DO UPDATE SET primary_model = EXCLUDED.primary_model, fallback_model = EXCLUDED.fallback_model, knowledge_json = EXCLUDED.knowledge_json`),
		rid, req.PrimaryModel, req.FallbackModel, string(rawKnowledge)); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error guardando la configuración"})
		return
	}
	s.botKnowledge.invalidate(rid)
	httpx.WriteJSON(w, http.StatusOK, s.botAIConfigPayload(ctx, rid))
}

func botIsKeyProvider(p string) bool {
	for _, k := range botKeyProviders {
		if k == p {
			return true
		}
	}
	return false
}
