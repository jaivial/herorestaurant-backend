package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/sqldb"
)

type boLoginRequest struct {
	Email      string `json:"email"`
	Identifier string `json:"identifier"`
	Password   string `json:"password"`
}

type boActiveRestaurantRequest struct {
	RestaurantID int `json:"restaurantId"`
}

type boSetPasswordRequest struct {
	Password        string `json:"password"`
	ConfirmPassword string `json:"confirmPassword"`
	PasswordRepeat  string `json:"passwordRepeat"`
}

func (s *Server) handleBOLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}

	// Allow provisioning a first admin in brand new DBs.
	if err := s.ensureBootstrapAdmin(r.Context()); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error bootstrapping admin")
		return
	}

	var req boLoginRequest
	if err := readJSONBody(r, &req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{ // client treats non-2xx as transport error
			"success": false,
			"message": "Invalid JSON",
		})
		return
	}

	identifier := strings.ToLower(strings.TrimSpace(req.Identifier))
	if identifier == "" {
		identifier = strings.ToLower(strings.TrimSpace(req.Email))
	}
	password := req.Password
	if identifier == "" || password == "" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Usuario/email y password son requeridos",
		})
		return
	}

	// Brute-force guard: cap attempts per source IP and per target account.
	if !allowBOLoginAttempt(clientIP(r), identifier) {
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
			"success": false,
			"code":    "LOGIN_RATE_LIMITED",
			"message": "Demasiados intentos. Prueba de nuevo en unos minutos.",
		})
		return
	}

	var (
		userID             int
		dbEmail            string
		dbUsername         sql.NullString
		name               string
		hash               string
		isSuper            int
		mustChangePassword int
	)
	err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT
			id,
			email,
			username,
			name,
			password_hash,
			is_superadmin,
			must_change_password
		FROM bo_users
		WHERE LOWER(TRIM(email)) = LOWER(TRIM(?))
			OR LOWER(TRIM(COALESCE(username, ''))) = LOWER(TRIM(?))
		ORDER BY
			CASE
				WHEN LOWER(TRIM(email)) = LOWER(TRIM(?)) THEN 0
				ELSE 1
			END ASC
		LIMIT 1
	`), identifier, identifier, identifier).Scan(&userID, &dbEmail, &dbUsername, &name, &hash, &isSuper, &mustChangePassword)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"success": false,
				"message": "Credenciales invalidas",
			})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo usuario")
		return
	}

	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Credenciales invalidas",
		})
		return
	}

	restaurants, err := s.listUserRestaurants(r.Context(), userID, isSuper != 0)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo restaurantes")
		return
	}
	if len(restaurants) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Tu cuenta no tiene restaurantes asignados",
		})
		return
	}

	activeRestaurantID := restaurants[0].ID
	roleSlug, err := s.getBOUserRoleForRestaurant(r.Context(), userID, activeRestaurantID, isSuper != 0)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo rol")
		return
	}
	roleImportance, err := s.roleImportance(r.Context(), roleSlug)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo importancia de rol")
		return
	}
	appVersion, err := s.getBOUserAppVersionForRestaurant(r.Context(), userID, activeRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo version de app")
		return
	}
	sectionAccess, err := s.roleSectionsForVersion(r.Context(), roleSlug, appVersion)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo permisos de rol")
		return
	}

	token, tokenSHA, err := newBOSessionToken()
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error creando sesion")
		return
	}
	ttl := boSessionTTL()
	expiresAt := time.Now().Add(ttl)

	ip := clientIP(r)
	ua := strings.TrimSpace(r.Header.Get("User-Agent"))
	if len(ua) > 250 {
		ua = ua[:250]
	}

	_, err = s.db.ExecContext(r.Context(), portableSQL(`
		INSERT INTO bo_sessions (token_sha256, user_id, active_restaurant_id, expires_at, ip, user_agent)
		VALUES (?, ?, ?, ?, ?, ?)
	`), tokenSHA, userID, activeRestaurantID, expiresAt.UTC(), ip, ua) // naive UTC datetime column on both dialects
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando sesion")
		return
	}

	setBOSessionCookie(w, r, token, expiresAt, ttl)
	w.Header().Set(boSessionMovingExpirationHeader, expiresAt.UTC().Format(time.RFC3339))

	sess := boSession{
		User: boUser{
			ID:             userID,
			Email:          dbEmail,
			Username:       strings.TrimSpace(dbUsername.String),
			Name:           name,
			Role:           roleSlug,
			RoleImportance: roleImportance,
			SectionAccess:  sectionAccess,
			AppVersion:     appVersion,
			MustChangePass: mustChangePassword != 0,
		},
		Restaurants:        restaurants,
		ActiveRestaurantID: activeRestaurantID,
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"session": sess,
	})
}

func (s *Server) handleBOLogout(w http.ResponseWriter, r *http.Request) {
	// Idempotent: always clear cookie.
	if c, err := r.Cookie(boSessionCookieName); err == nil && strings.TrimSpace(c.Value) != "" {
		token := strings.TrimSpace(c.Value)
		_, _ = s.db.ExecContext(r.Context(), nativeSQL("DELETE FROM bo_sessions WHERE token_sha256 = ?", "DELETE FROM bo_sessions WHERE app.norm_ascii(token_sha256) = app.norm_ascii(?)"), sha256Hex(token))
		if s.sessionCache != nil {
			s.sessionCache.invalidate(sha256Hex(token))
		}
	}

	secure := boSessionCookieSecure(r)
	http.SetCookie(w, &http.Cookie{
		Name:     boSessionCookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   secure,
		SameSite: http.SameSiteLaxMode,
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
	})

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
	})
}

func (s *Server) handleBOMe(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	restaurants, err := s.listUserRestaurants(r.Context(), a.User.ID, a.User.isSuperadmin)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo restaurantes")
		return
	}
	if len(restaurants) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Tu cuenta no tiene restaurantes asignados",
		})
		return
	}

	activeID := a.ActiveRestaurantID
	roleSlug := a.User.Role
	roleImportance := a.User.RoleImportance
	sectionAccess := a.User.SectionAccess
	appVersion := a.User.AppVersion
	if activeID == 0 || !restaurantInList(restaurants, activeID) {
		activeID = restaurants[0].ID
		_, _ = s.db.ExecContext(r.Context(), portableSQL("UPDATE bo_sessions SET active_restaurant_id = ? WHERE id = ?"), activeID, a.SessionID)
		roleSlug, err = s.getBOUserRoleForRestaurant(r.Context(), a.User.ID, activeID, a.User.isSuperadmin)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo rol")
			return
		}
		roleImportance, err = s.roleImportance(r.Context(), roleSlug)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo importancia de rol")
			return
		}
		appVersion, err = s.getBOUserAppVersionForRestaurant(r.Context(), a.User.ID, activeID)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo version de app")
			return
		}
		sectionAccess, err = s.roleSectionsForVersion(r.Context(), roleSlug, appVersion)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo permisos de rol")
			return
		}
	}

	prefs, perr := s.getUserPreferences(r.Context(), a.User.ID, activeID)
	if perr != nil {
		// Best-effort: never fail the session handshake on a preference read.
		prefs = map[string]string{}
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"session": boSession{
			User: boUser{
				ID:             a.User.ID,
				Email:          a.User.Email,
				Username:       a.User.Username,
				Name:           a.User.Name,
				Role:           roleSlug,
				RoleImportance: roleImportance,
				SectionAccess:  sectionAccess,
				AppVersion:     appVersion,
				MustChangePass: a.User.MustChangePass,
			},
			Restaurants:        restaurants,
			ActiveRestaurantID: activeID,
			Preferences:        prefs,
		},
	})
}

func (s *Server) handleBOSetPassword(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req boSetPasswordRequest
	if err := readJSONBody(r, &req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid JSON",
		})
		return
	}
	password := strings.TrimSpace(req.Password)
	confirm := strings.TrimSpace(req.ConfirmPassword)
	if confirm == "" {
		confirm = strings.TrimSpace(req.PasswordRepeat)
	}
	if password == "" || confirm == "" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Password requerida",
		})
		return
	}
	if password != confirm {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Las passwords no coinciden",
		})
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "No se pudo guardar password")
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error iniciando transaccion")
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(r.Context(), portableSQL(`
		UPDATE bo_users
		SET password_hash = ?, must_change_password = 0
		WHERE id = ?
	`), string(hash), a.User.ID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "No se pudo actualizar password")
		return
	}

	_ = sqldb.TxStatementScope(r.Context(), sqlDialect, tx, func() error {
		_, e := tx.ExecContext(r.Context(), nativeSQL(`
		UPDATE bo_password_reset_tokens
		SET invalidated_at = NOW(), invalidated_reason = 'password-updated'
		WHERE bo_user_id = ?
			AND used_at IS NULL
			AND invalidated_at IS NULL
			AND expires_at > NOW()
	`, `
		UPDATE bo_password_reset_tokens
		SET invalidated_at = (date_trunc('second', statement_timestamp()) AT TIME ZONE 'UTC'), invalidated_reason = 'password-updated'
		WHERE bo_user_id = ?
			AND used_at IS NULL
			AND invalidated_at IS NULL
			AND expires_at > (date_trunc('second', statement_timestamp()) AT TIME ZONE 'UTC')
	`), a.User.ID)
		return e
	})

	_ = sqldb.TxStatementScope(r.Context(), sqlDialect, tx, func() error {
		_, e := tx.ExecContext(r.Context(), nativeSQL(`
		UPDATE bo_member_invitation_tokens
		SET invalidated_at = NOW(), invalidated_reason = 'password-updated'
		WHERE bo_user_id = ?
			AND used_at IS NULL
			AND invalidated_at IS NULL
			AND expires_at > NOW()
	`, `
		UPDATE bo_member_invitation_tokens
		SET invalidated_at = (date_trunc('second', statement_timestamp()) AT TIME ZONE 'UTC'), invalidated_reason = 'password-updated'
		WHERE bo_user_id = ?
			AND used_at IS NULL
			AND invalidated_at IS NULL
			AND expires_at > (date_trunc('second', statement_timestamp()) AT TIME ZONE 'UTC')
	`), a.User.ID)
		return e
	})

	if err := tx.Commit(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando password")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
	})
}

func (s *Server) handleBOSetActiveRestaurant(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req boActiveRestaurantRequest
	if err := readJSONBody(r, &req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid JSON",
		})
		return
	}
	if req.RestaurantID <= 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "restaurantId invalido",
		})
		return
	}

	restaurants, err := s.listUserRestaurants(r.Context(), a.User.ID, a.User.isSuperadmin)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo restaurantes")
		return
	}
	if !restaurantInList(restaurants, req.RestaurantID) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "No tienes acceso a ese restaurante",
		})
		return
	}

	if _, err := s.db.ExecContext(r.Context(), portableSQL("UPDATE bo_sessions SET active_restaurant_id = ? WHERE id = ?"), req.RestaurantID, a.SessionID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando sesion")
		return
	}
	// Active restaurant changed: the cached auth (role, sections, restaurant id)
	// is stale. Drop it so the next request reloads from DB.
	if s.sessionCache != nil {
		s.sessionCache.invalidate(a.TokenSHA256)
	}
	roleSlug, err := s.getBOUserRoleForRestaurant(r.Context(), a.User.ID, req.RestaurantID, a.User.isSuperadmin)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo rol")
		return
	}
	roleImportance, err := s.roleImportance(r.Context(), roleSlug)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo importancia de rol")
		return
	}
	appVersion, err := s.getBOUserAppVersionForRestaurant(r.Context(), a.User.ID, req.RestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo version de app")
		return
	}
	sectionAccess, err := s.roleSectionsForVersion(r.Context(), roleSlug, appVersion)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo permisos de rol")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":            true,
		"activeRestaurantId": req.RestaurantID,
		"role":               roleSlug,
		"roleImportance":     roleImportance,
		"appVersion":         appVersion,
		"sectionAccess":      sectionAccess,
	})
}

func (s *Server) ensureBootstrapAdmin(ctx context.Context) error {
	email := strings.ToLower(strings.TrimSpace(os.Getenv("BOOTSTRAP_ADMIN_EMAIL")))
	password := os.Getenv("BOOTSTRAP_ADMIN_PASSWORD")
	name := strings.TrimSpace(os.Getenv("BOOTSTRAP_ADMIN_NAME"))
	if name == "" {
		name = "Admin"
	}
	if email == "" || password == "" {
		return nil
	}

	var userID int
	err := s.db.QueryRowContext(ctx, nativeSQL("SELECT id FROM bo_users WHERE email = ? LIMIT 1", "SELECT id FROM bo_users WHERE app.norm_ascii(email) = app.norm_ascii(?) LIMIT 1"), email).Scan(&userID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
		if err != nil {
			return err
		}
		id, err := sqldb.InsertID(ctx, sqlDialect, s.db, portableSQL(`
			INSERT INTO bo_users (email, name, password_hash, is_superadmin)
			VALUES (?, ?, ?, 1)
		`), "id", email, name, string(hash))
		if err != nil {
			return err
		}
		userID = int(id)
	}

	// Ensure at least restaurant #1 is assigned.
	// Best effort as in the source (bootstrap continues), but no longer
	// silent: duplicate membership is the only no-op; an FK failure (no
	// restaurant #1) or any other error is logged (repair-ignore3).
	if _, err := s.db.ExecContext(ctx, nativeSQL(`
		INSERT INTO bo_user_restaurants (user_id, restaurant_id, role)
		VALUES (?, 1, 'admin')
		ON DUPLICATE KEY UPDATE user_id = user_id
	`, `
		INSERT INTO bo_user_restaurants (user_id, restaurant_id, role)
		VALUES (?, 1, 'admin')
		ON CONFLICT (user_id, restaurant_id) DO NOTHING
	`), userID); err != nil {
		log.Printf("[bo_bootstrap] assign restaurant 1 to user %d failed: %v", userID, err)
	}

	return nil
}

func (s *Server) listUserRestaurants(ctx context.Context, userID int, isSuperadmin bool) ([]boRestaurant, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if isSuperadmin {
		rows, err = s.db.QueryContext(ctx, portableSQL("SELECT id, slug, name FROM restaurants ORDER BY name ASC, id ASC"))
	} else {
		rows, err = s.db.QueryContext(ctx, portableSQL(`
			SELECT r.id, r.slug, r.name
			FROM restaurants r
			JOIN bo_user_restaurants ur ON ur.restaurant_id = r.id
			WHERE ur.user_id = ?
			ORDER BY r.name ASC, r.id ASC
		`), userID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []boRestaurant
	for rows.Next() {
		var rr boRestaurant
		if err := rows.Scan(&rr.ID, &rr.Slug, &rr.Name); err != nil {
			return nil, err
		}
		out = append(out, rr)
	}
	return out, nil
}

func restaurantInList(list []boRestaurant, id int) bool {
	for _, r := range list {
		if r.ID == id {
			return true
		}
	}
	return false
}

func (s *Server) getBOUserRoleForRestaurant(ctx context.Context, userID, restaurantID int, isSuperadmin bool) (string, error) {
	if isSuperadmin {
		return "root", nil
	}
	var raw sql.NullString
	err := s.db.QueryRowContext(ctx, portableSQL(`
		SELECT role
		FROM bo_user_restaurants
		WHERE user_id = ? AND restaurant_id = ?
		LIMIT 1
	`), userID, restaurantID).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "admin", nil
		}
		return "", err
	}
	role := normalizeBORole(raw.String)
	if role == "" {
		role = "admin"
	}
	return role, nil
}

func newBOSessionToken() (token string, tokenSHA string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	token = base64.RawURLEncoding.EncodeToString(b[:])
	tokenSHA = sha256Hex(token)
	return token, tokenSHA, nil
}

func boSessionTTL() time.Duration {
	if minutes := positiveEnvInt("BO_SESSION_TTL_MINUTES", 7*24*60); minutes > 0 {
		return time.Duration(minutes) * time.Minute
	}
	if hours := positiveEnvInt("BO_SESSION_TTL_HOURS", 7*24); hours > 0 {
		return time.Duration(hours) * time.Hour
	}
	if days := positiveEnvInt("BO_SESSION_TTL_DAYS", 365); days > 0 {
		return time.Duration(days) * 24 * time.Hour
	}
	return 21 * time.Hour
}

func boSessionTTLForRequest(r *http.Request) time.Duration {
	if r == nil {
		return boSessionTTL()
	}
	path := strings.ToLower(strings.TrimSpace(r.URL.Path))
	if boSessionIsHighSecurityPath(path) {
		return boSessionHighSecurityTTL()
	}
	if override := strings.ToLower(strings.TrimSpace(r.Header.Get("X-BO-Page-Path"))); override != "" {
		if boSessionIsHighSecurityPath(override) {
			return boSessionHighSecurityTTL()
		}
	}
	return boSessionTTL()
}

func boSessionHighSecurityTTL() time.Duration {
	if minutes := positiveEnvInt("BO_SESSION_HIGH_SECURITY_TTL_MINUTES", 120); minutes > 0 {
		return time.Duration(minutes) * time.Minute
	}
	return 30 * time.Minute
}

func boSessionHighSecurityPathPrefixes() []string {
	raw := strings.TrimSpace(os.Getenv("BO_SESSION_HIGH_SECURITY_PATH_PREFIXES"))
	if raw == "" {
		return []string{
			"/admin/invoices",
			"/api/admin/invoices",
			"/app/facturas",
			"/app/estado-cuenta",
		}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		normalized := strings.ToLower(strings.TrimSpace(part))
		if normalized == "" {
			continue
		}
		if !strings.HasPrefix(normalized, "/") {
			normalized = "/" + normalized
		}
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return []string{
			"/admin/invoices",
			"/api/admin/invoices",
			"/app/facturas",
			"/app/estado-cuenta",
		}
	}
	return out
}

func boSessionIsHighSecurityPath(path string) bool {
	for _, prefix := range boSessionHighSecurityPathPrefixes() {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func positiveEnvInt(name string, max int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0
	}
	if max > 0 && n > max {
		return 0
	}
	return n
}

func boSessionCookieSecure(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// handleAdminErrorReport logs JS errors reported by the backoffice ErrorBoundary.
// This endpoint intentionally does NOT require a valid session — errors can occur
// before or during authentication failures. It is fire-and-forget from the client.
// Coordination id: bo_error_report_guard_v1 - being anonymous, it caps the body,
// rate-limits per IP and logs every field quoted and truncated, so a caller can
// neither flood the log nor forge log lines (CR/LF/control chars are escaped).
func (s *Server) handleAdminErrorReport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httpx.WriteError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !boErrorReportLimiter.allow(clientIP(r), boErrorReportMaxPerIP, boErrorReportWindow) {
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]bool{"success": false})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, boErrorReportMaxBody)

	var payload struct {
		Message        string `json:"message"`
		Name           string `json:"name"`
		Stack          string `json:"stack"`
		ComponentStack string `json:"componentStack"`
		Page           string `json:"page"`
		URL            string `json:"url"`
		UserAgent      string `json:"userAgent"`
		Timestamp      string `json:"timestamp"`
	}

	if err := readJSONBody(r, &payload); err != nil {
		// Still return 200 so the client doesn't retry.
		log.Printf("[handleAdminErrorReport] failed to decode body: %q", truncateRunes(err.Error(), 200))
		httpx.WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
		return
	}

	// Log the error with structured fields for server-side log aggregation.
	log.Printf("[JS_ERROR] page=%q name=%q message=%q url=%q timestamp=%q",
		truncateRunes(payload.Page, 120),
		truncateRunes(payload.Name, 120),
		truncateRunes(payload.Message, 500),
		truncateRunes(payload.URL, 300),
		truncateRunes(payload.Timestamp, 40),
	)

	// In production, forward to a log aggregator (e.g., Sentry, Datadog) here.
	// Example (requires SENTRY_DSN env var):
	//   sentry.WithScope(func(scope *sentry.Scope) {
	//       scope.SetTag("page", payload.Page)
	//       scope.SetTag("user_agent", payload.UserAgent)
	//       scope.SetExtra("component_stack", payload.ComponentStack)
	//       scope.SetExtra("js_stack", payload.Stack)
	//       sentry.CaptureMessage(payload.Message)
	//   })

	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"success": true})
}

func setBOSessionCookie(w http.ResponseWriter, r *http.Request, token string, expiresAt time.Time, ttl time.Duration) {
	if ttl <= 0 {
		ttl = boSessionTTL()
	}
	http.SetCookie(w, &http.Cookie{
		Name:     boSessionCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   boSessionCookieSecure(r),
		SameSite: http.SameSiteLaxMode,
		Expires:  expiresAt.UTC(),
		MaxAge:   int(ttl.Seconds()),
	})
}
