package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRequireAdminPermission_RejectsEmptyRole(t *testing.T) {
	nextCalled := false
	h := RequireAdminPermission([]string{"super_admin", "admin", ""}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	}))

	// Empty admin_role must be rejected even if "" was accidentally passed in allowedRoles.
	req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/staff/create", nil)
	req = req.WithContext(context.WithValue(req.Context(), AdminRoleKey, ""))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden || nextCalled {
		t.Fatalf("empty admin_role: got status=%d nextCalled=%v, want 403 and false", rr.Code, nextCalled)
	}

	// Explicit "super_admin" must pass.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v2/admin/staff/create", nil)
	req2 = req2.WithContext(context.WithValue(req2.Context(), AdminRoleKey, "super_admin"))
	rr2 := httptest.NewRecorder()
	h.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK || !nextCalled {
		t.Fatalf("super_admin: got status=%d nextCalled=%v, want 200 and true", rr2.Code, nextCalled)
	}
}
