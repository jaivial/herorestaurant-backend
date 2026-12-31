package config

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

// Bot output budget (wa_bot_thinking_budget_v1).
//
// The bot runs a reasoning model (MiniMax-M3.1-Flash): it answers with a
// thinking block that can eat the whole output budget on a big prompt, leaving
// the turn with no text and no tool call. The default leaves room for that
// reasoning, and BotMaxTokensCeiling is the hard maximum a turn may ask for.
const (
	BotDefaultMaxTokens = 4096
	BotMaxTokensCeiling = 8192
)

type MySQLConfig struct {
	Host     string
	Port     string
	User     string
	Password string
	DBName   string
}

type Config struct {
	Addr                       string
	StaticDir                  string
	CORSAllowOrigins           string
	AdminToken                 string
	BunnyPullBaseURL           string
	BunnyStorageZone           string
	BunnyStorageKey            string
	BunnyMemberPullBaseURL     string
	BunnyMemberStorageZone     string
	BunnyMemberStorageKey      string
	BunnyPrivateStorageZone    string
	BunnyPrivateStorageKey     string
	StockDocumentRetentionDays int
	CloudflareAPIToken         string
	CloudflareAPIEmail         string
	CloudflareAPIKey           string
	CloudflareAccountID        string
	CloudflareZoneID           string
	StripeSecretKey            string
	StripeWebhookSecret        string
	RegisterAPIToken           string // security token required on domain-register (anti-abuse)
	InstaticBasePort           int
	InstaticBaseDir            string
	InstaticServerDir          string
	InstaticMaxInstances       int
	InstaticSeedAdminEmail     string
	InstaticSeedAdminPassword  string
	OpenAIAPIKey               string
	OpenAIImageEditModel       string
	OpenAIImageEditURL         string
	OpenAITimeout              time.Duration
	OpenAIFetchTimeout         time.Duration
	OpenAIMaxInputBytes        int
	OpenAIMaxOutputBytes       int
	OpenAIConcurrency          int
	PreShiftReminderMinutes    int
	StockDigestHour            int
	GoogleClientID             string // google_reviews_ai_v1: OAuth web client + daily review sync hour
	GoogleClientSecret         string
	GoogleOAuthRedirectURL     string
	GoogleReviewsSyncHour      int
	MiniMaxAPIKey              string
	MiniMaxBaseURL             string
	BunnyStorageBaseURL        string
	MiniMaxModel               string
	VaultToken                 string
	// VaultKey is the shared bearer secret required by the admin API and its
	// WebSockets. Unlike VaultToken (encryption at rest) this authenticates
	// requests; it is injected server-side by the backoffice SSR proxy so it
	// never reaches the browser.
	VaultKey string
	// Coordination id: stripe_connect_multitenant_v1
	// BearerTokenKey is a second server-to-server secret the backoffice SSR
	// sends on every /admin request (X-Bearer-Token), independent from
	// VaultKey, so leaking one does not open the admin API.
	BearerTokenKey string
	// BackofficeVaultKey encrypts tenant payment data at rest (connected
	// Stripe account, onboarding snapshot). Separate from VaultToken so a
	// dump of the DB plus the older key reveals nothing.
	BackofficeVaultKey string
	// VerifactuVaultKey seals the tenants' VERI*FACTU certificates (.p12 and
	// password) at rest. Dedicated key: a DB dump plus any other key reveals
	// no certificate. Coordination id: verifactu_multitenant_v1
	VerifactuVaultKey string
	// Platform Stripe account (Connect). Tenants never hold Stripe keys.
	StripePlatformSecretKey     string
	StripeConnectWebhookSecret  string
	StripePlatformFeePercent    float64
	MiniMaxTranslateTimeout     time.Duration
	MiniMaxTranslateConcurrency int
	StockOCRProvider            string
	PaddleOCRGatewayURL         string
	PaddleOCRModel              string
	PaddleOCRTimeout            time.Duration
	BotModel                    string
	// BotSameDayContactPhone is the phone handed to customers when a same-day
	// booking operation has to be refused: it overrides the tenant contact
	// phone so the number that actually answers during service is the one
	// shown in the notice and in the contact card.
	BotSameDayContactPhone string
	BotTimeout             time.Duration
	BotMaxTokens           int
	BotMaxIterations       int
	BotContextSQLitePath   string
	// wa_bot_store_pg_v1: "sqlite" (default) or "postgres". No fallback between them.
	BotContextDriver             string
	BotContextPostgresDSN        string
	BotContextPostgresAllowEmpty bool
	// BotContextPostgresSchema pins the context store to a schema of the unified
	// DB ("bot_context"); "" keeps the separate bot DB (sqldb_native_pg_v1).
	BotContextPostgresSchema string
	// DBDriver selects the business DB driver: "mysql" (default, unchanged) or
	// "postgres" (refused at startup until the native port is complete).
	DBDriver         string
	DatabaseURL      string
	BotDailyTurnsCap int
	// BotPipelineURL is the DSPy decision pipeline sidecar (wa_bot_dspy_pipeline_v1).
	BotPipelineURL string
	// BackofficeInternalURL is the backoffice server the backend calls for the
	// campaign design engine and email compiler (campaign_tools_v1). In prod
	// both run on the host network, so loopback + the backoffice PORT.
	BackofficeInternalURL string
	// BotPrivilegedGroupJIDs lists the WhatsApp group JIDs (@g.us) that run
	// bot turns with the full forky assistant tool registry (coordination id:
	// wa_bot_privileged_group_v1). Empty disables the feature entirely.
	BotPrivilegedGroupJIDs   []string
	AssistantModel           string
	AssistantTimeout         time.Duration
	AssistantMaxTokens       int
	AssistantHistoryLimit    int
	AssistantPublicRateLimit int
	BotPublicWebhookURL      string
	EvolutionWebhookSecret   string
	SMTPHost                 string
	SMTPPort                 int
	SMTPUsername             string
	SMTPPassword             string
	MySQL                    MySQLConfig
}

