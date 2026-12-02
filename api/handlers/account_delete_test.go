package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ambigo-backend/api/middleware"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/ids"
)

func TestHandleDeleteAccount_Validation(t *testing.T) {
	h := &AccountDeleteHandler{}
	validID := ids.New()

	tests := []struct {
		name       string
		userID     string
		role       string
		payload    interface{}
		wantStatus int
	}{
		{
			name:       "missing confirmation word",
			userID:     validID,
			role:       "user",
			payload:    map[string]string{"confirmation": "yes"},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "empty confirmation",
			userID:     validID,
			role:       "driver",
			payload:    map[string]string{"confirmation": ""},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid json payload",
			userID:     validID,
			role:       "user",
			payload:    "not-json",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid user id",
			userID:     "not-a-uuid",
			role:       "user",
			payload:    map[string]string{"confirmation": "DELETE"},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "unsupported role",
			userID:     validID,
			role:       "hospital_receptionist",
			payload:    map[string]string{"confirmation": "DELETE"},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var body []byte
			switch v := tc.payload.(type) {
			case string:
				body = []byte(v)
			default:
				body, _ = json.Marshal(v)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v2/auth/delete-account", bytes.NewReader(body))
			ctx := context.WithValue(req.Context(), middleware.UserIDKey, tc.userID)
			ctx = context.WithValue(ctx, middleware.UserRoleKey, tc.role)
			req = req.WithContext(ctx)

			rr := httptest.NewRecorder()
			h.HandleDeleteAccount(rr, req)

			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rr.Code, tc.wantStatus, rr.Body.String())
			}
		})
	}
}

func TestHandleDeleteAccountPreflight_UnsupportedOrInvalid(t *testing.T) {
	h := &AccountDeleteHandler{}

	req := httptest.NewRequest(http.MethodPost, "/api/v2/auth/delete-account/preflight", nil)
	ctx := context.WithValue(req.Context(), middleware.UserIDKey, ids.New())
	ctx = context.WithValue(ctx, middleware.UserRoleKey, "hospital_receptionist")
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.HandleDeleteAccountPreflight(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("unsupported role preflight = %d, want %d", rr.Code, http.StatusBadRequest)
	}

	req2 := httptest.NewRequest(http.MethodPost, "/api/v2/auth/delete-account/preflight", nil)
	ctx2 := context.WithValue(req2.Context(), middleware.UserIDKey, "bad-id")
	ctx2 = context.WithValue(ctx2, middleware.UserRoleKey, "user")
	req2 = req2.WithContext(ctx2)

	rr2 := httptest.NewRecorder()
	h.HandleDeleteAccountPreflight(rr2, req2)
	if rr2.Code != http.StatusUnauthorized {
		t.Fatalf("invalid id preflight = %d, want %d", rr2.Code, http.StatusUnauthorized)
	}
}

func TestJWTAuth_RejectsRevokedDeletedUser(t *testing.T) {
	secret := "test-secret-for-delete-revocation"
	uid := ids.New()
	tok, err := auth.GenerateAccessToken(uid, "user", secret)
	if err != nil {
		t.Fatalf("GenerateAccessToken: %v", err)
	}

	okHandler := middleware.JWTAuth(secret)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Before deletion: token passes
	req1 := httptest.NewRequest(http.MethodPost, "/api/v2/user/profile", nil)
	req1.Header.Set("Authorization", "Bearer "+tok)
	rr1 := httptest.NewRecorder()
	okHandler.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("before revoke status = %d, want 200", rr1.Code)
	}

	// Simulate account deletion revocation
	time.Sleep(5 * time.Millisecond)
	middleware.RevokeUserTokens(uid)

	// After deletion: same unexpired token is rejected immediately
	req2 := httptest.NewRequest(http.MethodPost, "/api/v2/user/profile", nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	rr2 := httptest.NewRecorder()
	okHandler.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusUnauthorized {
		t.Fatalf("after revoke status = %d, want 401", rr2.Code)
	}
}
