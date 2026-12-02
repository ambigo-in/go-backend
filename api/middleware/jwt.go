package middleware

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"ambigo-backend/api/response"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/logger"
	"github.com/golang-jwt/jwt/v5"
)

const revokedUserTTL = 24 * time.Hour

var revokedUsers sync.Map // map[userID string]time.Time (deletion timestamp)

// RevokeUserTokens marks all existing JWTs for userID as revoked immediately.
// Used on permanent account deletion so unexpired access tokens (15m-24h) cannot be replayed.
func RevokeUserTokens(userID string) {
	if userID == "" {
		return
	}
	now := time.Now()
	revokedUsers.Store(userID, now)
	// Lazy opportunistic cleanup for stale entries
	revokedUsers.Range(func(k, v any) bool {
		if ts, ok := v.(time.Time); ok && now.Sub(ts) > revokedUserTTL {
			revokedUsers.Delete(k)
		}
		return true
	})
}

// IsUserTokenRevoked checks whether a token issued at issuedAt belongs to a deleted account.
func IsUserTokenRevoked(userID string, issuedAt time.Time) bool {
	if userID == "" {
		return false
	}
	v, ok := revokedUsers.Load(userID)
	if !ok {
		return false
	}
	revokedAt, ok := v.(time.Time)
	if !ok {
		return false
	}
	if time.Since(revokedAt) > revokedUserTTL {
		revokedUsers.Delete(userID)
		return false
	}
	if issuedAt.IsZero() {
		return true
	}
	return !issuedAt.After(revokedAt)
}

// APIKeyAuth creates a middleware that validates the X-API-Key header or api_key query parameter.
func APIKeyAuth(expectedKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("X-API-Key")
			if key == "" {
				key = r.URL.Query().Get("api_key")
			}
			if key == "" || key != expectedKey {
				response.Error(w, "Forbidden: invalid API key", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

type contextKey string

const (
	UserIDKey      contextKey = "userID"
	UserRoleKey    contextKey = "userRole"
	AdminRoleKey   contextKey = "adminRole"
	HospitalIDKey  contextKey = "hospitalID"
)

// JWTAuth creates a middleware that validates a Bearer token
// Optional audience/issuer are passed for token validation.
func JWTAuth(secret string, jwtOpts ...jwt.ParserOption) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authHeader := r.Header.Get("Authorization")
			if authHeader == "" {
				response.Error(w, "Missing Authorization Header", http.StatusUnauthorized)
				return
			}

			// Expect "Bearer <token>"
			parts := strings.Split(authHeader, " ")
			if len(parts) != 2 || parts[0] != "Bearer" {
				response.Error(w, "Invalid Authorization Header format", http.StatusUnauthorized)
				return
			}

			tokenString := parts[1]
			claims, err := auth.ValidateToken(tokenString, secret, jwtOpts...)
			if err != nil {
				response.Error(w, "Invalid or expired token", http.StatusUnauthorized)
				return
			}

			var issuedAt time.Time
			if claims.IssuedAt != nil {
				issuedAt = claims.IssuedAt.Time
			}
			if IsUserTokenRevoked(claims.ID, issuedAt) {
				response.Error(w, "Account has been deleted", http.StatusUnauthorized)
				return
			}

			// Add the extracted ID and Role to the request context
			ctx := context.WithValue(r.Context(), UserIDKey, claims.ID)
			ctx = context.WithValue(ctx, UserRoleKey, claims.Role)
			ctx = context.WithValue(ctx, AdminRoleKey, claims.AdminRole)
			ctx = context.WithValue(ctx, HospitalIDKey, claims.HospitalID)
			
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// RequireAdminPermission is a middleware that checks the admin's stored DB role.
// If adminRole is empty (backward compat with existing tokens), all admins are allowed.
// Otherwise, the admin's stored role must be in the allowedRoles list.
func RequireAdminPermission(allowedRoles []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adminRole, ok := r.Context().Value(AdminRoleKey).(string)
		if !ok {
			response.Error(w, "Forbidden: admin role not found", http.StatusForbidden)
			return
		}
		// Backward compat: empty role = full access (existing tokens)
		if adminRole != "" {
			allowed := false
			for _, ar := range allowedRoles {
				if ar == adminRole {
					allowed = true
					break
				}
			}
			if !allowed {
				response.Error(w, "Forbidden: insufficient admin permissions", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAnyRole is a middleware that ensures the JWT role is in the allowed list
func RequireAnyRole(allowedRoles []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role, ok := r.Context().Value(UserRoleKey).(string)
		if !ok {
			logger.Log.Warn().Str("path", r.URL.Path).Strs("allowed_roles", allowedRoles).Msg("Forbidden: missing JWT role")
			response.Error(w, "Forbidden: insufficient permissions", http.StatusForbidden)
			return
		}
		for _, ar := range allowedRoles {
			if ar == role {
				next.ServeHTTP(w, r)
				return
			}
		}
		logger.Log.Warn().Str("path", r.URL.Path).Str("jwt_role", role).Strs("allowed_roles", allowedRoles).Msg("Forbidden: JWT role not allowed")
		response.Error(w, "Forbidden: insufficient permissions", http.StatusForbidden)
	})
}

// RequireRole is a middleware that ensures the JWT role matches the required role
func RequireRole(requiredRole string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		role, ok := r.Context().Value(UserRoleKey).(string)
		if !ok || role != requiredRole {
			logger.Log.Warn().Str("path", r.URL.Path).Str("jwt_role", role).Str("required_role", requiredRole).Msg("Forbidden: JWT role mismatch")
			response.Error(w, "Forbidden: insufficient permissions", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
