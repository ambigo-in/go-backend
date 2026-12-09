package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestOriginSecret_GraceAndEnforceModes(t *testing.T) {
	const secret = "super-secret-origin-token"

	t.Run("unconfigured secret and enforce=false is a no-op", func(t *testing.T) {
		var gotIP string
		var gotVerified bool
		h := OriginSecret("", false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotVerified = IsOriginVerified(r.Context())
			gotIP = clientIP(r)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v2/rides/current", nil)
		req.Header.Set("CF-Connecting-IP", "198.51.100.99")
		req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.10")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rr.Code)
		}
		if gotVerified {
			t.Fatalf("expected IsOriginVerified=false when no secret configured")
		}
		if gotIP != "203.0.113.10" {
			t.Fatalf("clientIP = %q, want rightmost XFF 203.0.113.10 (spoofed CF-Connecting-IP must be ignored)", gotIP)
		}
	})

	t.Run("enforce=false allows missing header without trusting CF-Connecting-IP", func(t *testing.T) {
		var gotIP string
		var gotVerified bool
		h := OriginSecret(secret, false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotVerified = IsOriginVerified(r.Context())
			gotIP = clientIP(r)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v2/rides/current", nil)
		req.Header.Set("CF-Connecting-IP", "198.51.100.99")
		req.Header.Set("X-Forwarded-For", "203.0.113.55")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 during rollout grace mode", rr.Code)
		}
		if gotVerified {
			t.Fatalf("expected IsOriginVerified=false without X-Origin-Secret")
		}
		if gotIP != "203.0.113.55" {
			t.Fatalf("clientIP = %q, want 203.0.113.55", gotIP)
		}
	})

	t.Run("enforce=false accepts matching header and trusts CF-Connecting-IP", func(t *testing.T) {
		var gotIP string
		var gotVerified bool
		h := OriginSecret(secret, false)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotVerified = IsOriginVerified(r.Context())
			gotIP = clientIP(r)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodGet, "/api/v2/rides/current", nil)
		req.Header.Set("X-Origin-Secret", secret)
		req.Header.Set("CF-Connecting-IP", "198.51.100.77")
		req.Header.Set("X-Forwarded-For", "198.51.100.77, 172.70.0.1")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)

		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rr.Code)
		}
		if !gotVerified {
			t.Fatalf("expected IsOriginVerified=true")
		}
		if gotIP != "198.51.100.77" {
			t.Fatalf("clientIP = %q, want CF-Connecting-IP 198.51.100.77", gotIP)
		}
	})

	t.Run("enforce=true blocks missing or wrong secret with 403 and fails closed when secret empty", func(t *testing.T) {
		h := OriginSecret(secret, true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		for _, headerVal := range []string{"", "wrong-secret"} {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
			if headerVal != "" {
				req.Header.Set("X-Origin-Secret", headerVal)
			}
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusForbidden {
				t.Fatalf("header=%q status=%d, want 403", headerVal, rr.Code)
			}
		}

		// Valid secret succeeds when enforce=true.
		reqOK := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		reqOK.Header.Set("X-Origin-Secret", secret)
		rrOK := httptest.NewRecorder()
		h.ServeHTTP(rrOK, reqOK)
		if rrOK.Code != http.StatusOK {
			t.Fatalf("valid secret status=%d, want 200", rrOK.Code)
		}

		// Empty expected secret + enforce=true must fail closed with 403.
		hEmpty := OriginSecret("", true)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		reqEmpty := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		rrEmpty := httptest.NewRecorder()
		hEmpty.ServeHTTP(rrEmpty, reqEmpty)
		if rrEmpty.Code != http.StatusForbidden {
			t.Fatalf("empty expected secret + enforce=true status=%d, want 403", rrEmpty.Code)
		}
	})
}
