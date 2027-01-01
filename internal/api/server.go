package api

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"preactvillacarmen/internal/cache"
	"preactvillacarmen/internal/config"
	"preactvillacarmen/internal/httpx"
)

type Server struct {
	mailLive              mailHub
	db                    *sql.DB
	cfg                   config.Config
	tenantCache           tenantDomainCache
	giftCardsQueueOnly    bool
	fichajeHub            *boFichajeHub
	stripeConnectHub      *boFichajeHub // stripe_connect_multitenant_v1.ws
	globalHub             *boFichajeHub // global_socket_v1: /admin/ws
	tablesHub             *boTablesHub
	sheetHub              *sheetWSHub
	groupMenusV2AIHub     *boGroupMenuV2AIHub
	groupMenusV2AIQueue   chan struct{}
	vinoAIHub             *boVinoAIHub
	comidaAIHub           *boComidaAIHub
	whatsappConnectionHub *boWhatsAppConnectionHub
	boCache               *cache.Cache // bo_redis_cache_v1
	rateMu                sync.Mutex
	spaOnce               sync.Once
	spaHandler            http.Handler
	// seoLiveIndex is the live public index (sitemap + item route status
	// codes). Read from the sync timer goroutine, so it is an atomic pointer.
	// Coordination id: seo_live_index_v1
	seoLiveIndex     atomic.Pointer[seoLiveIndex]
	specialPages     specialPagesCache // special_menu_schedule_v1
	publicGroupMenus publicGroupMenusWatchSet
	// fichajeMu serializes check-then-write clock operations. The active-entry
	// invariant must hold even when two kiosk requests arrive concurrently.
	fichajeMu sync.Mutex
	// scheduleMu protects overlap validation followed by schedule writes.
	scheduleMu           sync.Mutex
	rateLimit            map[string]*rateLimitState
	botSeenMu            sync.Mutex
	botSeen              map[string]int64
	botCapMu             sync.Mutex
	botCapDay            string
	botCapCount          map[int]int
	botSem               chan struct{} // bounds concurrent inbound agent turns
	botConversation      *botConversationStore
	botKnowledge         *botKnowledgeIndex
	botBursts            *botBurstCoalescer
	provisionMu          sync.Mutex // ponytail: serializes UAZAPI provisioning; single-instance only — use a DB lock if you run multiple backend replicas
	instatic             *instaticManager
	siteBuilderHub       *siteBuilderWSHub
	assistantRateMu      sync.Mutex
	assistantRateBuckets map[string]*assistantRateBucket
	// assistantKeepalive overrides the WebSocket keepalive timings; zero means
	// production defaults. Set once at construction, read-only afterwards.
	assistantKeepalive assistantKeepaliveConfig
	confirmationStore  *confirmationStore
	sessionCache       *boSessionCache
	bunnyCredsCache    *bunnyCredentialsCache
	minimaxStoreCache  *minimaxStoreCache
}

// assistantKeepaliveConfig lets tests shorten the assistant WebSocket timings.
type assistantKeepaliveConfig struct {
	readTimeout  time.Duration
	pingInterval time.Duration
}

func NewServer(db *sql.DB, cfg config.Config) *Server {
	botConversation, err := newBotConversationStoreFor(cfg)
	if err != nil {
		panic(fmt.Sprintf("initialize WhatsApp bot context store: %v", err))
	}
	// wa_bot_image_read_v1: the photos of the privileged chats and their
	// readings survive a restart (a deploy wiped the bill of a pending invoice).
	if err := botChatImages.attach(botConversation.DB()); err != nil {
		log.Printf("[bot] chat_images not durable: %v", err)
	}
	aiConcurrency := cfg.OpenAIConcurrency
	if aiConcurrency <= 0 {
		aiConcurrency = 1
	}
	queueOnly := strings.TrimSpace(os.Getenv("NVC_GIFT_CARDS_QUEUE_ONLY"))
	s := &Server{
		db:                    db,
		cfg:                   cfg,
		giftCardsQueueOnly:    queueOnly != "" && queueOnly != "0",
		fichajeHub:            newBOFichajeHub(),
		stripeConnectHub:      newBOFichajeHub(),
		globalHub:             newBOFichajeHub(),
		tablesHub:             newBOTablesHub(),
		sheetHub:              newSheetWSHub(),
		groupMenusV2AIHub:     newBOGroupMenuV2AIHub(),
		groupMenusV2AIQueue:   make(chan struct{}, aiConcurrency),
		vinoAIHub:             newBOVinoAIHub(),
		comidaAIHub:           newBOComidaAIHub(),
		whatsappConnectionHub: newBOWAConnectionHub(),
		rateLimit:             make(map[string]*rateLimitState),
		botSem:                make(chan struct{}, botMaxConcurrentTurns),
		botConversation:       botConversation,
		botKnowledge:          newBotKnowledgeIndex(botConversation.DB()),
		botBursts:             newBotBurstCoalescer(),
		confirmationStore:     newConfirmationStore(db),
		sessionCache:          newBOSessionCache(30 * time.Second),
		bunnyCredsCache:       newBunnyCredentialsCache(),
		minimaxStoreCache:     newMiniMaxStoreCache(),
	}

	// bo_redis_cache_v1: optional Redis cache-aside for hot /admin GETs.
	// Disabled silently when REDIS_ADDR is empty or Redis is unreachable.
	if c, err := cache.New(os.Getenv("REDIS_ADDR")); err != nil {
		log.Printf("[cache] redis unavailable, caching disabled: %v", err)
	} else if c != nil {
		s.boCache = c
		log.Printf("[cache] redis cache-aside enabled (ttl 15s)")
	}
	s.instatic = newInstaticManager(db, cfg)
	s.instatic.StartSupervisor()
	s.siteBuilderHub = newSiteBuilderWSHub()
	if s.giftCardsQueueOnly {
		log.Print("[gift_cards_v1] queue only: provider calls disabled")
	}
	// bo_dev_workers_gate_v1: a dev clone serving a copied production-like DB
	// (e.g. an offline desktop migration) must not start background workers:
	// they write audit/failure rows and can attempt external sends against
	// copied customer data. Fail closed: any non-empty value other than an
	// explicit "0" disables the loops (a typo can never enable them); unset or
	// empty keeps the production default UNCHANGED. The raw value is never
	// logged: it may be a misconfiguration or a secret.
	if v := strings.TrimSpace(os.Getenv("BO_DISABLE_BACKGROUND_WORKERS")); v != "" && v != "0" {
		log.Printf("[workers] background loops disabled by BO_DISABLE_BACKGROUND_WORKERS (dev mode): fichaje, campaign-bounce, pre-shift, stock, booking-reminder, wa-outbox, wa-watchdog, bot-pipeline-demo not started")
	} else {
		go s.runBOFichajeAutoCutLoop()
		go s.runCampaignBounceLoop(context.Background()) // camp_bounce_sync_v1
		go s.runPreShiftReminderLoop(context.Background())
		go s.runStockDigestLoop(context.Background())
		go s.runBookingReminderLoop(context.Background())
		if !s.giftCardsQueueOnly {
			go s.runGiftCardDeliveryLoop(context.Background())
		}
		go s.runWhatsAppOutboxLoop(context.Background())
		go s.runWhatsAppWatchdogLoop(context.Background()) // wa_connection_watchdog_v1
		go s.runBotPipelineDemoLoop(context.Background())  // wa_bot_dspy_compiled_v4
		go s.botInboundRecover()                           // wa_bot_inbound_queue_v1
		go s.runGoogleReviewsLoop(context.Background())    // google_reviews_ai_v1
	}
	return s
}