func Load() Config {
	port := getenv("PORT", "8080")
	// Never expose an additional public listener while staging a green slot.
	bind := ""
	if os.Getenv("NVC_LOOPBACK_ONLY") == "1" {
		bind = "127.0.0.1"
	}
	defaultPull := getenv("BUNNY_PULL_BASE_URL", "https://villacarmenmedia.b-cdn.net")
	defaultMembersPull := getenv("BUNNY_MEMBERS_PULL_BASE_URL", "https://herorestaurantmedia.b-cdn.net")
	defaultKey := os.Getenv("BUNNY_STORAGE_ACCESS_KEY")

	return Config{
		Addr:                         bind + ":" + port,
		StaticDir:                    os.Getenv("STATIC_DIR"),
		CORSAllowOrigins:             os.Getenv("CORS_ALLOW_ORIGINS"),
		AdminToken:                   os.Getenv("ADMIN_TOKEN"),
		BunnyPullBaseURL:             defaultPull,
		BunnyStorageZone:             getenv("BUNNY_STORAGE_ZONE", "villacarmen"),
		BunnyStorageKey:              defaultKey,
		BunnyMemberPullBaseURL:       defaultMembersPull,
		BunnyMemberStorageZone:       getenv("BUNNY_MEMBERS_STORAGE_ZONE", "herorestaurant"),
		BunnyMemberStorageKey:        getenv("BUNNY_MEMBERS_STORAGE_ACCESS_KEY", defaultKey),
		BunnyPrivateStorageZone:      strings.TrimSpace(os.Getenv("BUNNY_PRIVATE_STORAGE_ZONE")),
		BunnyPrivateStorageKey:       strings.TrimSpace(os.Getenv("BUNNY_PRIVATE_STORAGE_ACCESS_KEY")),
		StockDocumentRetentionDays:   getenvInt("STOCK_DOCUMENT_RETENTION_DAYS", 365, 1, 3650),
		CloudflareAPIToken:           os.Getenv("CLOUDFLARE_API_TOKEN"),
		CloudflareAPIEmail:           os.Getenv("CLOUDFLARE_API_EMAIL"),
		CloudflareAPIKey:             os.Getenv("CLOUDFLARE_API_KEY"),
		CloudflareAccountID:          os.Getenv("CLOUDFLARE_ACCOUNT_ID"),
		CloudflareZoneID:             os.Getenv("CLOUDFLARE_ZONE_ID"),
		StripeSecretKey:              strings.TrimSpace(os.Getenv("STRIPE_SECRET_KEY")),
		StripeWebhookSecret:          strings.TrimSpace(os.Getenv("STRIPE_WEBHOOK_SECRET")),
		RegisterAPIToken:             strings.TrimSpace(os.Getenv("REGISTER_API_TOKEN")),
		InstaticBasePort:             getenvInt("INSTATIC_BASE_PORT", 39000, 1, 65535),
		InstaticBaseDir:              getenv("INSTATIC_BASE_DIR", "/var/lib/instatic"),
		InstaticServerDir:            getenv("INSTATIC_SERVER_DIR", "/var/www/newvillacarmen/backend/third_party/instatic"),
		InstaticMaxInstances:         getenvInt("INSTATIC_MAX_INSTANCES", 8, 1, 256),
		InstaticSeedAdminEmail:       getenv("INSTATIC_SEED_ADMIN_EMAIL", "website@menustudioai.com"),
		InstaticSeedAdminPassword:    strings.TrimSpace(os.Getenv("INSTATIC_SEED_ADMIN_PASSWORD")),
		OpenAIAPIKey:                 strings.TrimSpace(getenvFirst([]string{"WAVESPEED_API_KEY"}, "")),
		OpenAIImageEditModel:         getenvFirst([]string{"WAVESPEED_IMAGE_EDIT_MODEL", "OPENAI_IMAGE_EDIT_MODEL", "OPENAI_IMAGE_MODEL"}, "openai/gpt-image-1.5/edit"),
		OpenAIImageEditURL:           getenvFirst([]string{"WAVESPEED_IMAGE_EDIT_URL", "OPENAI_IMAGE_EDIT_URL", "OPENAI_IMAGE_URL"}, "https://api.wavespeed.ai/api/v3/openai/gpt-image-1.5/edit"),
		OpenAITimeout:                time.Duration(getenvIntFirst([]string{"WAVESPEED_IMAGE_TIMEOUT_SECONDS", "OPENAI_IMAGE_TIMEOUT_SECONDS", "OPENAI_IMAGE_EDIT_TIMEOUT_SECONDS"}, 180, 5, 600)) * time.Second,
		OpenAIFetchTimeout:           time.Duration(getenvIntFirst([]string{"WAVESPEED_IMAGE_FETCH_TIMEOUT_SECONDS", "OPENAI_IMAGE_FETCH_TIMEOUT_SECONDS", "OPENAI_IMAGE_EDIT_FETCH_TIMEOUT_SECONDS"}, 30, 5, 180)) * time.Second,
		OpenAIMaxInputBytes:          getenvIntFirst([]string{"WAVESPEED_IMAGE_MAX_INPUT_BYTES", "OPENAI_IMAGE_MAX_INPUT_BYTES"}, 8<<20, 1<<20, 32<<20),
		OpenAIMaxOutputBytes:         getenvIntFirst([]string{"WAVESPEED_IMAGE_MAX_OUTPUT_BYTES", "OPENAI_IMAGE_MAX_OUTPUT_BYTES"}, 8<<20, 64*1024, 64<<20),
		OpenAIConcurrency:            getenvIntFirst([]string{"WAVESPEED_IMAGE_CONCURRENCY", "OPENAI_IMAGE_CONCURRENCY", "OPENAI_IMAGE_EDIT_CONCURRENCY"}, 2, 1, 32),
		PreShiftReminderMinutes:      getenvIntFirst([]string{"PRE_SHIFT_REMINDER_MINUTES", "PRESHIFT_REMINDER_MINUTES"}, 10, 5, 10),
		StockDigestHour:              getenvIntFirst([]string{"STOCK_DIGEST_HOUR"}, 8, 0, 23),
		GoogleClientID:               strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_ID")),
		GoogleClientSecret:           strings.TrimSpace(os.Getenv("GOOGLE_CLIENT_SECRET")),
		GoogleOAuthRedirectURL:       strings.TrimSpace(os.Getenv("GOOGLE_OAUTH_REDIRECT_URL")),
		GoogleReviewsSyncHour:        getenvInt("GOOGLE_REVIEWS_SYNC_HOUR", 10, 0, 23),
		MiniMaxAPIKey:                strings.TrimSpace(os.Getenv("MINIMAX_API_KEY")),
		MiniMaxBaseURL:               strings.TrimRight(getenv("MINIMAX_BASE_URL", "https://api.minimax.io/anthropic"), "/"),
		MiniMaxModel:                 getenv("MINIMAX_MODEL", "MiniMax-M3.1-Flash"),
		VaultToken:                   strings.TrimSpace(os.Getenv("VAULT_TOKEN")),
		VaultKey:                     strings.TrimSpace(os.Getenv("VAULT_KEY")),
		BearerTokenKey:               strings.TrimSpace(os.Getenv("BEARER_TOKEN_KEY")),
		BackofficeVaultKey:           strings.TrimSpace(os.Getenv("BACKOFFICE_VAULT_KEY")),
		VerifactuVaultKey:            strings.TrimSpace(os.Getenv("VERIFACTU_VAULT_KEY")),
		StripePlatformSecretKey:      strings.TrimSpace(getenvFirst([]string{"STRIPE_PLATFORM_SECRET_KEY", "STRIPE_RESTRICTED_KEY"}, "")),
		StripeConnectWebhookSecret:   strings.TrimSpace(os.Getenv("STRIPE_CONNECT_WEBHOOK_SECRET")),
		StripePlatformFeePercent:     getenvFloat("STRIPE_PLATFORM_FEE_PERCENT", 0, 0, 30),
		MiniMaxTranslateTimeout:      time.Duration(getenvInt("MINIMAX_TRANSLATE_TIMEOUT_SECONDS", 20, 5, 120)) * time.Second,
		MiniMaxTranslateConcurrency:  getenvInt("MINIMAX_TRANSLATE_CONCURRENCY", 4, 1, 32),
		StockOCRProvider:             strings.ToLower(strings.TrimSpace(getenv("STOCK_OCR_PROVIDER", "minimax"))),
		PaddleOCRGatewayURL:          strings.TrimRight(strings.TrimSpace(getenv("PADDLEOCR_GATEWAY_URL", "http://127.0.0.1:8090")), "/"),
		PaddleOCRModel:               getenv("PADDLEOCR_MODEL", "PaddleOCR-VL-1.6"),
		PaddleOCRTimeout:             time.Duration(getenvInt("PADDLEOCR_TIMEOUT_SECONDS", 180, 5, 900)) * time.Second,
		BotModel:                     getenv("BOT_MINIMAX_MODEL", getenv("MINIMAX_MODEL", "MiniMax-M3.1-Flash")),
		BotSameDayContactPhone:       strings.TrimSpace(os.Getenv("BOT_SAME_DAY_CONTACT_PHONE")),
		BotTimeout:                   time.Duration(getenvInt("BOT_MINIMAX_TIMEOUT_SECONDS", 45, 5, 300)) * time.Second,
		BotMaxTokens:                 getenvInt("BOT_MINIMAX_MAX_TOKENS", BotDefaultMaxTokens, 128, BotMaxTokensCeiling),
		BotMaxIterations:             getenvInt("BOT_MAX_ITERATIONS", 0, 0, 1000),
		BotContextSQLitePath:         strings.TrimSpace(getenv("BOT_CONTEXT_SQLITE_PATH", "./data/whatsapp-bot-context.sqlite")),
		BotContextDriver:             strings.ToLower(strings.TrimSpace(getenv("BOT_CONTEXT_DRIVER", "sqlite"))),
		BotContextPostgresDSN:        strings.TrimSpace(getenv("BOT_CONTEXT_POSTGRES_DSN", "")),
		BotContextPostgresAllowEmpty: strings.TrimSpace(getenv("BOT_CONTEXT_POSTGRES_ALLOW_EMPTY", "")) == "1",
		BotContextPostgresSchema:     strings.TrimSpace(getenv("BOT_CONTEXT_POSTGRES_SCHEMA", "")),
		DBDriver:                     strings.ToLower(strings.TrimSpace(getenv("DB_DRIVER", "mysql"))),
		DatabaseURL:                  strings.TrimSpace(getenv("DATABASE_URL", "")),
		BotPipelineURL:               strings.TrimSpace(getenv("BOT_PIPELINE_URL", "http://127.0.0.1:18195")),
		BackofficeInternalURL:        strings.TrimRight(strings.TrimSpace(getenv("BACKOFFICE_INTERNAL_URL", "http://127.0.0.1:3011")), "/"),
		BotDailyTurnsCap:             getenvInt("BOT_DAILY_TURNS_CAP", 2000, 1, 1000000),
		// wa_bot_privileged_group_v1: comma and/or space separated @g.us JIDs.
		BotPrivilegedGroupJIDs:   botPrivilegedGroupJIDsFromEnv(getenv("BOT_PRIVILEGED_GROUP_JIDS", "")),
		AssistantModel:           getenv("ASSISTANT_MINIMAX_MODEL", getenv("MINIMAX_MODEL", "MiniMax-M3.1-Flash")),
		AssistantTimeout:         time.Duration(getenvInt("ASSISTANT_TIMEOUT_SECONDS", 60, 5, 600)) * time.Second,
		AssistantMaxTokens:       getenvInt("ASSISTANT_MAX_TOKENS", 1024, 128, 8192),
		AssistantHistoryLimit:    getenvInt("ASSISTANT_HISTORY_LIMIT", 20, 2, 100),
		AssistantPublicRateLimit: getenvInt("ASSISTANT_PUBLIC_RATE_LIMIT", 20, 1, 1000),
		BotPublicWebhookURL:      strings.TrimRight(strings.TrimSpace(os.Getenv("BOT_PUBLIC_WEBHOOK_URL")), "/"),
		EvolutionWebhookSecret:   strings.TrimSpace(os.Getenv("EVOLUTION_WEBHOOK_SECRET")),
		SMTPHost:                 strings.TrimSpace(os.Getenv("SMTP_HOST")),
		SMTPPort:                 getenvInt("SMTP_PORT", 587, 1, 65535),
		SMTPUsername:             strings.TrimSpace(os.Getenv("SMTP_USERNAME")),
		SMTPPassword:             os.Getenv("SMTP_PASSWORD"),
		MySQL: MySQLConfig{
			Host:     getenv("DB_HOST", "127.0.0.1"),
			Port:     getenv("DB_PORT", "3306"),
			User:     getenv("DB_USER", "villacarmen"),
			Password: getenv("DB_PASSWORD", "villacarmen"),
			DBName:   getenv("DB_NAME", "villacarmen"),
		},
	}
}

