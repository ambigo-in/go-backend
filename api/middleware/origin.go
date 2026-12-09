package middleware

import (
	"context"
	"crypto/subtle"
	"net/http"

	"ambigo-backend/api/response"
	"ambigo-backend/internal/logger"
)

const originVerifiedKey contextKey = "originVerified"

// IsOriginVerified reports whether the request carried a valid X-Origin-Secret
// injected by the trusted edge proxy (e.g., Cloudflare).
func IsOriginVerified(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(originVerifiedKey).(bool)
	return v
}

// OriginSecret checks the X-Origin-Secret header injected by Cloudflare.
//
// Rollout behavior:
//   - secret == "" && !enforce: no-op pass-through (pre-Cloudflare setup).
//   - enforce == false: verifies header if present to unlock trusted CF-Connecting-IP,
//     logs missing/invalid requests when secret is configured, and passes them through
//     so un-migrated mobile/web clients on *.run.app keep working.
//   - enforce == true: fails closed and rejects missing/invalid X-Origin-Secret (or
//     empty secret) with 403 Forbidden.
func OriginSecret(secret string, enforce bool) func(http.Handler) http.Handler {
	expected := []byte(secret)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(expected) == 0 && !enforce {
				next.ServeHTTP(w, r)
				return
			}

			provided := r.Header.Get("X-Origin-Secret")
			if len(expected) > 0 && subtle.ConstantTimeCompare([]byte(provided), expected) == 1 {
				ctx := context.WithValue(r.Context(), originVerifiedKey, true)
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}

			log := logger.Ctx(r.Context())
			if enforce {
				log.Warn().
					Str("method", r.Method).
					Str("path", r.URL.Path).
					Str("host", r.Host).
					Str("client_ip", clientIP(r)).
					Msg("Blocked direct request without valid X-Origin-Secret")
				response.Error(w, "Forbidden", http.StatusForbidden)
				return
			}

			log.Info().
				Str("method", r.Method).
				Str("path", r.URL.Path).
				Str("host", r.Host).
				Str("user_agent", r.UserAgent()).
				Msg("Direct request without valid X-Origin-Secret (enforcement disabled)")
			next.ServeHTTP(w, r)
		})
	}
}