func (s *Server) Routes() http.Handler {
	r := chi.NewRouter()
	// Keep the native SSE writer: chi's compression wrapper hides flush errors.
	compress := middleware.Compress(5)
	r.Use(func(next http.Handler) http.Handler {
		compressed := compress(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.TrimPrefix(r.URL.Path, "/api") == publicGroupMenusEventsPath {
				next.ServeHTTP(w, r)
				return
			}
			compressed.ServeHTTP(w, r)
		})
	})
	websiteBuilder := newWebsiteBuilder(s)

	// The public site has one canonical HTTPS host. Resolve legacy routes here
	// as well as in the SPA fallback so the bare host needs only one 301 even
	// when the old URL also changes path or a menu later gets an SEO slug.
	if s.cfg.StaticDir != "" {
		r.Use(canonicalPublicHost(readSEORoutesManifest(os.DirFS(s.cfg.StaticDir))))
	}

	// Restaurant website virtual host: `<slug>.<app_base_url>` → instatic.
	// Runs before path routing so restaurant sites never hit admin/API routes.
	// Non-restaurant hosts fall through to normal routing.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/api") {
			case publicGroupMenusEventsPath, publicGroupMenusSnapshotPath:
				// The live catalogue is an API even on a host with a static site bundle.
				next.ServeHTTP(w, r)
			default:
				s.serveRestaurantSiteIfHost(w, r, next)
			}
		})
	})

	// CORS for API and legacy endpoints.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := strings.TrimSpace(r.Header.Get("Origin"))
			allowedOrigin := s.resolveAllowedOrigin(origin)
			if allowedOrigin != "" {
				w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Admin-Token, X-Api-Token, X-Vault-Key, X-Bearer-Token")
			}

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	})

	// Backoffice (new React SSR dashboard).
	// Strip /api prefix for /api/admin/* routes to make them work with /admin handlers.
	// /api/plugin/* is exempted: the ChatGPT plugin publishes absolute
	// connector URLs in its manifest, so its prefix must survive intact.
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/plugin") {
				next.ServeHTTP(w, r)
				return
			}
			if strings.HasPrefix(r.URL.Path, "/api/admin") {
				r.URL.Path = strings.Replace(r.URL.Path, "/api/admin", "/admin", 1)
			} else if strings.HasPrefix(r.URL.Path, "/api/") {
				r.URL.Path = strings.TrimPrefix(r.URL.Path, "/api")
			}
			next.ServeHTTP(w, r)
		})
	})

	// SPA pages that collide with root-level API routes: navigations get the
	// shell, API calls fall through. Registered before routing.
	r.Use(s.spaNavigationSplit)

	r.Get("/healthz", s.handleHealthz)

	// ChatGPT plugin (chatgpt_plugin_v1). Registered after the middleware
	// stack so the public manifest endpoints and the authenticated
	// /api/plugin surface coexist with the backoffice routes.
	s.MountChatGPTPlugin(r)

	// MCP server (mcp_server_v1). Mounted after the middleware stack so the
	// OAuth discovery documents stay reachable at the paths MCP clients probe.
	// Its paths are absolute (/mcp, /.well-known/oauth-*), so the /api prefix
	// rewrite does not affect them.
	s.MountMCP(r)

	r.Route("/admin", func(r chi.Router) {
		// Shared-secret layer for the whole admin API and its WebSockets, injected
		// server-side by the backoffice SSR proxy. No-op when VAULT_KEY is unset.
		r.Use(s.requireVaultKey)
		// Coordination id: stripe_connect_multitenant_v1 - second secret.
		r.Use(s.requireBearerToken)
		if s.boCache != nil {
			r.Use(s.boCache.Middleware(boSessionCookieName))
		}
		reservasGate := s.requireBOSection(boSectionReservas)
		// Coordination id: seo_item_persistent_pages_v1 - menu writes sync the dish pages.
		menusGate := s.seoItemSyncAfterMenuWrite(s.requireBOSection(boSectionMenus))
		ajustesGate := s.requireBOSection(boSectionAjustes)
		miembrosGate := s.requireBOSection(boSectionMiembros)
		fichajeGate := s.requireBOSection(boSectionFichaje)
		horariosGate := s.requireBOSection(boSectionHorarios)
		facturasGate := s.requireBOSection(boSectionFacturas)
		stockVersionGate := s.requireBOCapability(boCapabilityStock)
		stockViewGate := s.requireBOStockPermission(stockPermissionView)
		stockTransferGate := s.requireBOStockPermission(stockPermissionTransfer)
		stockItemsGate := s.requireBOStockPermission(stockPermissionItemsManage)
		stockWarehousesGate := s.requireBOStockPermission(stockPermissionWarehousesManage)
		stockCountPerformGate := s.requireBOStockPermission(stockPermissionCountPerform)
		stockCountCloseGate := s.requireBOStockPermission(stockPermissionCountClose)
		stockRecipesViewGate := s.requireBOStockPermission(stockPermissionRecipesView)
		stockRecipesManageGate := s.requireBOStockPermission(stockPermissionRecipesManage)
		stockProductionGate := s.requireBOStockPermission(stockPermissionProduction)
		stockForecastGate := s.requireBOStockPermission(stockPermissionForecastView)
		stockOCRUploadGate := s.requireBOStockPermission(stockPermissionOCRUpload)
		stockOCRConfirmGate := s.requireBOStockPermission(stockPermissionOCRConfirm)
		stockCostsViewGate := s.requireBOStockPermission(stockPermissionCostsView)
		stockCostsManageGate := s.requireBOStockPermission(stockPermissionCostsManage)
		stockSettingsGate := s.requireBOStockPermission(stockPermissionSettingsManage)
		posViewGate := s.requireBOPOSPermission(posPermissionView)
		posSellGate := s.requireBOPOSPermission(posPermissionSell)
		posVisitManageGate := s.requireBOPOSPermission(posPermissionVisitManage)
		posLineVoidGate := s.requireBOPOSPermission(posPermissionLineVoid)
		posDiscountGate := s.requireBOPOSPermission(posPermissionDiscount)
		posCheckoutGate := s.requireBOPOSPermission(posPermissionCheckout)
		posRefundGate := s.requireBOPOSPermission(posPermissionRefund)
		posShiftGate := s.requireBOPOSPermission(posPermissionShiftManage)
		posCatalogGate := s.requireBOPOSPermission(posPermissionCatalog)
		posStockMappingGate := s.requireBOPOSPermission(posPermissionStockMapping)
		posCoversAdjustGate := s.requireBOPOSPermission(posPermissionCoversAdjust)
		posReportsGate := s.requireBOPOSPermission(posPermissionReports)
		posSettingsGate := s.requireBOPOSPermission(posPermissionSettings)
		posKitchenGate := s.requireBOPOSPermission(posPermissionKitchen)
		statisticsGate := s.requireBOSection(boSectionEstadisticas)
		rolesAdminGate := s.requireBORoleImportanceAtLeast(90)
		rootOnlyGate := s.requireBORoleImportanceAtLeast(100)

		r.Post("/login", s.handleBOLogin)
		r.Post("/logout", s.handleBOLogout)

		// Error reporting from the backoffice ErrorBoundary.
		// Does not require authentication — errors should be logged even if the
		// session is broken. The request is fire-and-forget from the client.
		r.Post("/errors", s.handleAdminErrorReport)

		r.Post("/invitations/validate", s.handleBOInvitationValidate)
		r.Post("/invitations/onboarding/start", s.handleBOInvitationOnboardingStart)
		r.Get("/invitations/onboarding/{guid}", s.handleBOInvitationOnboardingGet)
		r.Post("/invitations/onboarding/{guid}/profile", s.handleBOInvitationOnboardingProfile)
		r.Post("/invitations/onboarding/{guid}/avatar", s.handleBOInvitationOnboardingAvatar)
		r.Post("/invitations/onboarding/{guid}/password", s.handleBOInvitationOnboardingPassword)
		r.Post("/password-resets/validate", s.handleBOPasswordResetValidate)
		r.Post("/password-resets/confirm", s.handleBOPasswordResetConfirm)

		r.With(s.requireBOSession).Get("/me", s.handleBOMe)
		r.With(s.requireBOSession).Put("/me/preferences", s.handleBOPreferencesSet)
		r.With(s.requireBOSession).Post("/me/password", s.handleBOSetPassword)
		r.With(s.requireBOSession).Post("/active-restaurant", s.handleBOSetActiveRestaurant)

		r.With(s.requireBOSession, reservasGate).Get("/dashboard/metrics", s.handleBODashboardMetrics)
		r.With(s.requireBOSession, menusGate).Get("/comida/counts", s.handleBOComidaCounts)

		r.With(s.requireBOSession, reservasGate).Get("/calendar", s.handleBOCalendarMonth)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/stream", s.handleBOBookingsStream) // bookings_realtime_v1

		r.With(s.requireBOSession, reservasGate).Get("/bookings", s.handleBOBookingsList)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/search", s.handleBOBookingsSearch)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/export", s.handleBOBookingsExport)
		// Coordination id: booking_documents_v1 - documents attached to a booking.
		// The upload travels over the socket; REST only lists and serves.
		r.With(s.requireBOSession, reservasGate).Get("/bookings/documents/ws", s.handleBOBookingDocumentsWS)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/documents/{docId}/file", s.handleBOBookingDocumentFile)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/{id}/documents", s.handleBOBookingDocumentsList)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/{id}", s.handleBOBookingGet)
		// Coordination id: special_booking_qr_v1
		r.With(s.requireBOSession, reservasGate).Get("/bookings/{id}/qr", s.handleBOBookingQR)
		// Coordination id: special_booking_receipt_proxy_v1
		r.With(s.requireBOSession, reservasGate).Get("/bookings/{id}/receipt.pdf", s.handleBOBookingReceiptPDF)
		r.With(s.requireBOSession, reservasGate).Post("/bookings", s.handleBOBookingCreate)
		r.With(s.requireBOSession, reservasGate).Patch("/bookings/{id}", s.handleBOBookingPatch)
		r.With(s.requireBOSession, reservasGate).Post("/bookings/{id}/cancel", s.handleBOBookingCancel)
		// Coordination id: booking_confirmation_resend_v1 - re-send the booking
		// confirmation WhatsApp (summary + QR + regenerated adelanto receipt).
		r.With(s.requireBOSession, reservasGate).Post("/bookings/{id}/resend-confirmation", s.handleBOBookingResendConfirmation)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/cancelled", s.handleBOBookingsCancelledByDate)
		r.With(s.requireBOSession, reservasGate).Get("/bookings/modified", s.handleBOBookingsModifiedByDate)
		r.With(s.requireBOSession, reservasGate).Post("/bookings/cancelled/{id}/reactivate", s.handleBOBookingReactivate)
		// Coordination id: booking_extras_v1
		r.With(s.requireBOSession, reservasGate).Get("/booking-extras", s.handleBOBookingExtrasList)
		r.With(s.requireBOSession, reservasGate).Post("/booking-extras", s.handleBOBookingExtrasCreate)
		r.With(s.requireBOSession, reservasGate).Delete("/booking-extras/{id}", s.handleBOBookingExtrasDelete)

		r.With(s.requireBOSession, reservasGate).Get("/arroz-types", s.handleBOArrozTypes)

		// Backoffice menu management.
		r.With(s.requireBOSession, menusGate).Get("/menu-visibility", s.handleBOMenuVisibilityGet)
		r.With(s.requireBOSession, menusGate).Post("/menu-visibility", s.handleBOMenuVisibilitySet)

		r.With(s.requireBOSession, menusGate).Get("/menus/dia", s.handleBOMenuDiaGet)
		r.With(s.requireBOSession, menusGate).Post("/menus/dia/dishes", s.handleBOMenuDiaDishCreate)
		r.With(s.requireBOSession, menusGate).Patch("/menus/dia/dishes/{id}", s.handleBOMenuDiaDishPatch)
		r.With(s.requireBOSession, menusGate).Delete("/menus/dia/dishes/{id}", s.handleBOMenuDiaDishDelete)
		r.With(s.requireBOSession, menusGate).Post("/menus/dia/price", s.handleBOMenuDiaSetPrice)

		r.With(s.requireBOSession, menusGate).Get("/menus/finde", s.handleBOMenuFindeGet)
		r.With(s.requireBOSession, menusGate).Post("/menus/finde/dishes", s.handleBOMenuFindeDishCreate)
		r.With(s.requireBOSession, menusGate).Patch("/menus/finde/dishes/{id}", s.handleBOMenuFindeDishPatch)
		r.With(s.requireBOSession, menusGate).Delete("/menus/finde/dishes/{id}", s.handleBOMenuFindeDishDelete)
		r.With(s.requireBOSession, menusGate).Post("/menus/finde/price", s.handleBOMenuFindeSetPrice)

		r.With(s.requireBOSession, menusGate).Get("/postres", s.handleBOPostresList)
		r.With(s.requireBOSession, menusGate).Post("/postres", s.handleBOPostreCreate)
		r.With(s.requireBOSession, menusGate).Patch("/postres/{id}", s.handleBOPostrePatch)
		r.With(s.requireBOSession, menusGate).Delete("/postres/{id}", s.handleBOPostreDelete)

		r.With(s.requireBOSession, menusGate).Get("/vinos", s.handleBOVinosList)
		r.With(s.requireBOSession, menusGate).Post("/vinos", s.handleBOVinoCreate)
		r.With(s.requireBOSession, menusGate).Patch("/vinos/{id}", s.handleBOVinoPatch)
		r.With(s.requireBOSession, menusGate).Delete("/vinos/{id}", s.handleBOVinoDelete)
		r.With(s.requireBOSession, menusGate).Get("/vinos/{id}", s.handleBOVinoGet)
		r.With(s.requireBOSession, menusGate).Post("/vinos/{id}/image", s.handleBOVinoImageUpload)
		r.With(s.requireBOSession, menusGate).Post("/vinos/{id}/image/ai", s.handleBOVinoAIImageGenerate)
		r.With(s.requireBOSession, menusGate).Post("/vinos/{id}/image/cutout", s.handleBOVinoImageCutout)
		r.With(s.requireBOSession, menusGate).Get("/vinos/ws", s.handleBOVinosAIWS)

		// Comida AI image enhancement.
		r.With(s.requireBOSession, menusGate).Post("/comida/{tipo}/{id}/image", s.handleBOComidaImageUpload)
		r.With(s.requireBOSession, menusGate).Post("/comida/{tipo}/{id}/image/ai", s.handleBOComidaImageAI)
		r.With(s.requireBOSession, menusGate).Get("/comida/ws", s.handleBOComidaAIWS)

		// New comida module endpoints (typed routes).
		r.With(s.requireBOSession, menusGate).Get("/comida/platos/categorias", s.handleBOComidaPlatoCategoriesList)
		r.With(s.requireBOSession, menusGate).Post("/comida/platos/categorias", s.handleBOComidaPlatoCategoriesCreate)
		r.With(s.requireBOSession, menusGate).Get("/comida/bebidas/categorias", s.handleBOComidaBebidaCategoriesList)
		r.With(s.requireBOSession, menusGate).Post("/comida/bebidas/categorias", s.handleBOComidaBebidaCategoriesCreate)
		r.With(s.requireBOSession, menusGate).Get("/comida/bebidas/categorias/check", s.handleBOComidaBebidaCategoriesCheck)

		// Unified category catalogue (per food type + global). Declared before the
		// /comida/{tipo} wildcard so the static "categorias" segment wins.
		r.With(s.requireBOSession, menusGate).Get("/comida/categorias", s.handleBOComidaCategoriesList)
		r.With(s.requireBOSession, menusGate).Post("/comida/categorias", s.handleBOComidaCategoryCreate)
		r.With(s.requireBOSession, menusGate).Patch("/comida/categorias/{id}", s.handleBOComidaCategoryPatch)
		r.With(s.requireBOSession, menusGate).Delete("/comida/categorias/{id}", s.handleBOComidaCategoryDelete)

		r.With(s.requireBOSession, menusGate).Get("/comida/{tipo}", s.handleBOComidaList)
		r.With(s.requireBOSession, menusGate).Get("/comida/{tipo}/{id}", s.handleBOComidaGet)
		r.With(s.requireBOSession, menusGate).Post("/comida/{tipo}", s.handleBOComidaCreate)
		r.With(s.requireBOSession, menusGate).Patch("/comida/{tipo}/{id}", s.handleBOComidaPatch)
		r.With(s.requireBOSession, menusGate).Delete("/comida/{tipo}/{id}", s.handleBOComidaDelete)

		// Stock control. Section gate is admin-only by default; role table can grant it later.
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/warehouses", s.handleBOStockWarehousesList)
		r.With(s.requireBOSession, withBOStockTimeout, stockWarehousesGate).Post("/stock/warehouses", s.handleBOStockWarehouseCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockWarehousesGate).Patch("/stock/warehouses/{id}", s.handleBOStockWarehousePatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockWarehousesGate).Delete("/stock/warehouses/{id}", s.handleBOStockWarehouseDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/categories", s.handleBOStockCategoriesList)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Post("/stock/categories", s.handleBOStockCategoryCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Patch("/stock/categories/{id}", s.handleBOStockCategoryPatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Delete("/stock/categories/{id}", s.handleBOStockCategoryDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/items", s.handleBOStockItemsList)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/item-options", s.handleBOStockItemOptions)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Post("/stock/items", s.handleBOStockItemCreate)
		r.With(s.requireBOSession, stockItemsGate).Post("/stock/items/import", s.handleBOStockItemsImport)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Patch("/stock/items/{id}", s.handleBOStockItemPatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Delete("/stock/items/{id}", s.handleBOStockItemDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Patch("/stock/items/{id}/targets", s.handleBOStockLevelTargetsPatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/items/{id}/units", s.handleBOStockItemUnitsList)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Post("/stock/items/{id}/units", s.handleBOStockItemUnitCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Delete("/stock/items/{id}/units/{unitId}", s.handleBOStockItemUnitDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/items/{id}/movements", s.handleBOStockItemMovementsList)
		r.With(s.requireBOSession, withBOStockTimeout, stockVersionGate).Post("/stock/items/{id}/movements", s.handleBOStockMovementCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockTransferGate).Post("/stock/transfers", s.handleBOStockTransferCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/summary", s.handleBOStockSummary)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/expiring", s.handleBOStockExpiring)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/valuation", s.handleBOStockValuation)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/export", s.handleBOStockExport)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/suppliers", s.handleBOStockSuppliersList)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Post("/stock/suppliers", s.handleBOStockSupplierCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Patch("/stock/suppliers/{id}", s.handleBOStockSupplierPatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Delete("/stock/suppliers/{id}", s.handleBOStockSupplierDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/suppliers/{id}/aliases", s.handleBOStockSupplierAliasesGet)
		r.With(s.requireBOSession, withBOStockTimeout, stockItemsGate).Put("/stock/suppliers/{id}/aliases", s.handleBOStockSupplierAliasesPut)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/suppliers/{id}/prices", s.handleBOStockSupplierPricesGet)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/reconciliation", s.handleBOStockReconciliationGet)
		r.With(s.requireBOSession, withBOStockTimeout, stockSettingsGate).Post("/stock/reconciliation/rebuild", s.handleBOStockReconciliationRebuild)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/settings", s.handleBOStockSettingsGet)
		r.With(s.requireBOSession, withBOStockTimeout, stockSettingsGate).Patch("/stock/settings", s.handleBOStockSettingsPatch)
		r.With(s.requireBOSession, stockSettingsGate, s.requireBOStockAI).Post("/stock/settings/classify-seasonality", s.handleBOStockSeasonalityClassify)
		r.With(s.requireBOSession, withBOStockTimeout, stockSettingsGate).Get("/stock/roles/{slug}/permissions", s.handleBOStockRolePermissionsGet)
		r.With(s.requireBOSession, withBOStockTimeout, stockSettingsGate).Put("/stock/roles/{slug}/permissions", s.handleBOStockRolePermissionsPut)
		r.With(s.requireBOSession, withBOStockTimeout).Get("/stock/permissions/mine", s.handleBOStockPermissionsMine)

		sheetsViewGate := s.requireBOStockPermission(stockPermissionSheetsView)
		sheetsManageGate := s.requireBOStockPermission(stockPermissionSheetsManage)
		sheetsPublishGate := s.requireBOStockPermission(stockPermissionSheetsPublish)
		sheetsDeleteGate := s.requireBOStockPermission(stockPermissionSheetsDelete)
		sheetsStepsGate := s.requireBOStockPermission(stockPermissionSheetsStepsManage)
		sheetsImagesAIGate := s.requireBOStockPermission(stockPermissionSheetsImagesAI)
		productionTypeGate := s.requireBOStockPermission(comidaPermissionProductionTypeManage)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Post("/comida/technical-sheets", s.handleBOTechnicalSheetCreate)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Post("/comida/technical-sheets/ensure", s.handleBOTechnicalSheetEnsureForProduct)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets/{id}", s.handleBOTechnicalSheetGet)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Patch("/comida/technical-sheets/{id}", s.handleBOTechnicalSheetPatch)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsPublishGate).Post("/comida/technical-sheets/{id}/publish", s.handleBOTechnicalSheetPublish)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets/{id}/allergens", s.handleBOTechnicalSheetAllergensGet)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Patch("/comida/technical-sheets/{id}/allergens", s.handleBOTechnicalSheetAllergensPatch)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets", s.handleBOTechnicalSheetList)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets/{id}/usage", s.handleBOTechnicalSheetUsage)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets/{id}/cost", s.handleBOTechnicalSheetCost)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Post("/comida/technical-sheets/{id}/duplicate", s.handleBOTechnicalSheetDuplicate)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsDeleteGate).Delete("/comida/technical-sheets/{id}", s.handleBOTechnicalSheetDelete)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets/{id}/components", s.handleBOTechnicalSheetComponentsList)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Post("/comida/technical-sheets/{id}/components", s.handleBOTechnicalSheetComponentCreate)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Patch("/comida/technical-sheets/{id}/components/{componentId}", s.handleBOTechnicalSheetComponentPatch)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsManageGate).Delete("/comida/technical-sheets/{id}/components/{componentId}", s.handleBOTechnicalSheetComponentDelete)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets/{id}/steps", s.handleBOTechnicalSheetStepsList)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsStepsGate).Post("/comida/technical-sheets/{id}/steps", s.handleBOTechnicalSheetStepCreate)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsStepsGate).Patch("/comida/technical-sheets/{id}/steps/{stepId}", s.handleBOTechnicalSheetStepPatch)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsStepsGate).Delete("/comida/technical-sheets/{id}/steps/{stepId}", s.handleBOTechnicalSheetStepDelete)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsStepsGate).Put("/comida/technical-sheets/{id}/steps/order", s.handleBOTechnicalSheetStepsReorder)
		r.With(s.requireBOSession, withBOStockTimeout, productionTypeGate).Patch("/comida/items/{id}/production-type", s.handleBOComidaProductionTypePatch)
		r.With(s.requireBOSession, withBOStockTimeout, productionTypeGate).Post("/comida/bulk-stock-link/preview", s.handleBOComidaBulkLinkPreview)
		r.With(s.requireBOSession, withBOStockTimeout, productionTypeGate).Post("/comida/bulk-stock-link/apply", s.handleBOComidaBulkLinkApply)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsImagesAIGate).Post("/comida/technical-sheets/{id}/steps/{stepId}/image-jobs", s.handleBOTechnicalSheetStepImageJobCreate)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsViewGate).Get("/comida/technical-sheets/{id}/steps/{stepId}/image-jobs", s.handleBOTechnicalSheetStepImageJobGet)
		r.With(s.requireBOSession, withBOStockTimeout, sheetsStepsGate).Post("/comida/technical-sheets/{id}/steps/{stepId}/image", s.handleBOTechnicalSheetStepImageUpload)
		r.With(s.requireBOSession, sheetsViewGate).Get("/comida/technical-sheets/ws", s.handleBOTechnicalSheetsWS)
		r.With(s.requireBOSession, withBOStockTimeout, stockCountPerformGate).Post("/stock/counts", s.handleBOStockCountCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockViewGate).Get("/stock/counts/{id}", s.handleBOStockCountGet)
		r.With(s.requireBOSession, withBOStockTimeout, stockCountCloseGate).Post("/stock/counts/{id}/close", s.handleBOStockCountClose)
		r.With(s.requireBOSession, withBOStockTimeout, stockRecipesViewGate).Get("/stock/recipes", s.handleBOStockRecipesList)
		r.With(s.requireBOSession, withBOStockTimeout, stockRecipesViewGate).Get("/stock/recipes/{id}", s.handleBOStockRecipeGet)
		r.With(s.requireBOSession, withBOStockTimeout, stockRecipesManageGate).Post("/stock/recipes", s.handleBOStockRecipeCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockRecipesManageGate).Patch("/stock/recipes/{id}", s.handleBOStockRecipePatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Patch("/stock/recipes/{id}/pricing", s.handleBOStockRecipePricingPatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockRecipesManageGate).Delete("/stock/recipes/{id}", s.handleBOStockRecipeDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockRecipesViewGate).Post("/stock/recipes/{id}/production/preview", s.handleBOStockProductionPreview)
		r.With(s.requireBOSession, withBOStockTimeout, stockProductionGate).Post("/stock/recipes/{id}/production", s.handleBOStockProductionCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate, rolesAdminGate).Get("/stock/production-orders", s.handleBOProductionOrdersList)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate, rolesAdminGate).Get("/stock/production-labour/entries", s.handleBOProductionLabourEntries)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate, rolesAdminGate).Get("/stock/production-orders/{id}/labour", s.handleBOProductionLabourList)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate, rolesAdminGate).Post("/stock/production-orders/{id}/labour", s.handleBOProductionLabourCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate, rolesAdminGate).Delete("/stock/production-orders/{id}/labour/{allocationId}", s.handleBOProductionLabourDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockForecastGate).Put("/stock/affluence", s.handleBOStockAffluenceUpsert)
		r.With(s.requireBOSession, withBOStockTimeout, stockForecastGate).Get("/stock/forecast", s.handleBOStockForecast)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate).Get("/stock/vat-rates", s.handleBOStockVATList)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Post("/stock/vat-rates", s.handleBOStockVATCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Patch("/stock/vat-rates/{id}", s.handleBOStockVATPatch)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Delete("/stock/vat-rates/{id}", s.handleBOStockVATDelete)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Post("/stock/items/{id}/prices", s.handleBOStockItemPriceCreate)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate).Get("/stock/costing", s.handleBOStockCosting)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Get("/stock/labour-members", s.handleBOStockLabourMembers)
		r.With(s.requireBOSession, stockForecastGate, stockCostsViewGate, s.requireBOStockAI).Post("/stock/ai/recommendations", s.handleBOStockAIRecommendations)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate).Get("/stock/margin-scopes", s.handleBOStockMarginScopesList)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate).Get("/stock/margin-scopes/defaults", s.handleBOStockMarginScopeDefaults)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate).Get("/stock/margin-scopes/resolve", s.handleBOStockMarginScopeResolve)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsViewGate).Get("/stock/margin-scopes/targets", s.handleBOStockMarginTargets)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Put("/stock/margin-scopes", s.handleBOStockMarginScopePut)
		r.With(s.requireBOSession, withBOStockTimeout, stockCostsManageGate).Delete("/stock/margin-scopes/{id}", s.handleBOStockMarginScopeDelete)
		r.With(s.requireBOSession, stockOCRUploadGate).Get("/stock/documents", s.handleBOStockDocumentsList)
		r.With(s.requireBOSession, stockOCRUploadGate).Get("/stock/documents/{id}", s.handleBOStockDocumentGet)
		r.With(s.requireBOSession, stockOCRUploadGate).Get("/stock/documents/{id}/original", s.handleBOStockDocumentOriginalGet)
		r.With(s.requireBOSession, stockOCRConfirmGate).Delete("/stock/documents/{id}/original", s.handleBOStockDocumentOriginalDelete)
		r.With(s.requireBOSession, stockOCRUploadGate, s.requireBOStockAI).Post("/stock/documents/extract-text", s.handleBOStockDocumentTextExtract)
		r.With(s.requireBOSession, stockOCRUploadGate, s.requireBOStockAI).Post("/stock/documents/upload", s.handleBOStockDocumentUpload)
		r.With(s.requireBOSession, stockOCRUploadGate).Patch("/stock/documents/{id}/review", s.handleBOStockDocumentReview)
		r.With(s.requireBOSession, stockOCRUploadGate).Post("/stock/documents/{id}/reject", s.handleBOStockDocumentReject)
		r.With(s.requireBOSession, stockOCRConfirmGate).Post("/stock/documents/{id}/confirm-invoice", s.handleBOStockInvoiceConfirm)
		r.With(s.requireBOSession, stockOCRConfirmGate).Post("/stock/documents/{id}/confirm-recipe", s.handleBOStockRecipeDocumentConfirm)

		// Camera OCR from the "Nuevo articulo" modal: photograph a document and let
		// MiniMax vision turn it into structured stock-article data.
		r.With(s.requireBOSession, stockOCRUploadGate, s.requireBOStockAI).Post("/stock/ocr-scan", s.handleBOStockOCRScan)

		// POS. Paid checkout is authoritative boundary for stock deductions and covers.
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/bootstrap", s.handleBOPOSBootstrap)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/settings", s.handleBOPOSSettingsGet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Patch("/pos/settings", s.handleBOPOSSettingsPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/service-periods", s.handleBOPOSServicePeriodsList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Post("/pos/service-periods", s.handleBOPOSServicePeriodCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Patch("/pos/service-periods/{id}", s.handleBOPOSServicePeriodPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Delete("/pos/service-periods/{id}", s.handleBOPOSServicePeriodDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/categories", s.handleBOPOSCategoriesList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/categories", s.handleBOPOSCategoryCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Patch("/pos/categories/{id}", s.handleBOPOSCategoryPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Delete("/pos/categories/{id}", s.handleBOPOSCategoryDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/products", s.handleBOPOSProductsList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/products/{id}", s.handleBOPOSProductGet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/products", s.handleBOPOSProductCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Patch("/pos/products/{id}", s.handleBOPOSProductPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Delete("/pos/products/{id}", s.handleBOPOSProductDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/modifier-groups", s.handleBOPOSModifierGroups)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/modifier-groups", s.handleBOPOSModifierGroupCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Patch("/pos/modifier-groups/{id}", s.handleBOPOSModifierGroupPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Delete("/pos/modifier-groups/{id}", s.handleBOPOSModifierGroupDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/modifier-groups/{groupId}/options", s.handleBOPOSModifierOptionCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Patch("/pos/modifier-options/{id}", s.handleBOPOSModifierOptionPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Delete("/pos/modifier-options/{id}", s.handleBOPOSModifierOptionDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/products/{productId}/modifier-groups", s.handleBOPOSProductModifierGroups)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Put("/pos/products/{productId}/modifier-groups", s.handleBOPOSProductModifierGroups)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/packs", s.handleBOPOSPacks)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/packs", s.handleBOPOSPackCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Patch("/pos/packs/{id}", s.handleBOPOSPackPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Delete("/pos/packs/{id}", s.handleBOPOSPackDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/packs/{packId}/components", s.handleBOPOSPackComponentCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Patch("/pos/pack-components/{id}", s.handleBOPOSPackComponentPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Delete("/pos/pack-components/{id}", s.handleBOPOSPackComponentDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/products/import-preview", s.handleBOPOSImportPreview)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/products/import-confirm", s.handleBOPOSImportConfirm)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/products/{id}/stock-rules", s.handleBOPOSStockRulesGet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posStockMappingGate).Put("/pos/products/{id}/stock-rules", s.handleBOPOSStockRulesPut)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posStockMappingGate).Get("/pos/stock-readiness", s.handleBOPOSStockReadiness)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posStockMappingGate).Get("/pos/stock-exceptions", s.handleBOPOSStockExceptionsList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posStockMappingGate).Post("/pos/stock-exceptions/replay", s.handleBOPOSStockExceptionsReplay)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/shifts/current", s.handleBOPOSShiftCurrent)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posShiftGate).Post("/pos/shifts/open", s.handleBOPOSShiftOpen)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posShiftGate).Post("/pos/shifts/{id}/close", s.handleBOPOSShiftClose)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/cash/summary", s.handleBOPOSCashSummary)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/cash/movements", s.handleBOPOSCashMovements)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCheckoutGate).Post("/pos/cash/movements", s.handleBOPOSCashMovementCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/cash/closures", s.handleBOPOSCashClosures)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/cash/closures/{id}", s.handleBOPOSCashClosureGet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posShiftGate).Post("/pos/cash/closures", s.handleBOPOSCashClosureCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/cash-days", s.handleBOPOSCashDaysRange)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/cash-days/current", s.handleBOPOSCashDayCurrent)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/cash-days/{date}/tables", s.handleBOPOSCashDayTables)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/cash-days/{date}/billing", s.handleBOPOSCashDayBilling)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posShiftGate).Post("/pos/cash-days", s.handleBOPOSCashDayOpen)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posShiftGate).Post("/pos/cash-days/{id}/close", s.handleBOPOSCashDayClose)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCheckoutGate).Post("/pos/cash-days/{date}/bulk-checkout", s.handleBOPOSCashDayBulkCheckout)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCheckoutGate).Post("/pos/drawer/open", s.handleBOPOSDrawerOpen)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/tags", s.handleBOPOSTagsList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCatalogGate).Post("/pos/tags", s.handleBOPOSTagCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/tickets", s.handleBOPOSTicketsList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, s.requireBOPOSViewOrFichajeAdmin).Get("/pos/tickets/hourly", s.handleBOPOSTicketsHourly)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, s.requireBOPOSViewOrFichajeAdmin).Get("/pos/tickets/series", s.handleBOPOSTicketsSeries)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/tickets/{id}", s.handleBOPOSTicketGet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/visits", s.handleBOPOSVisitsList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/reservations/eligible", s.handleBOPOSReservationsEligible)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/reservations/{bookingId}/visit", s.handleBOPOSReservationVisit)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/visits/{id}", s.handleBOPOSVisitGet)
		// Staff PIN: set your own, verify someone else's to approve an action.
		// Under the sell gate because they are part of working the till rather
		// than administration.
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Get("/pos/pin", s.handleBOPOSPinStatus)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/pin", s.handleBOPOSPinSet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/pin/verify", s.handleBOPOSPinVerify)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/visits", s.handleBOPOSVisitCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posVisitManageGate).Patch("/pos/visits/{id}", s.handleBOPOSVisitPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posVisitManageGate).Post("/pos/visits/{id}/cancel", s.handleBOPOSVisitCancel)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posVisitManageGate).Post("/pos/visits/{id}/park", s.handleBOPOSVisitPark)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posVisitManageGate).Post("/pos/visits/{id}/merge", s.handleBOPOSVisitMerge)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Patch("/pos/visits/{id}/customer", s.handleBOPOSVisitCustomer)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/recall", s.handleBOPOSRecall)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/visits/{id}/tickets", s.handleBOPOSVisitTicketCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCheckoutGate).Post("/pos/visits/{id}/close", s.handleBOPOSVisitClose)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/void", s.handleBOPOSTicketVoid)
		// Naming a separated check is a sell-side action (it happens while the
		// table is still ordering), not an accounting edit.
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/guest-label", s.handleBOPOSTicketGuestLabel)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/customer", s.handleBOPOSTicketCustomer)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Get("/pos/customers", s.handleBOPOSCustomersSearch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/customers", s.handleBOPOSCustomerCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Get("/pos/customers/{id}", s.handleBOPOSCustomerGet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Patch("/pos/customers/{id}", s.handleBOPOSCustomerPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Post("/pos/customers/{id}/anonymise", s.handleBOPOSCustomerAnonymise)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/lines", s.handleBOPOSLineCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Patch("/pos/tickets/{id}/lines/{lineId}", s.handleBOPOSLinePatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/lines/{lineId}/move", s.handleBOPOSLineMove)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posLineVoidGate).Post("/pos/tickets/{id}/lines/{lineId}/void", s.handleBOPOSLineVoid)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posDiscountGate).Post("/pos/tickets/{id}/discount", s.handleBOPOSDiscount)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posDiscountGate).Post("/pos/tickets/{id}/adjustments", s.handleBOPOSTicketAdjustment)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posDiscountGate).Post("/pos/tickets/{id}/lines/{lineId}/comp", s.handleBOPOSLineComp)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Patch("/pos/tickets/{id}/operator", s.handleBOPOSTicketOperator)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/tags", s.handleBOPOSTicketTagAttach)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/lines/{lineId}/tags", s.handleBOPOSLineTagAttach)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCheckoutGate).Post("/pos/tickets/{id}/checkout", s.handleBOPOSCheckout)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posRefundGate).Post("/pos/tickets/{id}/refunds", s.handleBOPOSRefund)
		// Fiscal groundwork: numbering series, simplified invoice, its duplicate
		// copy and the rectifying invoice for a refund. Issuing is behind the
		// refund permission because both actions create a fiscal record.
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/fiscal/series", s.handleBOPOSFiscalSeries)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/fiscal/series/{seriesId}/verify", s.handleBOPOSFiscalChainVerify)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posRefundGate).Post("/pos/tickets/{id}/fiscal-document", s.handleBOPOSFiscalDocument)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/covers", s.handleBOPOSCoversReport)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posCoversAdjustGate).Post("/pos/covers/adjustments", s.handleBOPOSCoverAdjustment)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/covers/reconciliation", s.handleBOPOSCoversReconciliation)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Post("/pos/covers/reconciliation/rebuild", s.handleBOPOSCoversRebuild)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/reports/sales", s.handleBOPOSSalesReport)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/reports/stock", s.handleBOPOSStockReport)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/reports/card-reconciliation", s.handleBOPOSCardReconciliation)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/reports/sales.csv", s.handleBOPOSExportSales)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posReportsGate).Get("/pos/accounting/export.csv", s.handleBOAccountingExport)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Get("/pos/health", s.handleBOPOSHealth)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posStockMappingGate).Get("/pos/stock-anomalies", s.handleBOPOSStockAnomaliesList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posStockMappingGate).Post("/pos/stock-anomalies/{id}/resolve", s.handleBOPOSStockAnomalyResolve)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Get("/pos/roles/{slug}/permissions", s.handleBOPOSRolePermissionsGet)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Put("/pos/roles/{slug}/permissions", s.handleBOPOSRolePermissionsPut)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/kitchen/stations", s.handleBOPOSKitchenStationsList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posKitchenGate).Post("/pos/kitchen/stations", s.handleBOPOSKitchenStationCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posKitchenGate).Patch("/pos/kitchen/stations/{id}", s.handleBOPOSKitchenStationPatch)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/kitchen/routes", s.handleBOPOSKitchenRoutesList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posKitchenGate).Post("/pos/kitchen/routes", s.handleBOPOSKitchenRouteCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posKitchenGate).Delete("/pos/kitchen/routes/{id}", s.handleBOPOSKitchenRouteDelete)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSellGate).Post("/pos/tickets/{id}/kitchen-dispatches", s.handleBOPOSKitchenDispatchCreate)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/kitchen/queue", s.handleBOPOSKitchenQueue)
		// Coursing: which courses a ticket has, and firing one to the kitchen.
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posViewGate).Get("/pos/tickets/{id}/courses", s.handleBOPOSCourseList)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posKitchenGate).Post("/pos/tickets/{id}/courses/fire", s.handleBOPOSCourseFire)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posKitchenGate).Post("/pos/kitchen/dispatches/{id}/status", s.handleBOPOSKitchenDispatchStatus)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Get("/pos/activation-readiness", s.handleBOPOSActivationReadiness)
		r.With(s.requireBOSession, s.requireBOPOSFeature, withBOPOSTimeout, posSettingsGate).Post("/pos/activation-acceptances", s.handleBOPOSActivationAccept)

		// Legacy aliases consumed by current backoffice comida screen.
		r.With(s.requireBOSession, menusGate).Get("/platos", s.handleBOPlatosList)
		r.With(s.requireBOSession, menusGate).Post("/platos", s.handleBOPlatosCreate)
		r.With(s.requireBOSession, menusGate).Patch("/platos/{id}", s.handleBOPlatosPatch)
		r.With(s.requireBOSession, menusGate).Delete("/platos/{id}", s.handleBOPlatosDelete)
		r.With(s.requireBOSession, menusGate).Post("/platos/{id}/toggle", s.handleBOPlatosToggle)

		r.With(s.requireBOSession, menusGate).Get("/bebidas", s.handleBOBebidasList)
		r.With(s.requireBOSession, menusGate).Post("/bebidas", s.handleBOBebidasCreate)
		r.With(s.requireBOSession, menusGate).Patch("/bebidas/{id}", s.handleBOBebidasPatch)
		r.With(s.requireBOSession, menusGate).Delete("/bebidas/{id}", s.handleBOBebidasDelete)
		r.With(s.requireBOSession, menusGate).Post("/bebidas/{id}/toggle", s.handleBOBebidasToggle)

		r.With(s.requireBOSession, menusGate).Get("/cafes", s.handleBOCafesList)
		r.With(s.requireBOSession, menusGate).Post("/cafes", s.handleBOCafesCreate)
		r.With(s.requireBOSession, menusGate).Patch("/cafes/{id}", s.handleBOCafesPatch)
		r.With(s.requireBOSession, menusGate).Delete("/cafes/{id}", s.handleBOCafesDelete)
		r.With(s.requireBOSession, menusGate).Post("/cafes/{id}/toggle", s.handleBOCafesToggle)

		r.With(s.requireBOSession, menusGate).Get("/group-menus", s.handleBOGroupMenusList)
		r.With(s.requireBOSession, menusGate).Get("/group-menus/{id}", s.handleBOGroupMenuGet)
		r.With(s.requireBOSession, menusGate).Post("/group-menus", s.handleBOGroupMenuCreate)
		r.With(s.requireBOSession, menusGate).Put("/group-menus/{id}", s.handleBOGroupMenuUpdate)
		r.With(s.requireBOSession, menusGate).Post("/group-menus/{id}/toggle", s.handleBOGroupMenuToggleActive)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus/{id}", s.handleBOGroupMenuDelete)
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2", s.handleBOGroupMenusV2List)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/drafts", s.handleBOGroupMenusV2CreateDraft)
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2/ws", s.handleBOGroupMenusV2AIWS)
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2/{id}/beverage-options", s.handleBOBeverageOptionsList)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/postres/resolve", s.handleBOGroupMenusV2ResolvePostres)
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2/{id}", s.handleBOGroupMenusV2Get)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/basics", s.handleBOGroupMenusV2PatchBasics)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/seo", s.handleBOGroupMenusV2PatchSEO)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/menu-type", s.handleBOGroupMenusV2PatchMenuType)
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/sections", s.handleBOGroupMenusV2PutSections)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/sections", s.handleBOGroupMenusV2CreateSection)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/sections/{sectionId}", s.handleBOGroupMenusV2PatchSection)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}/sections/{sectionId}", s.handleBOGroupMenusV2DeleteSection)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/sections/{sectionId}/visibility", s.handleBOGroupMenusV2PatchSectionVisibility)
		// Coordination id: dessert_section_source_v1 (general carta of desserts <-> custom section list)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/sections/{sectionId}/dessert-source", s.handleBOGroupMenusV2PatchSectionDessertSource)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/sections/{sectionId}/annotations", s.handleBOGroupMenusV2PatchSectionAnnotations)
		// Coordination id: menu_section_cta_v1
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/sections/{sectionId}/cta", s.handleBOGroupMenusV2PutSectionCta)
		// Coordination id: menu_reorder_settings_v1
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/reorder-settings", s.handleBOGroupMenusV2PutReorderSettings)
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2/{id}/sections/{sectionId}/dishes", s.handleBOGroupMenusV2GetSectionDishes)
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/sections/{sectionId}/dishes", s.handleBOGroupMenusV2PutSectionDishes)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/sections/{sectionId}/dishes", s.handleBOGroupMenusV2CreateSectionDish)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/sections/{sectionId}/dishes/{dishId}", s.handleBOGroupMenusV2PatchSectionDish)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}/sections/{sectionId}/dishes/{dishId}", s.handleBOGroupMenusV2DeleteSectionDish)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/sections/{sectionId}/dishes/{dishId}/image", s.handleBOGroupMenusV2UploadSectionDishImage)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/sections/{sectionId}/dishes/{dishId}/image/ai", s.handleBOGroupMenusV2GenerateSectionDishAIImage)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/preview-image", s.handleBOGroupMenusV2UploadMenuPreviewImage)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/preview-image/ai", s.handleBOGroupMenusV2GenerateMenuPreviewAIImage)
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2/{id}/slider", s.handleBOGroupMenusV2GetSlider)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/slider", s.handleBOGroupMenusV2PatchSlider)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/slider/images", s.handleBOGroupMenusV2UploadSliderImage)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}/slider/images/{imageId}", s.handleBOGroupMenusV2DeleteSliderImage)
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/slider/images", s.handleBOGroupMenusV2ReorderSliderImages)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/slider/images/ai", s.handleBOGroupMenusV2GenerateSliderAIImage)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/publish", s.handleBOGroupMenusV2Publish)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/toggle-active", s.handleBOGroupMenusV2ToggleActive)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/special-image", s.handleBOSpecialMenuImageUpload)
		// Coordination id: special_menu_sections_v1
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2/{id}/special-sections", s.handleBOGroupMenusV2ListSpecialSections)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/special-sections", s.handleBOGroupMenusV2CreateSpecialSection)
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/special-sections/{sectionId}", s.handleBOGroupMenusV2PatchSpecialSection)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}/special-sections/{sectionId}", s.handleBOGroupMenusV2DeleteSpecialSection)
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/special-sections/order", s.handleBOGroupMenusV2ReorderSpecialSections)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}/special-sections/{sectionId}/image", s.handleBOGroupMenusV2DeleteSpecialSectionImage)
		// Coordination id: special_menu_visibility_v1
		r.With(s.requireBOSession, menusGate).Patch("/group-menus-v2/{id}/visibility", s.handleBOGroupMenusV2PatchSpecialMenuVisibility)
		// Coordination id: special_menu_cta_v1
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/special-cta", s.handleBOGroupMenusV2PutSpecialMenuCta)
		// Coordination id: special_menu_schedule_v1
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/special-schedule", s.handleBOGroupMenusV2PutSpecialSchedule)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/special-schedule-image", s.handleBOSpecialDateMenuImageUpload)
		// Coordination id: special_menu_principales_v1
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/special-principales", s.handleBOSpecialMenuPrincipalesToggle)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/special-sections/{sectionId}/principales", s.handleBOSpecialSectionPrincipalAdd)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}/special-sections/{sectionId}/principales/{dishId}", s.handleBOSpecialSectionPrincipalDelete)
		// Coordination id: special_menu_group_booking_v1
		r.With(s.requireBOSession, menusGate).Put("/group-menus-v2/{id}/special-group-booking", s.handleBOSpecialMenuGroupBooking)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}", s.handleBOGroupMenusV2Delete)
		// Coordination id: seo_item_routes_v1 - rutas SEO de platos y vinos.
		r.With(s.requireBOSession, menusGate).Get("/seo/item-routes", s.handleBOSeoItemRoutesList)
		r.With(s.requireBOSession, menusGate).Patch("/seo/item-routes/{id}", s.handleBOSeoItemRoutesPatch)
		r.With(s.requireBOSession, menusGate).Post("/seo/item-routes/sync", s.handleBOSeoItemRoutesSync)
		r.With(s.requireBOSession, menusGate).Get("/menus/selector", s.handleBOMenuSelectorGet)
		r.With(s.requireBOSession, menusGate).Get("/dishes-catalog/search", s.handleBODishesCatalogSearch)
		r.With(s.requireBOSession, menusGate).Post("/dishes-catalog/upsert", s.handleBODishesCatalogUpsert)
		r.With(s.requireBOSession, menusGate).Get("/group-menus-v2/{id}/same-day-booking", s.handleBODishSameDayBookingList)
		r.With(s.requireBOSession, menusGate).Post("/group-menus-v2/{id}/same-day-booking/{dishId}", s.handleBODishSameDayBookingCreate)
		r.With(s.requireBOSession, menusGate).Delete("/group-menus-v2/{id}/same-day-booking/{dishId}", s.handleBODishSameDayBookingDelete)

		// Backoffice configuration for reservations.
		r.With(s.requireBOSession, reservasGate).Get("/config/defaults", s.handleBOConfigDefaultsGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/defaults", s.handleBOConfigDefaultsSet)

		r.With(s.requireBOSession, reservasGate).Get("/config/day", s.handleBOConfigDayGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/day", s.handleBOConfigDaySet)

		r.With(s.requireBOSession, reservasGate).Get("/config/opening-hours", s.handleBOConfigOpeningHoursGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/opening-hours", s.handleBOConfigOpeningHoursSet)

		r.With(s.requireBOSession, reservasGate).Get("/config/mesas-de-dos", s.handleBOConfigMesasDeDosGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/mesas-de-dos", s.handleBOConfigMesasDeDosSet)
		r.With(s.requireBOSession, reservasGate).Get("/config/mesas-de-tres", s.handleBOConfigMesasDeTresGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/mesas-de-tres", s.handleBOConfigMesasDeTresSet)

		r.With(s.requireBOSession, reservasGate).Get("/config/floors/defaults", s.handleBOConfigFloorsDefaultsGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/floors/defaults", s.handleBOConfigFloorsDefaultsSet)
		r.With(s.requireBOSession, reservasGate).Get("/config/floors", s.handleBOConfigFloorsGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/floors", s.handleBOConfigFloorsSet)
		r.With(s.requireBOSession, reservasGate).Post("/config/floors/date", s.handleBOConfigFloorsDateSet)

		r.With(s.requireBOSession, reservasGate).Get("/config/salons", s.handleBOConfigSalonsList)
		r.With(s.requireBOSession, reservasGate).Post("/config/salons", s.handleBOConfigSalonsCreate)
		r.With(s.requireBOSession, reservasGate).Put("/config/salons/{salonId}", s.handleBOConfigSalonsUpdate)
		r.With(s.requireBOSession, reservasGate).Delete("/config/salons/{salonId}", s.handleBOConfigSalonsDelete)
		r.With(s.requireBOSession, reservasGate).Post("/config/salons/day-status", s.handleBOConfigSalonsDayStatusSet)

		r.With(s.requireBOSession, reservasGate).Get("/config/salon-condesa", s.handleBOConfigSalonCondesaGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/salon-condesa", s.handleBOConfigSalonCondesaSet)

		r.With(s.requireBOSession, reservasGate).Get("/config/daily-limit", s.handleBOConfigDailyLimitGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/daily-limit", s.handleBOConfigDailyLimitSet)

		r.With(s.requireBOSession, reservasGate).Get("/config/restaurant-info", s.handleBORestaurantInfoGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/restaurant-info", s.handleBORestaurantInfoSet)
		r.With(s.requireBOSession, reservasGate).Post("/config/check-website", s.handleBOWebsiteCheck)

		// Restaurant website banners/popovers.
		// Anuncios editor is a v0.2-only module: the reservas gate admits the
		// role, the app-version gate keeps v0.1 users out entirely.
		// Anuncios is a first-class module: its own RBAC section, reached from the
		// sidenav / bottom nav instead of a tab inside Config.
		adsGate := s.requireBOSection(boSectionAnuncios)
		r.With(s.requireBOSession, adsGate).Get("/config/ads", s.handleBOAdsList)
		r.With(s.requireBOSession, adsGate).Post("/config/ads", s.handleBOAdsCreate)
		r.With(s.requireBOSession, adsGate).Put("/config/ads/{adId}", s.handleBOAdsUpdate)
		r.With(s.requireBOSession, adsGate).Delete("/config/ads/{adId}", s.handleBOAdsDelete)
		r.With(s.requireBOSession, adsGate).Post("/config/ads/{adId}/image/upload", s.handleBOAdImageUpload)
		r.With(s.requireBOSession, adsGate).Post("/config/ads/{adId}/image/enhance", s.handleBOAdImageEnhance)
		r.With(s.requireBOSession, adsGate).Post("/config/ads/{adId}/image/generate", s.handleBOAdImageGenerate)
		// ads_html_editor_v1: design AI of the ad editor.
		r.With(s.requireBOSession, adsGate).Get("/anuncios/context", s.handleBOAdContext)
		r.With(s.requireBOSession, adsGate).Get("/anuncios/ai/models", s.handleBOAdAIModels)
		r.With(s.requireBOSession, adsGate).Post("/anuncios/ai/chat", s.handleBOAdAIChat)

		// Campanas: markdown broadcasts over email + WhatsApp (coord id camp-*).
		campaignsGate := s.requireBOCapability(boCapabilityCampanas)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas", s.handleBOCampaignsList)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas/unsubscribed", s.handleBOCampaignUnsubscribed)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/email-validation", s.handleBOCampaignEmailValidation)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/bounces/sync", s.handleBOCampaignBounceSync)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas", s.handleBOCampaignCreate)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/preview", s.handleBOCampaignPreview)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas/template", s.handleBOCampaignTemplate)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas/ai/models", s.handleBOCampaignAIModels)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/ai/chat", s.handleBOCampaignAIChat)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas/{campaignId}", s.handleBOCampaignGet)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Put("/campanas/{campaignId}", s.handleBOCampaignUpdate)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Delete("/campanas/{campaignId}", s.handleBOCampaignDelete)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/{campaignId}/image", s.handleBOCampaignImageUpload)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas/{campaignId}/audience", s.handleBOCampaignAudience)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/{campaignId}/test", s.handleBOCampaignTest)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/{campaignId}/send", s.handleBOCampaignSend)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Post("/campanas/{campaignId}/resume", s.handleBOCampaignResume)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas/{campaignId}/status", s.handleBOCampaignStatus)
		r.With(s.requireBOSession, reservasGate, campaignsGate).Get("/campanas/{campaignId}/recipients", s.handleBOCampaignRecipients)

		r.With(s.requireBOSession, reservasGate).Get("/config/mandatory-menus", s.handleBOMandatoryMenusGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/mandatory-menus", s.handleBOMandatoryMenusSave)

		// Special dates (reservas especiales) — per-date settings CRUD.
		// Coordination id: special_dates_v1
		r.With(s.requireBOSession, reservasGate).Get("/config/special-dates", s.handleBOSpecialDatesGet)
		// Coordination id: special_date_stats_v1
		r.With(s.requireBOSession, reservasGate).Get("/config/special-dates/stats", s.handleBOSpecialDateStats)
		r.With(s.requireBOSession, reservasGate).Post("/config/special-dates", s.handleBOSpecialDatesSave)
		// Coordination id: forky_bot_special_full_v1 - partial (merge) save.
		r.With(s.requireBOSession, reservasGate).Patch("/config/special-dates", s.handleBOSpecialDatesPatch)
		r.With(s.requireBOSession, reservasGate).Post("/config/special-dates/menu-image", s.handleBOSpecialDateMenuImageUpload)

		// By-hour client split configuration (toggle + per-hour percentages).
		r.With(s.requireBOSession, reservasGate).Get("/config/hour-split", s.handleBOConfigHourSplitGet)
		r.With(s.requireBOSession, reservasGate).Get("/config/hour-split/stream", s.handleBOConfigHourSplitStream) // hour_split_realtime_v1
		r.With(s.requireBOSession, reservasGate).Post("/config/hour-split", s.handleBOConfigHourSplitSet)
		r.With(s.requireBOSession, reservasGate).Post("/config/hour-split-percentages", s.handleBOConfigHourSplitPercentagesSet)

		// Location booking toggles (floor/salon reservation, default + per-date override).
		r.With(s.requireBOSession, reservasGate).Get("/config/location-booking", s.handleBOConfigLocationBookingGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/location-booking", s.handleBOConfigLocationBookingSet)

		// Mobility question ("problemas de movilidad") per-day override over the global default.
		// Coordination id: mobility_day_override_v1
		r.With(s.requireBOSession, reservasGate).Get("/config/mobility-day", s.handleBOConfigMobilityDayGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/mobility-day", s.handleBOConfigMobilityDaySet)

		// Widget settings (booking manager embed).
		r.With(s.requireBOSession, reservasGate).Get("/widget/settings", s.handleBOWidgetSettingsGet)
		r.With(s.requireBOSession, reservasGate).Put("/widget/settings", s.handleBOWidgetSettingsPut)

		r.With(s.requireBOSession, reservasGate).Route("/webmail", s.webmailRoutes)
		r.With(s.requireBOSession, reservasGate).Get("/config/email-provider", s.handleBOEmailProviderGet)
		r.With(s.requireBOSession, reservasGate).Post("/config/email-provider", s.handleBOEmailProviderSet)

		// AI image config validity — any comida editor (used to gate the AI advisor).
		r.With(s.requireBOSession, menusGate).Get("/comida/ai-image/status", s.handleBOAIImageStatus)

		// AI image provider configuration — root only.
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/ai-image/providers", s.handleBOAIImageProvidersGet)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/ai-image", s.handleBOAIImageConfigGet)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/ai-image", s.handleBOAIImageConfigSet)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/bunny-storage", s.handleBOBunnyStorageConfigGet)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/bunny-storage", s.handleBOBunnyStorageConfigSet)

		// MiniMax AI config (api key + model) — root only.
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/minimax", s.handleBOMiniMaxConfigGet)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/minimax", s.handleBOMiniMaxConfigSet)

		// Coordination id: google_reviews_ai_v1 - Google review assistant (root only).
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/google-reviews", s.handleBOGoogleReviewsStatus)
		r.With(s.requireBOSession, rootOnlyGate).Put("/config/google-reviews", s.handleBOGoogleReviewsSettings)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/google-reviews/oauth/start", s.handleBOGoogleReviewsOAuthStart)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/google-reviews/oauth/callback", s.handleBOGoogleReviewsOAuthCallback)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/google-reviews/locations", s.handleBOGoogleReviewsLocations)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/google-reviews/location", s.handleBOGoogleReviewsSetLocation)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/google-reviews/disconnect", s.handleBOGoogleReviewsDisconnect)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/google-reviews/sync", s.handleBOGoogleReviewsSync)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/google-reviews/reviews", s.handleBOGoogleReviewsList)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/google-reviews/reviews/{id}/{action}", s.handleBOGoogleReviewAction)

		// ChatGPT plugin credentials — root only. Always scoped to the caller and
		// their active restaurant, so a token can never outlive or exceed the
		// session that created it.
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/chatgpt-plugin/tokens", s.handleBOChatGPTPluginTokensGet)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/chatgpt-plugin/tokens", s.handleBOChatGPTPluginTokenIssue)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/chatgpt-plugin/tokens/revoke", s.handleBOChatGPTPluginTokenRevoke)
		// Coordination id: stripe_prereserva_adelanto_v1
		// Coordination id: stripe_connect_multitenant_v1 - per-restaurant
		// "Cobros online" (connected account); no keys per tenant.
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/stripe-connect", s.handleBOStripeConnectStatus)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/stripe-connect/onboard", s.handleBOStripeConnectOnboard)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/stripe-connect/dashboard", s.handleBOStripeConnectDashboard)
		r.With(s.requireBOSession, rootOnlyGate).Post("/config/stripe-connect/disconnect", s.handleBOStripeConnectDisconnect)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/stripe-connect/delete-precheck", s.handleBOStripeConnectDeletePrecheck)
		r.With(s.requireBOSession, rootOnlyGate).Get("/config/stripe-connect/ws", s.handleBOStripeConnectWS)

		// Coordination id: verifactu_multitenant_v1 - VERI*FACTU per tenant
		// (own certificate or social collaborator), root only, active restaurant.
		r.With(s.requireBOSession, rootOnlyGate).Get("/verifactu/config", s.handleBOVerifactuConfigGet)
		r.With(s.requireBOSession, rootOnlyGate).Put("/verifactu/config", s.handleBOVerifactuConfigPut)
		r.With(s.requireBOSession, rootOnlyGate).Post("/verifactu/certificate", s.handleBOVerifactuCertificateUpload)
		r.With(s.requireBOSession, rootOnlyGate).Post("/verifactu/collaborator-authorization", s.handleBOVerifactuAuthorizationCreate)
		r.With(s.requireBOSession, rootOnlyGate).Delete("/verifactu/collaborator-authorization", s.handleBOVerifactuAuthorizationRevoke)
		r.With(s.requireBOSession, rootOnlyGate).Post("/verifactu/test-send", s.handleBOVerifactuTestSend)

		// Legal pages CMS (aviso-legal, booking-policies, proteccion-datos).
		// The editor lives on /app/config (Configuracion page), which the
		// backoffice navigation maps to the `reservas` section (sectionForPath in
		// lib/navigation.ts). Gating these endpoints under `ajustes` returned 403
		// for app-version 0.4 users (whitelisted for `reservas` but not for
		// `ajustes`, e.g. the owner admin after migration 131), breaking the tab
		// with {"message":"Forbidden"}. Same alignment as #240 did for
		// /branding: the API follows the page's RBAC section.
		r.With(s.requireBOSession, reservasGate).Get("/legal-pages", s.handleAdminLegalPageList)
		r.With(s.requireBOSession, reservasGate).Get("/legal-pages/{slug}", s.handleAdminLegalPageGet)
		r.With(s.requireBOSession, reservasGate).Post("/legal-pages/{slug}", s.handleAdminLegalPageUpsert)

		// Restaurant-level settings (integrations/branding).
		r.With(s.requireBOSession, ajustesGate).Get("/integrations", s.handleBOIntegrationsGet)
		r.With(s.requireBOSession, ajustesGate).Post("/integrations", s.handleBOIntegrationsSet)
		r.With(s.requireBOSession, ajustesGate, rolesAdminGate).Get("/integrations/uazapi/servers", s.handleBOUAZAPIServersList)
		r.With(s.requireBOSession, ajustesGate, rolesAdminGate).Post("/integrations/uazapi/servers", s.handleBOUAZAPIServersCreate)
		r.With(s.requireBOSession, ajustesGate, rolesAdminGate).Patch("/integrations/uazapi/servers/{id}", s.handleBOUAZAPIServersPatch)

		// WhatsApp bot personalization (per restaurant).
		r.With(s.requireBOSession, ajustesGate, rolesAdminGate).Get("/bot/config", s.handleBOBotConfigGet)
		r.With(s.requireBOSession, ajustesGate, rolesAdminGate).Put("/bot/config", s.handleBOBotConfigPut)

		// WhatsApp bot settings per explicit restaurant id + prompt preview (root IA tab).
		r.With(s.requireBOSession, rootOnlyGate).Get("/bot/settings/{restaurantId}", s.handleBOBotSettingsGet)
		r.With(s.requireBOSession, rootOnlyGate).Put("/bot/settings/{restaurantId}", s.handleBOBotSettingsPut)
		r.With(s.requireBOSession, rootOnlyGate).Post("/bot/settings/{restaurantId}/preview", s.handleBOBotSettingsPreview)
		// Bot AI routing, provider keys, RAG knowledge and DSPy pipeline graph
		// (wa_bot_ai_providers_v1 / wa_bot_dspy_pipeline_v1).
		r.With(s.requireBOSession, rootOnlyGate).Get("/bot/ai/{restaurantId}", s.handleBOBotAIGet)
		r.With(s.requireBOSession, rootOnlyGate).Put("/bot/ai/{restaurantId}", s.handleBOBotAIPut)
		// Privileged conversations of the connected WhatsApp (groups and
		// contacts) that may run the full backoffice catalogue.
		// wa_bot_privileged_contacts_v2: POST adds one phone number by hand.
		r.With(s.requireBOSession, rootOnlyGate).Get("/bot/ai/{restaurantId}/privileged-contacts", s.handleBOBotPrivilegedContactsGet)
		r.With(s.requireBOSession, rootOnlyGate).Put("/bot/ai/{restaurantId}/privileged-contacts", s.handleBOBotPrivilegedContactsPut)
		r.With(s.requireBOSession, rootOnlyGate).Post("/bot/ai/{restaurantId}/privileged-contacts", s.handleBOBotPrivilegedContactsPost)
		r.With(s.requireBOSession, rootOnlyGate).Get("/bot/pipeline/{restaurantId}", s.handleBOBotPipelineGet)
		// Coordination id: wa_bot_diag_endpoint_v1 - read-only dump of the
		// in-memory diagnostic ring (wa_diag_pkg_v1): reconstruct a whole bot
		// turn by its correlation id. Root-only like the rest of the bot IA
		// tab: the buffer can contain bounded customer-content fragments.
		r.With(s.requireBOSession, rootOnlyGate).Get("/bot/diag", s.handleBOBotDiagGet)
		// Booking WhatsApp notifications (confirmation / reconfirmation) — bkg-wa-notif.
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/booking-notifications", s.handleBOBookingNotificationsGet)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Put("/booking-notifications", s.handleBOBookingNotificationsPut)
		// Branding belongs to the Configuracion page (`/app/config`), which the
		// backoffice navigation maps to the `reservas` section. Gating these
		// endpoints under `ajustes` returned 403 for app-version 0.4 users (who
		// are whitelisted for `reservas` but not for `ajustes`) and broke the
		// logo upload from `/app/config?content=contacto`.
		r.With(s.requireBOSession, reservasGate).Get("/branding", s.handleBOBrandingGet)
		r.With(s.requireBOSession, reservasGate).Post("/branding", s.handleBOBrandingSet)
		r.With(s.requireBOSession, reservasGate).Post("/branding/logo", s.handleBOBrandingLogoUpload)
		r.With(s.requireBOSession, ajustesGate).Get("/website", s.handleBOPremiumWebsiteGet)
		r.With(s.requireBOSession, ajustesGate).Put("/website", s.handleBOPremiumWebsiteUpsert)
		r.With(s.requireBOSession, ajustesGate).Post("/website", s.handleBOPremiumWebsiteUpsert)
		r.With(s.requireBOSession, ajustesGate).Get("/website/templates", s.handleBOPremiumWebsiteTemplates)
		r.With(s.requireBOSession, ajustesGate).Get("/website/menu-templates", s.handleBOPremiumWebsiteMenuTemplatesGet)
		r.With(s.requireBOSession, ajustesGate).Put("/website/menu-templates", s.handleBOPremiumWebsiteMenuTemplatesUpsert)
		// Page visibility belongs to the Carta/Comida pages it configures, so it is
		// gated by the menus section. Gating it under "ajustes" returned 403 for
		// app-version 0.4 users (who are whitelisted for comida/menus) and made the
		// food-type settings switch fail.
		r.With(s.requireBOSession, menusGate).Get("/restaurant/pages/visibility", s.handleGetPageVisibility)
		r.With(s.requireBOSession, menusGate).Patch("/restaurant/pages/visibility", s.handlePageVisibilityPatch)
		// Coordination id: cafes_page_seo_v1
		r.With(s.requireBOSession, menusGate).Get("/restaurant/pages/cafes-seo", s.handleBOCafesSEOGet)
		r.With(s.requireBOSession, menusGate).Put("/restaurant/pages/cafes-seo", s.handleBOCafesSEOPut)
		r.With(s.requireBOSession, ajustesGate).Post("/website/ai-generate", s.handleBOPremiumWebsiteAIGenerate)
		r.With(s.requireBOSession, ajustesGate).Group(func(r chi.Router) {
			websiteBuilder.RegisterRoutes(r)
		})
		// Site builder routes (new visual editor)
		r.With(s.requireBOSession, ajustesGate).Group(func(r chi.Router) {
			RegisterSiteBuilderRoutes(r, s.db)
		})
		// Site builder realtime CRUD over WS.
		r.With(s.requireBOSession, ajustesGate).Get("/site-builder/ws", s.handleBOSiteBuilderWS)
		// Domain purchase billing (Stripe Checkout).
		r.With(s.requireBOSession, ajustesGate).Post("/site-builder/billing/checkout", s.handleBillingCheckout)
		// Cloudflare Registrar: domain search + purchase.
		r.With(s.requireBOSession, ajustesGate).Get("/site-builder/domains/search", s.handleRegistrarSearch)
		r.With(s.requireBOSession, ajustesGate).Post("/site-builder/domains/register", s.handleRegistrarRegister)
		r.With(s.requireBOSession, ajustesGate).Post("/site-builder/domains/provision", s.handleRegistrarProvision)
		// Instatic website-generator instance management (ensure/seed/publish/status)
		r.With(s.requireBOSession, ajustesGate).Group(func(r chi.Router) {
			s.instatic.RegisterInstaticRoutes(r, s.requireBOActiveRestaurantParam("restaurantId"))
		})
		r.With(s.requireBOSession, ajustesGate).Get("/domains/search", s.handleBOPremiumDomainsSearch)
		r.With(s.requireBOSession, ajustesGate).Post("/domains/quote", s.handleBOPremiumDomainsQuote)
		r.With(s.requireBOSession, ajustesGate).Post("/domains/register", s.handleBOPremiumDomainsRegister)
		r.With(s.requireBOSession, ajustesGate).Post("/domains/verify", s.handleBOPremiumDomainsVerify)

		// Tables premium endpoints.
		r.With(s.requireBOSession, reservasGate).Get("/tables", s.handleBOPremiumTablesList)
		r.With(s.requireBOSession, reservasGate).Post("/tables", s.handleBOPremiumTablesCreate)
		r.With(s.requireBOSession, reservasGate).Put("/tables", s.handleBOPremiumTablesUpdate)
		r.With(s.requireBOSession, reservasGate).Delete("/tables/{id}", s.handleBOPremiumTablesDelete)
		r.With(s.requireBOSession, reservasGate).Post("/tables/{id}/texture-image", s.handleBOPremiumTablesTextureImageUpload)
		r.With(s.requireBOSession, reservasGate).Get("/tables/ws", s.handleBOPremiumTablesWS)
		// Realtime column-visibility sync for the reservations table.
		r.With(s.requireBOSession, reservasGate).Get("/reservas/ws", s.handleBOReservasColumnsWS)
		// Single global backoffice WebSocket (GlobalSocketProvider). Coordination id: global_socket_v1
		r.With(s.requireBOSession).Get("/ws", s.handleBOGlobalWS)
		// Layout template (cross-day). Owns limit_area_template_points and
		// draw_elements_template for the given floor.
		r.With(s.requireBOSession, reservasGate).Get("/tables/template/{floorNumber}", s.handleBOPremiumTablesTemplateGet)
		r.With(s.requireBOSession, reservasGate).Post("/tables/template/{floorNumber}", s.handleBOPremiumTablesTemplateSave)
		r.With(s.requireBOSession, reservasGate).Delete("/tables/template/{floorNumber}", s.handleBOPremiumTablesTemplateDelete)

		// Members and role administration.
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members", s.handleBOMembersList)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members", s.handleBOMemberCreate)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/{id}", s.handleBOMemberGet)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Patch("/members/{id}", s.handleBOMemberPatch)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Delete("/members/{id}", s.handleBOMemberDelete)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/{id}/compensations", s.handleBOMemberCompensationsList)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/compensations", s.handleBOMemberCompensationCreate)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Patch("/members/{id}/compensations/{compensationId}", s.handleBOMemberCompensationPatch)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Delete("/members/{id}/compensations/{compensationId}", s.handleBOMemberCompensationDelete)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Put("/members/{id}/phone", s.handleBOMemberPhonePut)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/whatsapp/verification/send", s.handleBOMemberWhatsAppVerificationSend)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/whatsapp/verification/confirm", s.handleBOMemberWhatsAppVerificationConfirm)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/phone/verification/send", s.handleBOMemberWhatsAppVerificationSend)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/phone/verification/confirm", s.handleBOMemberWhatsAppVerificationConfirm)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/avatar", s.handleBOMemberAvatarUpload)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/{id}/stats", s.handleBOMemberStats)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/{id}/stats-year", s.handleBOMemberStatsYear)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/{id}/stats-range", s.handleBOMemberStatsRange)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/{id}/table-data", s.handleBOMemberTableData)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/{id}/time-balance", s.handleBOMemberQuarterBalance)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/ensure-user", s.handleBOMemberEnsureUser)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/invitation/resend", s.handleBOMemberInvitationResend)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/{id}/password-reset/send", s.handleBOMemberPasswordResetSend)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/roles", s.handleBORolesGet)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/roles", s.handleBORoleCreate)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Patch("/users/{id}/role", s.handleBOUserRolePatch)
		// A/B app version management: root only, per user + active restaurant.
		r.With(s.requireBOSession, miembrosGate, rootOnlyGate).Patch("/users/{id}/version", s.handleBOUserVersionPatch)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/whatsapp/send", s.handleBOMembersWhatsAppSend)
		// The bot connection panel lives on the Contact/Config page, so it must be
		// reachable through the members section it belongs to. Gating it behind
		// `ajustes` hid it for app version 0.4 (that version whitelists miembros
		// but denies ajustes): the status GET returned 403, entitled stayed
		// null and the panel rendered nothing.
		r.With(s.requireBOSession, rootOnlyGate).Post("/members/whatsapp/subscribe", s.handleBOMembersWhatsAppSubscribe)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/whatsapp/connect", s.handleBOMembersWhatsAppConnect)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/whatsapp/connection", s.handleBOMembersWhatsAppConnectionStatus)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Get("/members/whatsapp/ws", s.handleBOMembersWhatsAppWS)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/whatsapp/disconnect", s.handleBOMembersWhatsAppDisconnect)
		r.With(s.requireBOSession, miembrosGate, rolesAdminGate).Post("/members/whatsapp/flush-queue", s.handleBOMembersWhatsAppFlushQueue)
		r.With(s.requireBOSession, rootOnlyGate).Post("/members/whatsapp/cancel", s.handleBOMembersWhatsAppCancel)

		// Fichaje and schedules.
		r.With(s.requireBOSession, fichajeGate).Get("/fichaje/ping", s.handleBOFichajePing)
		r.With(s.requireBOSession, fichajeGate).Get("/fichaje/state", s.handleBOFichajeState)
		r.With(s.requireBOSession, fichajeGate).Post("/fichaje/start", s.handleBOFichajeStart)
		r.With(s.requireBOSession, fichajeGate).Post("/fichaje/stop", s.handleBOFichajeStop)
		r.With(s.requireBOSession, fichajeGate).Get("/fichaje/ws", s.handleBOFichajeWS)
		r.With(s.requireBOSession, fichajeGate, rolesAdminGate).Post("/fichaje/admin/start", s.handleBOFichajeAdminStart)
		r.With(s.requireBOSession, fichajeGate, rolesAdminGate).Post("/fichaje/admin/stop", s.handleBOFichajeAdminStop)
		r.With(s.requireBOSession, fichajeGate, rolesAdminGate).Get("/fichaje/entries", s.handleBOFichajeEntriesList)
		r.With(s.requireBOSession, fichajeGate, rolesAdminGate).Patch("/fichaje/entries/{id}", s.handleBOFichajeEntryPatch)
		r.With(s.requireBOSession, fichajeGate, rolesAdminGate).Get("/fichaje/labour-cost", s.handleBOFichajeLabourCost)
		r.With(s.requireBOSession, fichajeGate, rolesAdminGate).Get("/fichaje/hourly-costs", s.handleBOFichajeHourlyCosts)

		r.With(s.requireBOSession, horariosGate).Get("/horarios", s.handleBOHorariosList)
		r.With(s.requireBOSession, horariosGate).Post("/horarios", s.handleBOHorariosAssign)
		r.With(s.requireBOSession, horariosGate).Put("/horarios/{id}", s.handleBOHorariosUpdate)
		r.With(s.requireBOSession, horariosGate).Delete("/horarios/{id}", s.handleBOHorariosDelete)
		r.With(s.requireBOSession, horariosGate).Get("/horarios/month", s.handleBOHorariosMonth)
		r.With(s.requireBOSession, horariosGate).Get("/horarios/calendar", s.handleBOHorariosCalendar)
		r.With(s.requireBOSession, horariosGate).Get("/horarios/member-range", s.handleBOHorariosMemberRange)
		r.With(s.requireBOSession, fichajeGate).Get("/horarios/my-schedule", s.handleBOHorariosMySchedule)

		// Forky AI assistant (WebSocket chat, any logged-in user).
		r.With(s.requireBOSession).Get("/assistant/ws", s.handleBOAssistantWS)
		// Prompt-bar media: upload to the restaurant's Bunny storage and STT
		// via the bot pipeline (coord forky_media_transcribe_v1). Same gate
		// as the chat socket: any logged-in backoffice session.
		r.With(s.requireBOSession).Post("/assistant/media/upload", s.handleBOAssistantMediaUpload)
		r.With(s.requireBOSession).Post("/assistant/transcribe", s.handleBOAssistantTranscribe)

		// Invoices management
		r.With(s.requireBOSession, facturasGate).Get("/invoices", s.handleBOInvoicesList)
		// Numbering series of the invoices (Settings > Numeracion de facturas).
		r.With(s.requireBOSession, ajustesGate).Get("/invoices/settings", s.handleBOInvoiceSettingsGet)
		r.With(s.requireBOSession, ajustesGate).Post("/invoices/settings", s.handleBOInvoiceSettingsPost)
		r.With(s.requireBOSession, facturasGate).Get("/invoices/{id}", s.handleBOInvoiceGet)
		r.With(s.requireBOSession, facturasGate).Post("/invoices", s.handleBOInvoiceCreate)
		r.With(s.requireBOSession, facturasGate).Put("/invoices/{id}", s.handleBOInvoiceUpdate)
		r.With(s.requireBOSession, facturasGate).Delete("/invoices/{id}", s.handleBOInvoiceDelete)
		r.With(s.requireBOSession, facturasGate).Post("/invoices/{id}/send", s.handleBOInvoiceSend)
		r.With(s.requireBOSession, facturasGate).Post("/invoices/{id}/send-whatsapp", s.handleBOInvoiceSendWhatsApp)
		r.With(s.requireBOSession, facturasGate).Get("/invoices/{id}/send-whatsapp/attempt", s.handleBOInvoiceWhatsAppAttempt)
		r.With(s.requireBOSession, facturasGate).Get("/invoices/{id}/pdf", s.handleBOInvoicePdf)
		r.With(s.requireBOSession, facturasGate).Post("/invoices/{id}/upload-image", s.handleBOInvoiceUploadImage)
		r.With(s.requireBOSession, facturasGate).Get("/invoices/search-reservation", s.handleBOInvoicesSearchReservation)
		// invoice_whatsapp_autosend_v1: is the restaurant's WhatsApp connected (facturas send flows).
		r.With(s.requireBOSession, facturasGate).Get("/invoices/whatsapp-status", s.handleBOInvoicesWhatsAppStatus)
		r.With(s.requireBOSession, facturasGate).Get("/invoices/{id}/comments", s.handleBOInvoiceCommentsList)
		r.With(s.requireBOSession, facturasGate).Post("/invoices/{id}/comments", s.handleBOInvoiceCommentCreate)
		r.With(s.requireBOSession, facturasGate).Put("/invoices/{id}/comments/{commentId}", s.handleBOInvoiceCommentUpdate)
		r.With(s.requireBOSession, facturasGate).Delete("/invoices/{id}/comments/{commentId}", s.handleBOInvoiceCommentDelete)

		// Analytics V1 uses an idempotent selected-range rebuild; it has no outbox.
		r.With(s.requireBOSession, statisticsGate).Get("/analytics/overview", s.handleBOAnalyticsOverview)
		r.With(s.requireBOSession, statisticsGate).Post("/analytics/refresh", s.handleBOAnalyticsRefresh)
		// AI usage + WhatsApp message ledger for Estadísticas > IA y WhatsApp.
		// Coordination ids: ai_usage_stats_api_v1 / whatsapp_message_logs_api_v1.
		r.With(s.requireBOSession, statisticsGate).Get("/analytics/ai-usage", s.handleBOAIUsage)
		r.With(s.requireBOSession, statisticsGate).Get("/analytics/whatsapp-messages", s.handleBOWhatsAppMessages)

		// Customer affluence over the full bookings history (affluence_stats_v1).
		// Read-only aggregations: bucketed evolution with previous-period delta
		// and the seasonal month/year comparison.
		r.With(s.requireBOSession, statisticsGate).Get("/analytics/affluence", s.handleBOAffluence)
		r.With(s.requireBOSession, statisticsGate).Get("/analytics/affluence/seasonal", s.handleBOAffluenceSeasonal)

		// Simple billing entries typed by hand for Estadísticas > Ventas
		// (manual_billing_stats_v1): create one entry, read the period ledger.
		r.With(s.requireBOSession, statisticsGate).Post("/analytics/manual-billing", s.handleBOAnalyticsManualBillingCreate)
		r.With(s.requireBOSession, statisticsGate).Get("/analytics/manual-billing", s.handleBOAnalyticsManualBilling)
		// Same months across every year with entries: the two seasonality
		// comparisons stay independent from the page period filters.
		r.With(s.requireBOSession, statisticsGate).Get("/analytics/manual-billing/seasonal", s.handleBOAnalyticsManualBillingSeasonal)

		// Platform (superadmin) endpoints — cross-tenant management.
		// All gated by requireBOSuperadmin (is_superadmin=1 only).
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/dashboard", s.handlePlatformDashboard)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/restaurants", s.handlePlatformRestaurantsList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/restaurants", s.handlePlatformRestaurantCreate)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Patch("/platform/restaurants/{id}", s.handlePlatformRestaurantPatch)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/restaurants/{id}/deactivate", s.handlePlatformRestaurantDeactivate)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/restaurants/{id}/activate", s.handlePlatformRestaurantActivate)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/users", s.handlePlatformUsersList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/users", s.handlePlatformUserCreate)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Patch("/platform/users/{id}", s.handlePlatformUserPatch)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/users/{id}/password", s.handlePlatformUserPasswordReset)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/users/{id}/revoke-sessions", s.handlePlatformUserRevokeSessions)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/users/{id}/assign", s.handlePlatformUserAssign)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Delete("/platform/users/{id}/assign/{restaurantId}", s.handlePlatformUserUnassign)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/subscriptions", s.handlePlatformSubscriptionsList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/subscriptions/{id}/toggle", s.handlePlatformSubscriptionToggle)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/whatsapp", s.handlePlatformWhatsAppList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/whatsapp/{id}/renew-qr", s.handlePlatformWhatsAppRenewQR)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/whatsapp/{id}/disconnect", s.handlePlatformWhatsAppDisconnect)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/uazapi-servers", s.handlePlatformUAZAPIServersList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/domains", s.handlePlatformDomainsList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/stripe/payments", s.handlePlatformStripePaymentsList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Post("/platform/stripe/refund", s.handlePlatformStripeRefund)
		// Coordination id: stripe_connect_fees_v1 - connected accounts + commissions (root).
		r.With(s.requireBOSession, s.requireBOSuperadmin).Get("/platform/stripe-connect", s.handlePlatformStripeConnectList)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Put("/platform/stripe-connect/settings", s.handlePlatformStripeConnectSettings)
		r.With(s.requireBOSession, s.requireBOSuperadmin).Put("/platform/stripe-connect/restaurants/{id}/fee", s.handlePlatformStripeConnectRestaurantFee)
		// Coordination id: gift_cards_v1.admin
		s.mountGiftCardsAdmin(r)
	})

	r.Get("/public/website-builder/render/{kind}", s.handleWebsiteBuilderRenderFragment)

	// Stripe webhook (signature-authenticated, not session).
	r.Post("/stripe/webhook", s.handleStripeWebhook)
	// Coordination id: stripe_connect_multitenant_v1 - one webhook for every tenant.
	r.Post("/stripe/connect-webhook", s.handleStripeConnectWebhook)

	// Coordination id: verifactu_multitenant_v1.declaracion - producer's
	// responsible declaration, readable from the system by anyone.
	r.Get("/verifactu/declaracion-responsable", s.handleVerifactuDeclaration)
	// Coordination id: gift_cards_v1.internal
	s.mountGiftCardsInternal(r)

	// Public booking JSON API — uses own tenant resolution via DEFAULT_RESTAURANT_ID fallback.
	r.Get("/public/booking", s.handlePublicBookingGet)
	r.Post("/public/booking/confirm", s.handlePublicBookingConfirm)
	r.Post("/public/booking/cancel", s.handlePublicBookingCancel)
	r.Post("/public/booking/rice", s.handlePublicBookingRice)
	r.Post("/public/event-inquiries", s.handlePublicEventInquiry)
	r.Get("/public/booking-policies", s.handlePublicBookingPolicies)
	r.Get("/public/legal-page", s.handlePublicLegalPageGet)
	r.Get("/public/ads", s.handlePublicAdsList)
	// Coordination id: ads_canvas_v1 - 1-1 canvas render (iframe target for
	// backoffice preview, Preact home and the external-site plugin).
	r.Get("/public/ads/{adId}/render", s.handlePublicAdRender)
	r.Get("/public/ads/embed", s.handlePublicAdsEmbed)
	r.Get("/public/ads-plugin.js", s.handleAdsPluginJS)

	// Embeddable booking widget API under /widget/* — accepts ?restaurant_id=.
	// Same-origin on published restaurant sites (instatic proxy passes /widget/*
	// through to here), so the page CSP needs no cross-origin connect-src.
	r.Route("/widget", func(r chi.Router) {
		s.RegisterWidgetRoutes(r)
	})

	// Multi-tenant WhatsApp bot webhook (UAZAPI). Tenant resolved by the
	// instance token in the payload, not by Host header.
	r.Post("/bot/webhook", s.handleBotWebhook)
	r.Post("/bot/webhook/evolution/{secret}", s.handleBotWebhookEvolution)

	// Everything below is restaurant-scoped.
	r.Group(func(r chi.Router) {
		r.Use(s.withRestaurant)

		// Public endpoints (used by the Preact client).
		r.Get("/menu-visibility", s.handleMenuVisibility)
		// Coordination id: gift_cards_v1.public
		s.mountGiftCardsPublic(r)

		// Campaign unsubscribe (public, no auth). Tenant from the Host header.
		// Preact page: /baja-publicidad?b=<bookingID>&c=<channel>. coord: camp-unsub.
		r.Get("/unsubscribe/context", s.handlePublicUnsubscribeContext)
		r.Post("/unsubscribe", s.handlePublicUnsubscribe)
		r.Get("/reservations/closed-days", s.handleReservationsClosedDays)
		r.Get("/reservations/rice-types", s.handleReservationsRiceTypes)
		r.Get("/reservations/month-availability", s.handleReservationsMonthAvailability)
		r.Get("/reservations/two-top-availability", s.handleFetchMesasDeDos)
		r.Get("/reservations/hour-data", s.handleGetHourData)
		r.Get("/reservations/day-context", s.handleGetReservationDayContext)
		r.Get("/reservations/mandatory-menus", s.handlePublicMandatoryMenus)
		// Special dates (reservas especiales) — public read-only view.
		// Coordination id: special_dates_v1
		r.Get("/reservations/special-dates", s.handlePublicSpecialDatesList)
		r.Get("/reservations/special-date", s.handlePublicSpecialDateGet)
		// Customer self-service duplicate guard + modify-instead-of-rebook.
		// Coordination id: reservation_self_modification_v1
		r.Post("/reservations/contact-lookup", s.handleReservationContactLookup)
		r.Post("/reservations/modify-context", s.handleReservationModifyContext)
		r.Post("/reservations/modify", s.handleReservationModify)
		r.With(s.requireAdmin).Post("/menu-visibility", s.handleMenuVisibilityToggle)
		r.Get("/menus/public", s.handlePublicMenus)
		r.Get(publicGroupMenusSnapshotPath, s.handlePublicGroupMenusSnapshot)
		r.Get(publicGroupMenusEventsPath, s.handlePublicGroupMenusEvents)
		r.Get("/menus/sidebar", s.handlePublicMenusSidebar)
		r.Get("/public/cafes-seo", s.handlePublicCafesSEO) // cafes_page_seo_v1
		r.Get("/menus/home", s.handlePublicMenusHome)
		r.Get("/menus/by-slug/{slug}", s.handlePublicMenuBySlug)
		r.Get("/menus/{menuID}", s.handlePublicMenuByRouteID)
		r.Get("/menus/dia", s.handleMenuDia)
		r.Get("/menus/finde", s.handleMenuFinde)
		r.Get("/postres", s.handlePostres)
		r.Get("/vinos", s.handleVinos)
		// Coordination id: seo_item_routes_v1 - una ruta publica por plato de
		// carta y por vino, para el prerender del frontend.
		r.Get("/seo/item-routes", s.handlePublicSeoItemRoutes)
		// Forky AI assistant for the public site (anonymous, session_token + rate limit).
		r.Get("/assistant/ws", s.handlePublicAssistantWS)
		r.Get("/comida/platos/categorias", s.handleComidaPublicPlatoCategoriesList)
		r.Get("/comida/{tipo}", s.handleComidaPublicList)
		r.Get("/comida/{tipo}/{id}", s.handleComidaPublicGet)
		r.With(s.requireAdmin).Post("/comida/platos/categorias", s.handleComidaPublicPlatoCategoriesCreate)
		r.With(s.requireAdmin).Post("/comida/{tipo}", s.handleComidaPublicCreate)
		r.With(s.requireAdmin).Patch("/comida/{tipo}/{id}", s.handleComidaPublicPatch)
		r.With(s.requireAdmin).Delete("/comida/{tipo}/{id}", s.handleComidaPublicDelete)

		// Admin actions for wines (legacy admin UI uses api_vinos.php).
		r.With(s.requireAdmin).Post("/vinos", s.handleVinosAdmin)
		r.Get("/api_vinos.php", s.handleVinos)
		r.With(s.requireAdmin).Post("/api_vinos.php", s.handleVinosAdmin)

		// Legacy-compatible admin endpoints for menu/postre management.
		r.With(s.requireAdmin).Post("/updateDishDia.php", s.handleUpdateDishDia)
		r.With(s.requireAdmin).Post("/toggleDishStatusDia.php", s.handleToggleDishStatusDia)
		r.Get("/searchDishesDia.php", s.handleSearchDishesDia)

		r.With(s.requireAdmin).Post("/updateDish.php", s.handleUpdateDishFinde)
		r.With(s.requireAdmin).Post("/toggleDishStatus.php", s.handleToggleDishStatusGeneric)
		r.Get("/searchDishesFinde.php", s.handleSearchDishesFinde)

		r.With(s.requireAdmin).Post("/updatePostre.php", s.handleUpdatePostre)
		r.With(s.requireAdmin).Get("/updatePostre.php", s.handleUpdatePostre) // supports GET?action=getPostres
		r.With(s.requireAdmin).Get("/searchPostres.php", s.handleSearchPostres)

		// Legacy menu visibility backend.
		r.Route("/menuVisibilityBackend", func(r chi.Router) {
			r.With(s.requireAdmin).Post("/toggleMenuVisibility.php", s.handleToggleMenuVisibilityLegacy)
		})

		// Legacy group menus backend.
		r.Route("/menuDeGruposBackend", func(r chi.Router) {
			r.Get("/getAllMenus.php", s.handleGetAllGroupMenus)
			r.Get("/getMenu.php", s.handleGetGroupMenu)
			r.Get("/getActiveMenusForDisplay", s.handleGetActiveGroupMenusForDisplayRich)
			r.Get("/getActiveMenusForDisplay.php", s.handleGetActiveGroupMenusForDisplay)
			r.Get("/getMenuForDisplay", s.handleGetGroupMenuForDisplay)
			r.Get("/getMenuForDisplay.php", s.handleGetGroupMenuForDisplay)
			r.With(s.requireAdmin).Post("/addMenu.php", s.handleAddGroupMenu)
			r.With(s.requireAdmin).Post("/updateMenu.php", s.handleUpdateGroupMenu)
			r.With(s.requireAdmin).Put("/updateMenu.php", s.handleUpdateGroupMenu)
			r.With(s.requireAdmin).Post("/toggleActive.php", s.handleToggleGroupMenuActive)
			r.With(s.requireAdmin).Post("/deleteMenu.php", s.handleDeleteGroupMenu)
			r.With(s.requireAdmin).Delete("/deleteMenu.php", s.handleDeleteGroupMenu)
		})

		// Public availability helpers used by reservas.php.
		r.Post("/fetch_daily_limit.php", s.handleFetchDailyLimit)
		r.Post("/fetch_mesas_de_dos.php", s.handleFetchMesasDeDos)
		r.Get("/get_reservation_day_context.php", s.handleGetReservationDayContext)

		// Salón Condesa state: public GET, admin POST.
		r.Get("/salon_condesa_api.php", s.handleSalonCondesaGet)
		r.With(s.requireAdmin).Post("/salon_condesa_api.php", s.handleSalonCondesaSet)

		// Hour availability configuration (legacy /api/gethourdata.php + savehourdata.php).
		r.Get("/gethourdata.php", s.handleGetHourData)
		r.With(s.requireAdmin).Post("/savehourdata.php", s.handleSaveHourData)

		// Opening hours (public GET, admin POST).
		r.Get("/getopeninghours.php", s.handleGetOpeningHours)
		r.With(s.requireAdmin).Post("/editopeninghours.php", s.handleEditOpeningHours)

		// Hour percentages (public GET, admin POST).
		r.Get("/gethourpercentages.php", s.handleGetHourPercentages)
		r.With(s.requireAdmin).Post("/updatehourpercentages.php", s.handleUpdateHourPercentages)

		// Calendar data (admin UI).
		r.Get("/get_calendar_data.php", s.handleGetCalendarData)

		// Group menus: helper for reservas.php flow.
		r.Get("/getValidMenusForPartySize.php", s.handleGetValidMenusForPartySize)
		r.Get("/reservations/group-menus", s.handleGetValidMenusForPartySize)

		// Automation helpers (n8n).
		r.Get("/get_available_rice_types.php", s.handleGetAvailableRiceTypes)
		r.Get("/get_booking_availability_context.php", s.handleGetBookingAvailabilityContext)
		r.Post("/get_booking_availability_context.php", s.handleGetBookingAvailabilityContext)
		r.Post("/check_date_availability.php", s.handleCheckDateAvailability)
		r.Post("/check_party_size_availability.php", s.handleCheckPartySizeAvailability)
		r.Post("/validate_booking_modifiable.php", s.handleValidateBookingModifiable)
		r.Post("/update_reservation.php", s.handleUpdateReservation)
		r.Post("/save_modification_history.php", s.handleSaveModificationHistory)
		r.Post("/notify_restaurant_modification.php", s.handleNotifyRestaurantModification)

		// Navidad contact form.
		r.Post("/navidad_booking.php", s.handleNavidadBooking)

		// Conversation history storage endpoints.
		r.Get("/get_conversation_history.php", s.handleGetConversationHistory)
		r.Post("/save_conversation_message.php", s.handleSaveConversationMessage)

		// Legacy marketing/admin tool (AJAX mode only).
		r.With(s.requireAdmin).Post("/emailAdvertising/sendEmailAndWhastappAd.php", s.handleSendEmailAndWhatsappAd)

		// Legacy root endpoints used by n8n workflows (exposed under /api and aliased at /).
		r.Get("/get_conversation_state.php", s.handleGetConversationState)
		r.Post("/save_conversation_state.php", s.handleSaveConversationState)
		r.Get("/modification_checker.php", s.handleModificationChecker)
		r.Get("/checkcancel.php", s.handleCheckCancel)
		r.Post("/checkcancel.php", s.handleCheckCancel)
		r.Get("/n8nReminder.php", s.handleN8nReminder)

		// Public HTML endpoints used in WhatsApp links (legacy PHP pages).
		r.Get("/confirm_reservation.php", s.handleConfirmReservationPage)
		r.Post("/confirm_reservation.php", s.handleConfirmReservationPage)
		r.Get("/cancel_reservation.php", s.handleCancelReservationPage)
		r.Post("/cancel_reservation.php", s.handleCancelReservationPage)
		r.Get("/book_rice.php", s.handleBookRicePage)
		r.Post("/book_rice.php", s.handleBookRicePage)

		// Public booking creation (canonical route + legacy alias).
		r.Post("/bookings/front", s.handleInsertBookingFront)
		// Coordination id: stripe_prereserva_adelanto_v1
		r.Post("/bookings/front/checkout", s.handleBookingCheckoutCreate)
		r.Get("/bookings/checkout/demo/{id}", s.handleBookingCheckoutDemoPage)
		r.Post("/bookings/checkout/demo/{id}", s.handleBookingCheckoutDemoPage)
		r.Post("/bookings/checkout/{id}/complete", s.handleBookingCheckoutComplete)
		r.Post("/insert_booking_front.php", s.handleInsertBookingFront)

		// Admin booking management (confreservas.php).
		r.With(s.requireAdmin).Post("/insert_booking.php", s.handleInsertBookingAdmin)
		r.With(s.requireAdmin).Post("/fetch_bookings.php", s.handleFetchBookings)
		r.With(s.requireAdmin).Post("/get_booking.php", s.handleGetBooking)
		r.With(s.requireAdmin).Post("/edit_booking.php", s.handleEditBooking)
		r.With(s.requireAdmin).Post("/delete_booking.php", s.handleDeleteBooking)
		r.With(s.requireAdmin).Post("/update_table_number.php", s.handleUpdateTableNumber)
		r.With(s.requireAdmin).Post("/get_reservations.php", s.handleGetReservations)
		r.With(s.requireAdmin).Post("/fetch_cancelled_bookings.php", s.handleFetchCancelledBookings)
		r.With(s.requireAdmin).Post("/reactivate_booking.php", s.handleReactivateBooking)

		// Admin tools / settings.
		r.With(s.requireAdmin).Post("/update_daily_limit.php", s.handleUpdateDailyLimit)
		r.With(s.requireAdmin).Post("/limitemesasdedos.php", s.handleSetMesasDeDosLimit)
		r.With(s.requireAdmin).Post("/get_mesasdedos_limit.php", s.handleGetMesasDeDosLimit)
		r.With(s.requireAdmin).Post("/check_day_status.php", s.handleCheckDayStatus)
		r.With(s.requireAdmin).Post("/open_day.php", s.handleOpenDay)
		r.With(s.requireAdmin).Post("/close_day.php", s.handleCloseDay)
		r.With(s.requireAdmin).Post("/fetch_occupancy.php", s.handleFetchOccupancy)
	})

	// Public SPA (preact dist) when STATIC_DIR is configured. Wired as the
	// chi NotFound handler so every route registered above (API + legacy root
	// endpoints) keeps precedence; unmatched paths fall through to static files
	// with an index.html fallback for client-side routes.
	if s.cfg.StaticDir != "" {
		r.NotFound(s.publicSPAHandler().ServeHTTP)
	}

	return r
}

