package api

import (
	"context"
	"database/sql"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/httpx"
)

const (
	boSectionReservas     = "reservas"
	boSectionMenus        = "menus"
	boSectionAjustes      = "ajustes"
	boSectionMiembros     = "miembros"
	boSectionFichaje      = "fichaje"
	boSectionHorarios     = "horarios"
	boSectionFacturas     = "facturas"
	boSectionReportes     = "reportes"
	boSectionEstadoCuenta = "estado_cuenta"
	boSectionWebsite      = "website"
	boSectionComida       = "comida"
	boSectionStock        = "stock"
	boSectionPOS          = "pos"
	boSectionEstadisticas = "estadisticas"
	boSectionPlataforma   = "plataforma"
	boSectionCampanas     = "campanas"
	boSectionAnuncios     = "anuncios"
	boSectionQR           = "qr"
	// Coordination id: bo_gift_cards_acl_v1 - mirrors the backoffice sections
	// tarjetas_regalo / lector_qr (lib/rbac.ts) so the gift-card routes get the
	// same role + app-version gate as the pages.
	boSectionTarjetasRegalo = "tarjetas_regalo"
	boSectionLectorQR       = "lector_qr"
)

var defaultRolePermissions = map[string]map[string]bool{
	"root": {
		boSectionReservas:       true,
		boSectionMenus:          true,
		boSectionAjustes:        true,
		boSectionMiembros:       true,
		boSectionFichaje:        true,
		boSectionHorarios:       true,
		boSectionFacturas:       true,
		boSectionReportes:       true,
		boSectionEstadoCuenta:   true,
		boSectionWebsite:        true,
		boSectionStock:          true,
		boSectionPOS:            true,
		boSectionEstadisticas:   true,
		boSectionPlataforma:     true,
		boSectionCampanas:       true,
		boSectionAnuncios:       true,
		boSectionQR:             true,
		boSectionComida:         true,
		boSectionTarjetasRegalo: true,
		boSectionLectorQR:       true,
	},
	"admin": {
		boSectionReservas:       true,
		boSectionMenus:          true,
		boSectionAjustes:        true,
		boSectionMiembros:       true,
		boSectionFichaje:        true,
		boSectionHorarios:       true,
		boSectionFacturas:       true,
		boSectionReportes:       true,
		boSectionEstadoCuenta:   true,
		boSectionWebsite:        true,
		boSectionStock:          true,
		boSectionPOS:            true,
		boSectionEstadisticas:   true,
		boSectionCampanas:       true,
		boSectionAnuncios:       true,
		boSectionQR:             true,
		boSectionComida:         true,
		boSectionTarjetasRegalo: true,
		boSectionLectorQR:       true,
	},
	"metre": {
		boSectionReservas:       true,
		boSectionMenus:          true,
		boSectionFichaje:        true,
		boSectionFacturas:       true,
		boSectionEstadoCuenta:   true,
		boSectionComida:         true,
		boSectionTarjetasRegalo: true,
		boSectionLectorQR:       true,
	},
	"jefe_cocina": {
		boSectionReservas: true,
		boSectionMenus:    true,
		boSectionFichaje:  true,
		boSectionHorarios: true,
		boSectionComida:   true,
	},
	"arrocero": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"pinche_cocina": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"fregaplatos": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"ayudante_cocina": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"camarero": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"responsable_sala": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"ayudante_camarero": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"runner": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
	"barista": {
		boSectionFichaje:  true,
		boSectionHorarios: true,
	},
}

var defaultRoleImportance = map[string]int{
	"root":              100,
	"admin":             90,
	"metre":             75,
	"jefe_cocina":       74,
	"responsable_sala":  65,
	"arrocero":          60,
	"camarero":          58,
	"barista":           55,
	"runner":            50,
	"ayudante_camarero": 45,
	"ayudante_cocina":   40,
	"pinche_cocina":     35,
	"fregaplatos":       30,
}

func isRoleSlugValid(slug string) bool {
	if len(slug) < 2 || len(slug) > 32 {
		return false
	}
	for _, ch := range slug {
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' {
			continue
		}
		return false
	}
	return true
}

func normalizeBORole(role string) string {
	r := strings.ToLower(strings.TrimSpace(role))
	if r == "owner" {
		return "admin"
	}
	if !isRoleSlugValid(r) {
		return ""
	}
	if _, ok := defaultRolePermissions[r]; ok {
		return r
	}
	return r
}

func normalizeBOSection(section string) string {
	switch strings.ToLower(strings.TrimSpace(section)) {
	case boSectionReservas:
		return boSectionReservas
	case boSectionMenus:
		return boSectionMenus
	case boSectionAjustes:
		return boSectionAjustes
	case boSectionMiembros:
		return boSectionMiembros
	case boSectionFichaje:
		return boSectionFichaje
	case boSectionHorarios:
		return boSectionHorarios
	case boSectionFacturas:
		return boSectionFacturas
	case boSectionReportes:
		return boSectionReportes
	case boSectionEstadoCuenta:
		return boSectionEstadoCuenta
	case boSectionWebsite:
		return boSectionWebsite
	case boSectionStock:
		return boSectionStock
	case boSectionPOS:
		return boSectionPOS
	case boSectionEstadisticas:
		return boSectionEstadisticas
	case boSectionPlataforma:
		return boSectionPlataforma
	case boSectionCampanas:
		return boSectionCampanas
	case boSectionAnuncios:
		return boSectionAnuncios
	case boSectionQR:
		return boSectionQR
	case boSectionTarjetasRegalo:
		return boSectionTarjetasRegalo
	case boSectionLectorQR:
		return boSectionLectorQR
	default:
		return ""
	}
}

