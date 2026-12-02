package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"ambigo-backend/api/middleware"
	"ambigo-backend/internal/adminstats"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/ids"
)

func TestHandleCreateStaff_Validation(t *testing.T) {
	h := &AdminHandler{}

	tests := []struct {
		name       string
		payload    map[string]interface{}
		callerRole string
		wantStatus int
	}{
		{
			name: "username too short",
			payload: map[string]interface{}{
				"username": "ab",
				"name":     "Test Admin",
				"password": "password123",
				"role":     "admin",
			},
			callerRole: "super_admin",
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "password too short",
			payload: map[string]interface{}{
				"username": "testadmin",
				"name":     "Test Admin",
				"password": "123",
				"role":     "admin",
			},
			callerRole: "super_admin",
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "invalid role",
			payload: map[string]interface{}{
				"username": "testadmin",
				"name":     "Test Admin",
				"password": "password123",
				"role":     "invented_role",
			},
			callerRole: "super_admin",
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "non-super_admin creating super_admin forbidden",
			payload: map[string]interface{}{
				"username": "testadmin",
				"name":     "Test Admin",
				"password": "password123",
				"role":     "super_admin",
			},
			callerRole: "admin",
			wantStatus: http.StatusForbidden,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, _ := json.Marshal(tt.payload)
			req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/staff/create", bytes.NewReader(b))
			ctx := context.WithValue(req.Context(), middleware.AdminRoleKey, tt.callerRole)
			ctx = context.WithValue(ctx, middleware.UserIDKey, ids.New())
			req = req.WithContext(ctx)

			rr := httptest.NewRecorder()
			h.HandleCreateStaff(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("got status %d, want %d; body: %s", rr.Code, tt.wantStatus, rr.Body.String())
			}
		})
	}
}

func TestHandleToggleStaff_Validation(t *testing.T) {
	h := &AdminHandler{}
	callerID := ids.New()

	// Cannot toggle self
	payload := map[string]interface{}{
		"id": callerID,
	}
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/staff/toggle", bytes.NewReader(b))
	ctx := context.WithValue(req.Context(), middleware.UserIDKey, callerID)
	ctx = context.WithValue(ctx, middleware.AdminRoleKey, "super_admin")
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.HandleToggleStaff(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400 when toggling self, got %d", rr.Code)
	}

	// Invalid ID
	payloadInvalid := map[string]interface{}{
		"id": "not-a-uuid",
	}
	bInv, _ := json.Marshal(payloadInvalid)
	reqInv := httptest.NewRequest(http.MethodPost, "/api/v2/admin/staff/toggle", bytes.NewReader(bInv))
	ctxInv := context.WithValue(reqInv.Context(), middleware.UserIDKey, callerID)
	reqInv = reqInv.WithContext(ctxInv)

	rrInv := httptest.NewRecorder()
	h.HandleToggleStaff(rrInv, reqInv)

	if rrInv.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for invalid ID, got %d", rrInv.Code)
	}
}

func TestHandleDeleteStaff_Validation(t *testing.T) {
	h := &AdminHandler{}
	callerID := ids.New()

	// Cannot delete self
	payload := map[string]interface{}{
		"id": callerID,
	}
	b, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/staff/delete", bytes.NewReader(b))
	ctx := context.WithValue(req.Context(), middleware.UserIDKey, callerID)
	ctx = context.WithValue(ctx, middleware.AdminRoleKey, "super_admin")
	req = req.WithContext(ctx)

	rr := httptest.NewRecorder()
	h.HandleDeleteStaff(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400 when deleting self, got %d", rr.Code)
	}
}