func (s *Server) resolveAllowedOrigin(origin string) string {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return ""
	}

	configured := strings.TrimSpace(s.cfg.CORSAllowOrigins)
	if configured == "" || configured == "*" {
		return "*"
	}

	for _, candidate := range strings.Split(configured, ",") {
		allowed := strings.TrimSpace(candidate)
		if allowed == "" {
			continue
		}
		if allowed == "*" {
			return "*"
		}
		if strings.EqualFold(allowed, origin) {
			return origin
		}
	}
	return ""
}

func (s *Server) requireAdmin(next http.Handler) http.Handler {
	// If ADMIN_TOKEN is not set, don't gate admin endpoints (dev convenience).
	if strings.TrimSpace(s.cfg.AdminToken) == "" {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimSpace(r.Header.Get("X-Admin-Token"))
		if token == "" {
			// Bearer token support.
			authz := strings.TrimSpace(r.Header.Get("Authorization"))
			if strings.HasPrefix(strings.ToLower(authz), "bearer ") {
				token = strings.TrimSpace(authz[len("bearer "):])
			}
		}

		if token == "" || token != s.cfg.AdminToken {
			httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleMenuVisibility(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusNotFound, "Unknown restaurant")
		return
	}

	rows, err := s.db.QueryContext(r.Context(), portableSQL("SELECT menu_key, is_active FROM menu_visibility WHERE restaurant_id = ?"), restaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando menu_visibility")
		return
	}
	defer rows.Close()

	visibility := map[string]bool{
		"menudeldia":      true,
		"menufindesemana": true,
	}

	for rows.Next() {
		var key string
		var active int
		if err := rows.Scan(&key, &active); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo menu_visibility")
			return
		}
		visibility[key] = active != 0
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":        true,
		"menuVisibility": visibility,
	})
}