func (s *Server) roleCanAccessSection(ctx context.Context, role, section string) (bool, error) {
	role = normalizeBORole(role)
	section = normalizeBOSection(section)
	if role == "" || section == "" {
		return false, nil
	}
	if section == boSectionEstadisticas {
		return role == "root" || role == "admin", nil
	}
	if section == boSectionCampanas {
		return role == "root" || role == "admin", nil
	}
	if (section == boSectionStock || section == boSectionPOS) && (role == "root" || role == "admin") {
		return true, nil
	}

	var allowed int
	err := s.db.QueryRowContext(ctx, nativeSQL(`
		SELECT is_allowed
		FROM bo_role_permissions
		WHERE role_slug = ? AND section_key = ?
		LIMIT 1
	`, `
		SELECT is_allowed
		FROM bo_role_permissions
		WHERE app.norm_ascii(role_slug) = app.norm_ascii(?) AND app.norm_ascii(section_key) = app.norm_ascii(?)
		LIMIT 1
	`), role, section).Scan(&allowed)
	if err == nil {
		return allowed != 0, nil
	}
	if err != sql.ErrNoRows {
		return false, err
	}

	perms := defaultRolePermissions[role]
	return perms != nil && perms[section], nil
}

func (s *Server) roleImportance(ctx context.Context, role string) (int, error) {
	role = normalizeBORole(role)
	if role == "" {
		return 0, nil
	}

	var importance int
	err := s.db.QueryRowContext(ctx, nativeSQL(`
		SELECT importance
		FROM bo_roles
		WHERE slug = ? AND is_active = 1
		LIMIT 1
	`, `
		SELECT importance
		FROM bo_roles
		WHERE app.norm_ascii(slug) = app.norm_ascii(?) AND is_active = 1
		LIMIT 1
	`), role).Scan(&importance)
	if err == nil {
		if importance < 0 {
			return 0, nil
		}
		if importance > 100 {
			return 100, nil
		}
		return importance, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}

	if v, ok := defaultRoleImportance[role]; ok {
		return v, nil
	}
	return 0, nil
}

func (s *Server) roleExists(ctx context.Context, role string) (bool, error) {
	role = normalizeBORole(role)
	if role == "" {
		return false, nil
	}

	var tmp int
	err := s.db.QueryRowContext(ctx, nativeSQL(`
		SELECT 1
		FROM bo_roles
		WHERE slug = ? AND is_active = 1
		LIMIT 1
	`, `
		SELECT 1
		FROM bo_roles
		WHERE app.norm_ascii(slug) = app.norm_ascii(?) AND is_active = 1
		LIMIT 1
	`), role).Scan(&tmp)
	if err == nil {
		return true, nil
	}
	if err == sql.ErrNoRows {
		_, ok := defaultRolePermissions[role]
		return ok, nil
	}
	return false, err
}

func (s *Server) roleSections(ctx context.Context, role string) ([]string, error) {
	return s.roleSectionsForVersion(ctx, role, boAppVersion01)
}

