package handlers

import (
	"context"
	"net/http"
	"strings"

	"github.com/fernandoamerico/dimy/db"
	"github.com/golang-jwt/jwt/v5"
)

// apiKeyUser is the user_id injected for requests authenticated with an API key.
const apiKeyUser = "api_key"

// authenticate resolves who is calling: an active API key (Bearer) or a panel
// session cookie whose user still exists. It is the only place that does so.
func authenticate(r *http.Request) (userID, role string, ok bool) {
	if token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); found {
		var active bool
		err := db.Instance.QueryRow("SELECT active, role FROM api_keys WHERE key = $1", token).Scan(&active, &role)
		if err == nil && active {
			return apiKeyUser, role, true
		}
	}

	cookie, err := r.Cookie("dimy_session")
	if err != nil || cookie.Value == "" {
		return "", "", false
	}
	claims := &Claims{}
	token, err := jwt.ParseWithClaims(cookie.Value, claims, func(*jwt.Token) (interface{}, error) {
		return jwtSecret(), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired())
	if err != nil || !token.Valid {
		return "", "", false
	}
	if err := db.Instance.QueryRow("SELECT role FROM users WHERE id = $1", claims.UserID).Scan(&role); err != nil {
		return "", "", false
	}
	return claims.UserID, role, true
}

// RequireAuth checks for a valid dimy_session cookie or Bearer API key.
func RequireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, role, ok := authenticate(r)
		if !ok {
			http.Error(w, "Sessão inválida ou expirada", http.StatusUnauthorized)
			return
		}
		ctx := context.WithValue(r.Context(), "user_id", userID)
		ctx = context.WithValue(ctx, "user_role", role)
		next.ServeHTTP(w, r.WithContext(ctx))
	}
}

// IsAuthenticated reports whether the request carries a valid key or session.
func IsAuthenticated(r *http.Request) bool {
	_, _, ok := authenticate(r)
	return ok
}

// GetUserRole returns the caller's role, or "" for anonymous requests.
func GetUserRole(r *http.Request) string {
	_, role, _ := authenticate(r)
	return role
}

// RequireRole enforces that the user has one of the specified roles.
// It expects RequireAuth to have already populated "user_role" in the context.
// The 'admin' role is always granted access.
func RequireRole(allowedRoles ...string) func(http.HandlerFunc) http.HandlerFunc {
	return func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			userRole, ok := r.Context().Value("user_role").(string)
			if !ok || userRole == "" {
				http.Error(w, "Não autorizado: Cargo não encontrado", http.StatusUnauthorized)
				return
			}

			// Admin has access to everything
			if userRole == "admin" {
				next.ServeHTTP(w, r)
				return
			}

			for _, role := range allowedRoles {
				if userRole == role {
					next.ServeHTTP(w, r)
					return
				}
			}

			http.Error(w, "Acesso negado: Cargo insuficiente", http.StatusForbidden)
		}
	}
}