type Dish struct {
	Descripcion        string   `json:"descripcion"`
	Alergenos          []string `json:"alergenos"`
	DescripcionEnglish string   `json:"descripcion_english,omitempty"`
}

type MenuResponse struct {
	Success     bool   `json:"success"`
	Entrantes   []Dish `json:"entrantes"`
	Principales []Dish `json:"principales"`
	Arroces     []Dish `json:"arroces"`
	Precio      string `json:"precio"`
}

func (s *Server) handleMenuDia(w http.ResponseWriter, r *http.Request) {
	resp, err := s.fetchMenuByTable(r, "DIA")
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleMenuFinde(w http.ResponseWriter, r *http.Request) {
	resp, err := s.fetchMenuByTable(r, "FINDE")
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) fetchMenuByTable(r *http.Request, table string) (MenuResponse, error) {
	if !s.legacyMenuTableExists(r.Context(), table) {
		return MenuResponse{Success: true, Entrantes: []Dish{}, Principales: []Dish{}, Arroces: []Dish{}}, nil
	}
	entrantes, err := s.fetchDishes(r, table, "ENTRANTE")
	if err != nil {
		return MenuResponse{}, err
	}
	principales, err := s.fetchDishes(r, table, "PRINCIPAL")
	if err != nil {
		return MenuResponse{}, err
	}
	arroces, err := s.fetchDishes(r, table, "ARROZ")
	if err != nil {
		return MenuResponse{}, err
	}

	precio, err := s.fetchPrecio(r, table)
	if err != nil {
		return MenuResponse{}, err
	}

	return MenuResponse{
		Success:     true,
		Entrantes:   entrantes,
		Principales: principales,
		Arroces:     arroces,
		Precio:      precio,
	}, nil
}

func (s *Server) fetchDishes(r *http.Request, table string, dishType string) ([]Dish, error) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		return nil, errors.New("Unknown restaurant")
	}

	// table is a code constant with its exact source case; PG needs the mixed-case
	// identifiers quoted (tables were created quoted by the migration).
	q := nativeSQL(
		"SELECT NUM, DESCRIPCION, alergenos FROM "+table+" WHERE restaurant_id = ? AND TIPO = ? AND active = 1 ORDER BY NUM ASC",
		`SELECT "NUM", "DESCRIPCION", alergenos FROM "`+table+`" WHERE restaurant_id = ? AND "TIPO" = ? AND active = 1 ORDER BY "NUM" ASC`)
	rows, err := s.db.QueryContext(r.Context(), selectedSQL(q), restaurantID, dishType)
	if err != nil {
		return nil, errors.New("Error consultando " + table)
	}
	defer rows.Close()

	var dishes []Dish
	var ids []int64
	for rows.Next() {
		var num int64
		var descripcion string
		var alergenosRaw sql.NullString
		if err := rows.Scan(&num, &descripcion, &alergenosRaw); err != nil {
			return nil, errors.New("Error leyendo " + table)
		}
		dishes = append(dishes, Dish{
			Descripcion: descripcion,
			Alergenos:   parseAlergenos(alergenosRaw),
		})
		ids = append(ids, num)
	}
	if all, err := s.loadTranslations(r.Context(), restaurantID, table, ids, translationLang); err == nil {
		for i := range dishes {
			if en := translationOr(all[ids[i]], "descripcion"); en != "" {
				dishes[i].DescripcionEnglish = en
			}
		}
	}
	return dishes, nil
}