// roleSectionsForVersion returns the role's sections intersected with the
// user's app version, so v0.1 users never see v0.2-only modules regardless of
// role permissions.
func (s *Server) roleSectionsForVersion(ctx context.Context, role, appVersion string) ([]string, error) {
	role = normalizeBORole(role)
	if role == "" {
		return []string{}, nil
	}
	isAdminOperational := role == "root" || role == "admin"

	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT section_key
		FROM bo_role_permissions
		WHERE role_slug = ? AND is_allowed = 1
		ORDER BY section_key ASC
	`, `
		SELECT section_key
		FROM bo_role_permissions
		WHERE app.norm_ascii(role_slug) = app.norm_ascii(?) AND is_allowed = 1
		ORDER BY section_key ASC
	`), role)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]string, 0, 8)
	for rows.Next() {
		var section string
		if err := rows.Scan(&section); err != nil {
			return nil, err
		}
		section = normalizeBOSection(section)
		if section == "" {
			continue
		}
		out = append(out, section)
	}

	// Always include default permissions as fallback/base.
	// This ensures all standard sections are available even if DB is incomplete.
	perms := defaultRolePermissions[role]
	if len(perms) > 0 {
		seen := make(map[string]bool)
		for _, s := range out {
			seen[s] = true
		}
		for section, allowed := range perms {
			if allowed && !seen[section] {
				out = append(out, section)
			}
		}
	}
	if isAdminOperational {
		for _, required := range []string{boSectionStock, boSectionPOS} {
			seen := false
			for _, section := range out {
				if section == required {
					seen = true
					break
				}
			}
			if !seen {
				out = append(out, required)
			}
		}
	}

	sort.Strings(out)
	return sectionsForAppVersion(appVersion, out), nil
}

func (s *Server) requireBORoleImportanceAtLeast(minImportance int) func(http.Handler) http.Handler {
	if minImportance < 0 {
		minImportance = 0
	}
	if minImportance > 100 {
		minImportance = 100
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a, ok := boAuthFromContext(r.Context())
			if !ok {
				httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
				return
			}

			importance, err := s.roleImportance(r.Context(), a.Role)
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, "Error validating role importance")
				return
			}
			if importance < minImportance {
				httpx.WriteError(w, http.StatusForbidden, "Forbidden")
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// boAuthCanAccessSection reports whether a session may use a section: the role
// ACL must allow it and the user app version must unlock it. This is the single
// policy shared by the HTTP section middleware and the WebSocket handlers, so a
// section can never be reachable over one transport and not the other.
func (s *Server) boAuthCanAccessSection(ctx context.Context, a boAuth, section string) (bool, error) {
	normalized := normalizeBOSection(section)
	if normalized == "" {
		return false, nil
	}
	allowed, err := s.roleCanAccessSection(ctx, a.Role, normalized)
	if err != nil {
		return false, err
	}
	if !allowed {
		return false, nil
	}
	// A/B version gate: older users cannot reach a section their version does
	// not unlock even if their role would allow it.
	return sectionAllowedForAppVersion(normalized, a.User.AppVersion), nil
}

func (s *Server) requireBOSection(section string) func(http.Handler) http.Handler {
	return s.requireBOAnySection(section)
}

// requireBOAnySection passes when the session may use at least one of the
// sections (same role + app-version policy as requireBOSection).
func (s *Server) requireBOAnySection(sections ...string) func(http.Handler) http.Handler {
	normalized := make([]string, 0, len(sections))
	for _, section := range sections {
		normalized = append(normalized, normalizeBOSection(section))
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a, ok := boAuthFromContext(r.Context())
			if !ok {
				httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
				return
			}

			for _, section := range normalized {
				if section == "" {
					httpx.WriteError(w, http.StatusInternalServerError, "Invalid RBAC section")
					return
				}
				allowed, err := s.boAuthCanAccessSection(r.Context(), a, section)
				if err != nil {
					httpx.WriteError(w, http.StatusInternalServerError, "Error validating permissions")
					return
				}
				if allowed {
					next.ServeHTTP(w, r)
					return
				}
			}
			httpx.WriteError(w, http.StatusForbidden, "Forbidden")
		})
	}
}

// requireBOActiveRestaurantParam rejects routes whose {param} restaurant id is
// not the session's active restaurant (superadmins excepted), closing IDOR on
// endpoints that take the tenant from the path. Must wrap the endpoint itself
// (r.With(...).Get) so chi has already resolved the URL param.
// Coordination id: bo_path_restaurant_scope_v1
func (s *Server) requireBOActiveRestaurantParam(param string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			a, ok := boAuthFromContext(r.Context())
			if !ok {
				httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
				return
			}
			rid, err := strconv.Atoi(strings.TrimSpace(chi.URLParam(r, param)))
			if err != nil || rid <= 0 {
				httpx.WriteError(w, http.StatusBadRequest, "restaurantId invalido")
				return
			}
			if rid != a.ActiveRestaurantID && !a.User.isSuperadmin {
				log.Printf("[bo_path_restaurant_scope_v1] denied user=%d active=%d path_restaurant=%d path=%s", a.User.ID, a.ActiveRestaurantID, rid, r.URL.Path)
				httpx.WriteError(w, http.StatusForbidden, "Forbidden")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// requireBOPOSViewOrFichajeAdmin grants access when the user has POS view
// permission OR is a fichaje admin (roleImportance >= 90). Used by read-only
// POS revenue endpoints consumed from the fichaje admin panel, where a
// fichaje-only admin must be able to see income data without full POS access.
func (s *Server) requireBOPOSViewOrFichajeAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := boAuthFromContext(r.Context())
		if !ok {
			httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
			return
		}
		// Fichaje admins come first and skip the POS app-version capability:
		// fichaje is a 0.4 operational module, so gating this path behind the
		// POS capability (v0.2 line only, closed on 0.4) 403'd the very users
		// this endpoint exists for whenever the fichaje panel pulled POS
		// revenue data.
		importance, err := s.roleImportance(r.Context(), a.Role)
		if err == nil && importance >= 90 {
			next.ServeHTTP(w, r)
			return
		}
		// POS viewers keep the app-version capability gate: POS is a v0.2
		// module and stays closed on the restricted 0.4 line.
		if appCapabilityAllowed(boCapabilityPOS, a.User.AppVersion) {
			posAllowed, err := s.boPOSPermissionAllowed(r.Context(), a, posPermissionView)
			if err == nil && posAllowed {
				next.ServeHTTP(w, r)
				return
			}
		}
		httpx.WriteError(w, http.StatusForbidden, "Forbidden")
	})
}
