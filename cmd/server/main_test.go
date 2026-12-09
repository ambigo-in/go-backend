package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ambigo-backend/api/middleware"
	"golang.org/x/time/rate"
)

func TestOuterGate_RateLimitsBypassedRoutesAndEnforcesAPIKeyElsewhere(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /api/v2/rides/request", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	limiter := middleware.NewIPLimiter(rate.Limit(1), 1)
	apiKeyAuth := middleware.APIKeyAuth("secret-key")
	handler := middleware.RateLimitMiddleware(limiter, newOuterGate(mux, apiKeyAuth))

	// First /api/v1/health request succeeds without API key.
	r1 := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	r1.RemoteAddr = "203.0.113.10:1234"
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, r1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("first health status = %d, want 200", rr1.Code)
	}

	// Immediate second /api/v1/health request from same IP must hit rate limit (429).
	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	r2.RemoteAddr = "203.0.113.10:1235"
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, r2)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("second health status = %d, want 429", rr2.Code)
	}

	// Protected route from fresh IP without API key must still return 403.
	r3 := httptest.NewRequest(http.MethodPost, "/api/v2/rides/request", nil)
	r3.RemoteAddr = "203.0.113.11:1234"
	rr3 := httptest.NewRecorder()
	handler.ServeHTTP(rr3, r3)
	if rr3.Code != http.StatusForbidden {
		t.Fatalf("unauthenticated route status = %d, want 403", rr3.Code)
	}
}

func TestHealthHandler_CachesAndCoalescesDBPings(t *testing.T) {
	var pings atomic.Int32
	pingErr := atomic.Bool{}

	h := newHealthHandler(func(ctx context.Context) error {
		pings.Add(1)
		time.Sleep(20 * time.Millisecond)
		if pingErr.Load() {
			return errors.New("db down")
		}
		return nil
	}, nil, true)

	// Fire 20 concurrent requests -> should coalesce into 1 DB ping.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Errorf("health status = %d, want 200", rr.Code)
			}
			var body map[string]interface{}
			if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
				t.Errorf("invalid json: %v", err)
			}
			if body["status"] != "ok" {
				t.Errorf("status = %v, want ok", body["status"])
			}
		}()
	}
	wg.Wait()

	if got := pings.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced DB ping, got %d", got)
	}
}