func (s *Server) fetchPrecio(r *http.Request, table string) (string, error) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		return "", errors.New("Unknown restaurant")
	}

	q := nativeSQL(
		"SELECT DESCRIPCION FROM "+table+" WHERE restaurant_id = ? AND TIPO = 'PRECIO' AND active = 1 ORDER BY NUM ASC LIMIT 1",
		`SELECT "DESCRIPCION" FROM "`+table+`" WHERE restaurant_id = ? AND "TIPO" = 'PRECIO' AND active = 1 ORDER BY "NUM" ASC LIMIT 1`)
	var precio sql.NullString
	if err := s.db.QueryRowContext(r.Context(), selectedSQL(q), restaurantID).Scan(&precio); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", errors.New("Error consultando precio en " + table)
	}
	if !precio.Valid {
		return "", nil
	}
	return precio.String, nil
}

func (s *Server) handlePostres(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusNotFound, "Unknown restaurant")
		return
	}

	rows, err := s.db.QueryContext(r.Context(), nativeSQL("SELECT NUM, DESCRIPCION, alergenos FROM POSTRES WHERE restaurant_id = ? AND active = 1 ORDER BY NUM ASC", `SELECT "NUM", "DESCRIPCION", alergenos FROM "POSTRES" WHERE restaurant_id = ? AND active = 1 ORDER BY "NUM" ASC`), restaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando POSTRES")
		return
	}
	defer rows.Close()

	var postres []Dish
	var ids []int64
	for rows.Next() {
		var num int64
		var descripcion string
		var alergenosRaw sql.NullString
		if err := rows.Scan(&num, &descripcion, &alergenosRaw); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo POSTRES")
			return
		}
		postres = append(postres, Dish{
			Descripcion: descripcion,
			Alergenos:   parseAlergenos(alergenosRaw),
		})
		ids = append(ids, num)
	}

	if all, err := s.loadTranslations(r.Context(), restaurantID, entityPostres, ids, translationLang); err == nil {
		for i := range postres {
			if en := translationOr(all[ids[i]], "descripcion"); en != "" {
				postres[i].DescripcionEnglish = en
			}
		}
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"postres": postres,
	})
}

