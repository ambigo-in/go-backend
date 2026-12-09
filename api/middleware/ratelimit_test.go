package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestClientIP_UsesRightmostXForwardedFor(t *testing.T) {
	tests := []struct {
		name       string
		xff        string
		xri        string
		remoteAddr string
		want       string
	}{
		{
			name:       "ignores spoofed leftmost XFF entry",
			xff:        "1.2.3.4, 203.0.113.9",
			remoteAddr: "10.0.0.1:12345",
			want:       "203.0.113.9",
		},
		{
			name:       "handles trailing comma in XFF",
			xff:        "1.2.3.4, 198.51.100.7, ",
			remoteAddr: "10.0.0.1:12345",
			want:       "198.51.100.7",
		},
		{
			name:       "falls back to X-Real-IP when XFF empty",
			xri:        "203.0.113.42",
			remoteAddr: "10.0.0.1:12345",
			want:       "203.0.113.42",
		},
		{
			name:       "falls back to RemoteAddr host",
			remoteAddr: "[::1]:54321",
			want:       "::1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xri != "" {
				req.Header.Set("X-Real-IP", tc.xri)
			}
			if got := clientIP(req); got != tc.want {
				t.Fatalf("clientIP() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIPLimiter_SpoofedLeftmostXFFCannotBypassLimit(t *testing.T) {
	limiter := NewIPLimiter(rate.Limit(1), 1)
	handler := RateLimit(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}, limiter)

	// First request with spoofed prefix 1.1.1.1 and real rightmost IP 203.0.113.10
	req1 := httptest.NewRequest(http.MethodPost, "/api/v2/admin/login", nil)
	req1.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.10")
	rr1 := httptest.NewRecorder()
	handler(rr1, req1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rr1.Code)
	}

	// Second request rotates spoofed leftmost IP, but same proxy-appended IP is rate-limited.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v2/admin/login", nil)
	req2.Header.Set("X-Forwarded-For", "9.9.9.9, 203.0.113.10")
	rr2 := httptest.NewRecorder()
	handler(rr2, req2)
	if rr2.Code != http.StatusTooManyRequests {
		t.Fatalf("second request status = %d, want 429", rr2.Code)
	}
}

func TestEvictExcessClients_RespectsMaxEntries(t *testing.T) {
	clients := make(map[string]*clientLimiter, 10)
	now := time.Now()
	for i := 0; i < 10; i++ {
		clients[string(rune('a'+i))] = &clientLimiter{
			limiter:  rate.NewLimiter(1, 1),
			lastSeen: now,
		}
	}
	evictExcessClients(clients, 4)
	if len(clients) > 4 {
		t.Fatalf("len(clients) = %d, want <= 4", len(clients))
	}
}