// IsProduction reports whether the app runs in production, as declared by
// APP_ENV or ENV set to "production" (case-insensitive).
func IsProduction() bool {
	for _, key := range []string{"APP_ENV", "ENV"} {
		if strings.EqualFold(strings.TrimSpace(os.Getenv(key)), "production") {
			return true
		}
	}
	return false
}

// Validate checks that the secrets guarding the admin API are configured.
// In production an empty VAULT_KEY or ADMIN_TOKEN silently disables every
// admin authentication guard, so startup must fail closed. Outside
// production the dev convenience is kept and only a warning is logged.
func (c Config) Validate() error {
	var missing []string
	if strings.TrimSpace(c.VaultKey) == "" {
		missing = append(missing, "VAULT_KEY")
	}
	if strings.TrimSpace(c.AdminToken) == "" {
		missing = append(missing, "ADMIN_TOKEN")
	}
	if strings.TrimSpace(c.BearerTokenKey) == "" {
		missing = append(missing, "BEARER_TOKEN_KEY")
	}
	if strings.TrimSpace(c.BackofficeVaultKey) == "" {
		missing = append(missing, "BACKOFFICE_VAULT_KEY")
	}
	if len(missing) == 0 {
		return nil
	}
	if IsProduction() {
		return fmt.Errorf("missing required secret(s) %s: admin API authentication would be disabled", strings.Join(missing, ", "))
	}
	log.Printf("WARNING: %s empty - admin API authentication is DISABLED", strings.Join(missing, ", "))
	return nil
}