func (s *Server) handleVinos(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusNotFound, "Unknown restaurant")
		return
	}

	q := r.URL.Query()

	includeImage := true
	if v := q.Get("include_image"); v != "" {
		if parsed, err := strconv.ParseBool(v); err == nil {
			includeImage = parsed
		}
	}

	active := 1
	if v := q.Get("active"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			active = parsed
		}
	}

	var requestedNum *int
	if v := q.Get("num"); v != "" {
		parsed, err := strconv.Atoi(v)
		if err != nil || parsed <= 0 {
			httpx.WriteError(w, http.StatusBadRequest, "El parámetro num debe ser un entero mayor que 0")
			return
		}
		requestedNum = &parsed
	}

	tipo := q.Get("tipo")
	if requestedNum == nil && tipo == "" {
		httpx.WriteError(w, http.StatusBadRequest, "El parámetro tipo es obligatorio")
		return
	}

	// The response keeps naming each wine by its legacy num, which is what the
	// map join below materialises, and by the legacy ordering the frontend
	// relies on.
	// Reviewed fragments: vinoV2From (plain LEFT JOIN) and
	// vinoV2WhereLegacyNumJoined (scalar subquery) are valid on both dialects;
	// vinoV2NumExpr uses CAST AS SIGNED (MySQL-only) and the has_foto boolean
	// expression is scanned into an int, so both get explicit PG variants.
	fields := nativeSQL(vinoV2NumExpr, `CAST(COALESCE(m.legacy_num, v.id) AS bigint)`) +
		nativeSQL(` AS num, nombre, precio, descripcion, bodega, denominacion_origen, tipo, graduacion, anyo, active, (foto_path IS NOT NULL AND LENGTH(foto_path) > 0) AS has_foto`,
			` AS num, nombre, precio, descripcion, bodega, denominacion_origen, tipo, graduacion, anyo, active, CASE WHEN foto_path IS NOT NULL AND LENGTH(foto_path) > 0 THEN 1 ELSE 0 END AS has_foto`)
	if includeImage {
		fields += ", foto_path"
	}

	query := "SELECT " + fields + " " + vinoV2From + " WHERE v.restaurant_id = ? AND v.active = ?"
	args := []any{restaurantID, active}
	if requestedNum != nil {
		query += " AND " + vinoV2WhereLegacyNumJoined
		args = append(args, vinoV2LegacyNumArgs(restaurantID, *requestedNum)...)
	} else {
		query += " AND v.tipo = ?"
		args = append(args, tipo)
	}

	query += " ORDER BY num ASC"
	if requestedNum != nil {
		query += " LIMIT 1"
	}

	rows, err := s.db.QueryContext(r.Context(), portableSQL(query), args...)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando VINOS")
		return
	}
	defer rows.Close()

	type Vino struct {
		Num                       int     `json:"num"`
		Nombre                    string  `json:"nombre"`
		Precio                    float64 `json:"precio"`
		Descripcion               string  `json:"descripcion"`
		Bodega                    string  `json:"bodega"`
		DenominacionOrigen        string  `json:"denominacion_origen"`
		Tipo                      string  `json:"tipo"`
		Graduacion                float64 `json:"graduacion"`
		Anyo                      string  `json:"anyo"`
		Active                    int     `json:"active"`
		HasFoto                   bool    `json:"has_foto"`
		FotoURL                   *string `json:"foto_url,omitempty"`
		NombreEnglish             string  `json:"nombre_english,omitempty"`
		DescripcionEnglish        string  `json:"descripcion_english,omitempty"`
		BodegaEnglish             string  `json:"bodega_english,omitempty"`
		DenominacionOrigenEnglish string  `json:"denominacion_origen_english,omitempty"`
		TipoEnglish               string  `json:"tipo_english,omitempty"`
	}

	var vinos []Vino
	for rows.Next() {
		var v Vino
		var nombre sql.NullString
		var precio sql.NullFloat64
		var descripcion sql.NullString
		var bodega sql.NullString
		var denominacionOrigen sql.NullString
		var tipoVal sql.NullString
		var graduacion sql.NullFloat64
		var anyo sql.NullString
		var hasFotoInt int
		var fotoPath sql.NullString

		if includeImage {
			if err := rows.Scan(&v.Num, &nombre, &precio, &descripcion, &bodega, &denominacionOrigen, &tipoVal, &graduacion, &anyo, &v.Active, &hasFotoInt, &fotoPath); err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo VINOS")
				return
			}
			if fotoPath.Valid && strings.TrimSpace(fotoPath.String) != "" {
				u := s.bunnyPullURL(r.Context(), restaurantID, fotoPath.String)
				v.FotoURL = &u
			}
		} else {
			if err := rows.Scan(&v.Num, &nombre, &precio, &descripcion, &bodega, &denominacionOrigen, &tipoVal, &graduacion, &anyo, &v.Active, &hasFotoInt); err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo VINOS")
				return
			}
		}

		// Some legacy rows may contain NULLs in nullable columns; normalize to zero-values
		// to keep response shape stable for the frontend.
		if nombre.Valid {
			v.Nombre = nombre.String
		}
		if precio.Valid {
			v.Precio = precio.Float64
		}
		if descripcion.Valid {
			v.Descripcion = descripcion.String
		}
		if bodega.Valid {
			v.Bodega = bodega.String
		}
		if denominacionOrigen.Valid {
			v.DenominacionOrigen = denominacionOrigen.String
		}
		if tipoVal.Valid {
			v.Tipo = tipoVal.String
		}
		if graduacion.Valid {
			v.Graduacion = graduacion.Float64
		}
		if anyo.Valid {
			v.Anyo = anyo.String
		}

		v.HasFoto = hasFotoInt != 0
		vinos = append(vinos, v)
	}

	if len(vinos) > 0 {
		ids := make([]int64, 0, len(vinos))
		for _, v := range vinos {
			ids = append(ids, int64(v.Num))
		}
		if all, err := s.loadTranslations(r.Context(), restaurantID, entityVinos, ids, translationLang); err == nil {
			for i := range vinos {
				m := all[int64(vinos[i].Num)]
				if m == nil {
					continue
				}
				vinos[i].NombreEnglish = translationOr(m, "nombre")
				vinos[i].DescripcionEnglish = translationOr(m, "descripcion")
				vinos[i].BodegaEnglish = translationOr(m, "bodega")
				vinos[i].DenominacionOrigenEnglish = translationOr(m, "denominacion_origen")
				vinos[i].TipoEnglish = translationOr(m, "tipo")
			}
		}
	}

	response := map[string]any{
		"success": true,
		"vinos":   vinos,
	}
	payload, _ := json.Marshal(response)

	// Dynamic admin-editable content: never serve stale. `no-cache` forces
	// revalidation against the ETag on every request (304 when unchanged),
	// so BO edits are visible immediately without losing bandwidth savings.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Surrogate-Control", "no-cache")
	w.Header().Set("Vary", "Accept-Encoding")

	etag := `"` + md5Hex(payload) + `"`
	w.Header().Set("ETag", etag)
	if inm := r.Header.Get("If-None-Match"); strings.TrimSpace(inm) == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func parseAlergenos(raw sql.NullString) []string {
	if !raw.Valid {
		return []string{}
	}
	s := strings.TrimSpace(raw.String)
	if s == "" || s == "null" {
		return []string{}
	}

	var out []string
	if err := json.Unmarshal([]byte(s), &out); err == nil && len(out) > 0 {
		return out
	}

	parts := strings.Split(s, ",")
	var cleaned []string
	for _, part := range parts {
		t := strings.TrimSpace(part)
		if t == "" {
			continue
		}
		cleaned = append(cleaned, t)
	}
	return cleaned
}