func TestHandleAdminRegister_Validation(t *testing.T) {
	h := &AdminHandler{}

	tests := []struct {
		name       string
		payload    map[string]interface{}
		wantStatus int
	}{
		{
			name: "missing name",
			payload: map[string]interface{}{
				"username": "testadmin",
				"password": "password123",
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "username too short",
			payload: map[string]interface{}{
				"name":     "Test Admin",
				"username": "ab",
				"password": "password123",
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "password too short",
			payload: map[string]interface{}{
				"name":     "Test Admin",
				"username": "testadmin",
				"password": "123",
			},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, _ := json.Marshal(tt.payload)
			req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/register", bytes.NewReader(b))
			rr := httptest.NewRecorder()
			h.HandleAdminRegister(rr, req)

			if rr.Code != tt.wantStatus {
				t.Errorf("got status %d, want %d; body: %s", rr.Code, tt.wantStatus, rr.Body.String())
			}
		})
	}
}

func TestHandleAdminMe_Unauthorized(t *testing.T) {
	h := &AdminHandler{}

	req := httptest.NewRequest(http.MethodGet, "/api/v2/admin/me", nil)
	rr := httptest.NewRecorder()
	h.HandleAdminMe(rr, req)

	if rr.Code != http.StatusUnauthorized {
		t.Errorf("expected 401 Unauthorized without admin ID context, got %d", rr.Code)
	}
}

func TestHandleListRides_InvalidUpdatedSince(t *testing.T) {
	h := &AdminHandler{}

	body := []byte(`{"updated_since":"not-a-timestamp"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/rides/list", bytes.NewReader(body))
	rr := httptest.NewRecorder()
	h.HandleListRides(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for malformed updated_since, got %d", rr.Code)
	}
}

func TestHandleGetRegionPricesAll_Validation(t *testing.T) {
	h := &RegionHandler{}

	req := httptest.NewRequest(http.MethodGet, "/api/v2/admin/regions/prices/all", nil)
	rr := httptest.NewRecorder()
	h.HandleGetRegionPricesAll(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("expected 400 when region_id is missing, got %d", rr.Code)
	}
}

type fakeStatsReader struct {
	snapCalls      atomic.Int32
	analyticsCalls atomic.Int32
}

func (f *fakeStatsReader) Snapshot(_ context.Context, _ time.Time) (*adminstats.Snapshot, error) {
	f.snapCalls.Add(1)
	return &adminstats.Snapshot{}, nil
}

func (f *fakeStatsReader) Analytics(_ context.Context, days int, _ time.Time) (*adminstats.Analytics, error) {
	f.analyticsCalls.Add(1)
	return &adminstats.Analytics{Days: days}, nil
}

func TestAdminStatsHandler_CacheAndEventBusInvalidation(t *testing.T) {
	fake := &fakeStatsReader{}
	bus := eventbus.NewInMemoryBus()
	h := &AdminStatsHandler{Store: fake}
	h.SubscribeTo(bus)

	// Two immediate requests should hit the store only once (served from Go RAM cache on 2nd).
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/dashboard/stats", bytes.NewReader([]byte(`{"range":"14d"}`)))
		rr := httptest.NewRecorder()
		h.HandleDashboardStats(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d failed with status %d", i, rr.Code)
		}
	}
	if fake.snapCalls.Load() != 1 || fake.analyticsCalls.Load() != 1 {
		t.Fatalf("expected cached stats (1,1), got snap=%d analytics=%d", fake.snapCalls.Load(), fake.analyticsCalls.Load())
	}

	// Emitting ride:completed invalidates both caches.
	_ = bus.PublishEvent(eventbus.ChannelRideCompleted, eventbus.RideCompletedPayload{RideID: "r-1"})
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		h.cacheMu.RLock()
		cleared := h.cachedSnapshot == nil && h.analyticsCache == nil
		h.cacheMu.RUnlock()
		if cleared {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v2/admin/dashboard/stats", bytes.NewReader([]byte(`{"range":"14d"}`)))
	rr := httptest.NewRecorder()
	h.HandleDashboardStats(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("post-invalidation request failed: %d", rr.Code)
	}
	if fake.snapCalls.Load() != 2 || fake.analyticsCalls.Load() != 2 {
		t.Fatalf("expected cache invalidation after ride:completed (2,2), got snap=%d analytics=%d", fake.snapCalls.Load(), fake.analyticsCalls.Load())
	}
}