func getenv(key, fallback string) string {
	val := os.Getenv(key)
	if val == "" {
		return fallback
	}
	return val
}

// botPrivilegedGroupJIDsFromEnv parses BOT_PRIVILEGED_GROUP_JIDS: comma and/or
// space separated WhatsApp group JIDs, trimmed, with only values ending in
// @g.us kept (wa_bot_privileged_group_v1). Empty input yields nil, which keeps
// the privileged-group feature completely off.
func botPrivilegedGroupJIDsFromEnv(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '	' || r == '\n' || r == '\r' || r == ';'
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.TrimSpace(f)
		if f == "" || !strings.HasSuffix(f, "@g.us") {
			continue
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func getenvFirst(keys []string, fallback string) string {
	for _, key := range keys {
		val := strings.TrimSpace(os.Getenv(key))
		if val != "" {
			return val
		}
	}
	return fallback
}

func getenvFloat(key string, fallback, min, max float64) float64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v < min || v > max {
		return fallback
	}
	return v
}

func getenvInt(key string, fallback int, min int, max int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if min > 0 && v < min {
		return fallback
	}
	if max > 0 && v > max {
		return fallback
	}
	return v
}

func getenvIntFirst(keys []string, fallback int, min int, max int) int {
	for _, key := range keys {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		v, err := strconv.Atoi(raw)
		if err != nil {
			return fallback
		}
		if min > 0 && v < min {
			return fallback
		}
		if max > 0 && v > max {
			return fallback
		}
		return v
	}
	return fallback
}