type seoRoutesManifest struct {
	Redirects map[string]string `json:"redirects"`
	// TemporaryRedirects lists the sources of Redirects that answer 302: an old
	// celebration route while its menu is not published.
	// Coordination id: special_menu_schedule_v1
	TemporaryRedirects []string          `json:"temporaryRedirects"`
	GonePaths          []string          `json:"gonePaths"`
	MenuPaths          map[string]string `json:"menuPaths"`
	GroupMenuPaths     map[string]string `json:"groupMenuPaths"`
	AppPaths           []string          `json:"appPaths"`
}

func readSEORoutesManifest(fsys fs.FS) *seoRoutesManifest {
	data, err := fs.ReadFile(fsys, "seo-routes.json")
	if err != nil {
		return nil
	}
	var manifest seoRoutesManifest
	if json.Unmarshal(data, &manifest) != nil {
		return nil
	}
	return &manifest
}

// redirect answers a manifest redirect with its own status. bare is the source
// path without the language prefix.
func (m *seoRoutesManifest) redirect(w http.ResponseWriter, r *http.Request, bare, target string) {
	if m == nil || !slices.Contains(m.TemporaryRedirects, bare) {
		seoRedirect(w, r, target)
		return
	}
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.Redirect(w, r, target, http.StatusFound)
}

func canonicalPublicHost(manifest *seoRoutesManifest) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				next.ServeHTTP(w, r)
				return
			}
			host := strings.ToLower(stripPort(firstForwardedHost(r)))
			forwardedProto := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]))
			https := r.TLS != nil || forwardedProto == "https"
			canonicalHost := "www.alqueriavillacarmen.com"
			if target, ok := seoGroupMenuTarget(manifest, r.URL.Path, r.URL.Query()); ok {
				http.Redirect(w, r, "https://www.alqueriavillacarmen.com"+target, http.StatusMovedPermanently)
				return
			}
			indexTarget := ""
			if r.URL.Path == "/index.html" {
				indexTarget = "/"
			} else if r.URL.Path == "/en/index.html" {
				indexTarget = "/en"
			}
			if indexTarget != "" {
				seoRedirect(w, r, "https://www.alqueriavillacarmen.com"+indexTarget)
				return
			}
			if (host != "alqueriavillacarmen.com" && host != canonicalHost) || (host == canonicalHost && https) {
				next.ServeHTTP(w, r)
				return
			}
			target := r.URL.EscapedPath()
			if target == "" {
				target = "/"
			}
			if manifest != nil {
				for _, gonePath := range manifest.GonePaths {
					if r.URL.Path == gonePath {
						next.ServeHTTP(w, r)
						return
					}
				}
				path := r.URL.Path
				localePrefix := ""
				if path == "/en" || strings.HasPrefix(path, "/en/") {
					localePrefix = "/en"
					path = strings.TrimPrefix(path, "/en")
				}
				if legacyTarget, ok := manifest.Redirects[path]; ok {
					target = seoLocaleRedirectTarget(localePrefix, legacyTarget)
				} else if menuTarget, ok := seoMenuTarget(manifest, r.URL.Path); ok {
					target = menuTarget
				}
			}
			manifest.redirect(w, r, strings.TrimPrefix(r.URL.Path, "/en"), "https://www.alqueriavillacarmen.com"+target)
			return
		})
	}
}

// seoLocaleRedirectTarget joins a locale prefix with a manifest redirect
// target without creating a trailing-slash hop: /en/index.php resolves to
// /en in one 301, not to /en/ (which trailingSlashRedirect then sends to
// /en). The root target keeps its slash when there is no locale prefix.
func seoLocaleRedirectTarget(localePrefix, target string) string {
	joined := localePrefix + target
	if len(joined) > 1 {
		joined = strings.TrimSuffix(joined, "/")
	}
	return joined
}

func seoRedirect(w http.ResponseWriter, r *http.Request, target string) {
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

func seoMenuTarget(manifest *seoRoutesManifest, requestPath string) (string, bool) {
	if manifest == nil {
		return "", false
	}
	prefix := ""
	path := strings.TrimSuffix(requestPath, "/")
	if path == "/en" || strings.HasPrefix(path, "/en/") {
		prefix = "/en"
		path = strings.TrimPrefix(path, "/en")
	}
	if !strings.HasPrefix(path, "/menu/") {
		return "", false
	}
	parts := strings.Split(strings.TrimPrefix(path, "/menu/"), "/")
	if len(parts) < 1 || len(parts) > 2 || parts[0] == "" {
		return "", false
	}
	target, ok := manifest.MenuPaths[parts[0]]
	if !ok || path == target {
		return "", false
	}
	return prefix + target, true
}

// seoGroupMenuTarget resolves only active group menus from the build manifest.
// Removing the consumed menu parameter also keeps tracking parameters without
// creating a second redirect or redirecting an inactive/unknown menu ID.
func seoGroupMenuTarget(manifest *seoRoutesManifest, requestPath string, query url.Values) (string, bool) {
	if manifest == nil {
		return "", false
	}
	path := strings.TrimSuffix(requestPath, "/")
	prefix := ""
	if path == "/en/menusdegrupos" {
		prefix = "/en"
	} else if path != "/menusdegrupos" {
		return "", false
	}
	menuID := query.Get("menu")
	target, ok := manifest.GroupMenuPaths[menuID]
	if !ok || target == "" {
		return "", false
	}
	remaining := make(url.Values, len(query))
	for key, values := range query {
		if key != "menu" {
			remaining[key] = append([]string(nil), values...)
		}
	}
	target = prefix + target
	if encoded := remaining.Encode(); encoded != "" {
		target += "?" + encoded
	}
	return target, true
}

func isSPAApplicationPath(requestPath string, appPaths map[string]bool) bool {
	path := strings.TrimSuffix(requestPath, "/")
	if path == "/en" {
		path = "/"
	} else if strings.HasPrefix(path, "/en/") {
		path = strings.TrimPrefix(path, "/en")
	}
	if path == "" {
		path = "/"
	}
	return appPaths[path] || strings.HasPrefix(path, "/backoffice/")
}

func serveSPAStatus(w http.ResponseWriter, r *http.Request, fsys fs.FS, name string, status int) {
	data, err := fs.ReadFile(fsys, name)
	if err != nil {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// seoLiveSnapshot resolves the restaurant of the request and builds the
// snapshot the live index caches. Coordination id: seo_live_index_v1
func (s *Server) seoLiveSnapshot(r *http.Request) (*seoLiveSnapshot, error) {
	restaurantID, ok := s.resolveRestaurantID(r)
	if !ok {
		return nil, fmt.Errorf("no restaurant for the public index")
	}
	return s.seoLiveSnapshotFor(r.Context(), restaurantID)
}

// giftSEOStateFor adapts giftSEOLoad to the live index.
func (s *Server) giftSEOStateFor(ctx context.Context, r *http.Request) giftSEOState {
	return s.giftSEOLoad(ctx, r)
}

func (s *Server) publicSPAHandler() http.Handler {
	s.spaOnce.Do(func() {
		fallback := SPAHandler(s.cfg.StaticDir)
		withMarkdown := newPublicMarkdownHandler(s.cfg.StaticDir, fallback, s.loadEditorialRiceMenus)
		// Coordination id: gift_cards_seo_routes_v1
		withGift := s.giftSEOHandler(s.cfg.StaticDir, newEditorialRiceSSR(s.cfg.StaticDir, withMarkdown, s.loadEditorialRiceMenus))
		// Coordination id: seo_live_index_v1 - the live index sits outside
		// giftSEOHandler so it answers /sitemap.xml before the baked one, and
		// decides the status code of /platos/ and /vinos/ from the registry
		// instead of from the image.
		live := newSeoLiveIndex(s.cfg.StaticDir, withGift, s.seoLiveSnapshot, s.loadEditorialRiceMenus, s.giftSEOStateFor)
		s.seoLiveIndex.Store(live)
		// Coordination id: special_menu_schedule_v1 - outermost, so the result
		// of the day wins over everything baked in the image.
		s.spaHandler = trailingSlashRedirect(readSEORoutesManifest(os.DirFS(s.cfg.StaticDir)), s.specialMenuPagesHandler(s.cfg.StaticDir, live))
	})
	return s.spaHandler
}

// trailingSlashRedirect sends every public page URL with a trailing slash
// (/contacto/, /en/) to its slashless canonical with one 301, so crawlers stop
// finding a 200 duplicate of each page. A legacy menu URL (/menu/<id>/, also
// under /en) resolves straight to its final slug instead of to /menu/<id>,
// which the SPA would then redirect again. Backslashes become slashes
// (browsers read them as /) and leading slashes collapse to one, so //host/
// or /\host/ can never become an off-site redirect.
// Coordination id: seo_trailing_slash_301_v1
func trailingSlashRedirect(manifest *seoRoutesManifest, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.ReplaceAll(r.URL.Path, "\\", "/")
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			len(path) > 1 && strings.HasSuffix(path, "/") &&
			!strings.HasPrefix(r.RequestURI, "/api/") && !strings.HasPrefix(path, "/backoffice/") {
			target := "/" + strings.Trim(path, "/")
			if menuTarget, ok := seoMenuTarget(manifest, path); ok {
				target = menuTarget
			}
			log.Printf("[seo_trailing_slash_301_v1] redirect path=%q", path)
			seoRedirect(w, r, target)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func SPAHandler(staticDir string) http.Handler {
	fsys := os.DirFS(staticDir)
	manifest := readSEORoutesManifest(fsys)
	gonePaths := map[string]bool{}
	appPaths := map[string]bool{}
	if manifest != nil {
		for _, path := range manifest.GonePaths {
			gonePaths[path] = true
		}
		for _, path := range manifest.AppPaths {
			appPaths[path] = true
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if manifest != nil {
			redirectPath := r.URL.Path
			localePrefix := ""
			if redirectPath == "/en" || strings.HasPrefix(redirectPath, "/en/") {
				localePrefix = "/en"
				redirectPath = strings.TrimPrefix(redirectPath, "/en")
			}
			if target, ok := manifest.Redirects[redirectPath]; ok {
				manifest.redirect(w, r, redirectPath, seoLocaleRedirectTarget(localePrefix, target))
				return
			}
			if gonePaths[r.URL.Path] {
				serveSPAStatus(w, r, fsys, "gone.html", http.StatusGone)
				return
			}
			if target, ok := seoMenuTarget(manifest, r.URL.Path); ok {
				seoRedirect(w, r, target)
				return
			}
		}

		path := strings.Trim(r.URL.Path, "/")
		if path == "" {
			path = "index.html"
		}
		// Coordination id: seo_404_cleanup_v1 - internal page templates are
		// never public pages (empty head, no canonical).
		if path == "gift-shell.html" || path == "gone.html" || strings.HasPrefix(path, "special-menu-shell.") {
			serveSPAStatus(w, r, fsys, "404.html", http.StatusNotFound)
			return
		}
		if strings.HasPrefix(path, "assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		if strings.HasSuffix(path, ".webmanifest") {
			w.Header().Set("Content-Type", "application/manifest+json")
		}

		if info, err := fs.Stat(fsys, path); err == nil {
			if !info.IsDir() {
				http.ServeFileFS(w, r, fsys, path)
				return
			}
			indexPath := strings.TrimSuffix(path, "/") + "/index.html"
			if _, err := fs.Stat(fsys, indexPath); err == nil {
				http.ServeFileFS(w, r, fsys, indexPath)
				return
			}
		}

		// The manifest distinguishes client-side application routes from unknown
		// URLs. Older distributions without it retain the original SPA fallback.
		if manifest == nil || isSPAApplicationPath(r.URL.Path, appPaths) {
			http.ServeFileFS(w, r, fsys, "index.html")
			return
		}
		serveSPAStatus(w, r, fsys, "404.html", http.StatusNotFound)
	})
}

// spaPagePaths are client-side routes that collide with root-level public API
// endpoints (the /api prefix is stripped before routing, so /api/vinos and the
// SPA page /vinos land on the same pattern). Public page URLs must not be
// interpreted as their colliding JSON endpoints
// merely because a crawler or curl sends Accept: */* (or omits Accept). The
// original RequestURI preserves the /api prefix stripped by the middleware.
var spaPagePaths = map[string]bool{
	"/vinos":   true,
	"/postres": true,
}

// spaNavigationSplit serves the SPA shell for navigation requests to
// colliding page paths before they reach the API routes. No-op unless
// StaticDir is configured.
func (s *Server) spaNavigationSplit(next http.Handler) http.Handler {
	if strings.TrimSpace(s.cfg.StaticDir) == "" {
		return next
	}
	handler := s.publicSPAHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept := r.Header.Get("Accept")
		publicNavigation := !strings.Contains(accept, "application/json") || strings.Contains(accept, "text/html")
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			spaPagePaths[r.URL.Path] && !strings.HasPrefix(r.RequestURI, "/api/") && publicNavigation {
			handler.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
