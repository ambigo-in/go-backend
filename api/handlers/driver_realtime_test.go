package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"ambigo-backend/api/middleware"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/websocket"
)

type fakeOfferLister struct {
	offers []json.RawMessage
}

func (f *fakeOfferLister) ListActiveOffersForDriver(_ context.Context, _ string) ([]json.RawMessage, error) {
	return f.offers, nil
}

func TestDriverRealtimeHandler_StatusAndOffers(t *testing.T) {
	locStore := location.NewMemoryStore()
	wsMgr := websocket.NewManager(locStore, nil, nil)
	h := &DriverRealtimeHandler{
		LocStore:  locStore,
		WSManager: wsMgr,
		OfferStore: &fakeOfferLister{
			offers: []json.RawMessage{json.RawMessage(`{"ride_id":"r1","offer_expires_in":22}`)},
		},
	}

	withDriver := func(r *http.Request) *http.Request {
		ctx := context.WithValue(r.Context(), middleware.UserIDKey, "drv-1")
		ctx = context.WithValue(ctx, middleware.UserRoleKey, "driver")
		return r.WithContext(ctx)
	}

	// Missing coordinates when not yet in LocStore -> 400
	reqBad := withDriver(httptest.NewRequest(http.MethodPost, "/api/v2/driver/status", bytes.NewBufferString(`{"online":true}`)))
	recBad := httptest.NewRecorder()
	h.HandleDriverStatus(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when coords missing for cold online, got %d", recBad.Code)
	}

	// Valid online status seeds LocationStore
	reqOn := withDriver(httptest.NewRequest(http.MethodPost, "/api/v2/driver/status", bytes.NewBufferString(`{"online":true,"lat":12.97,"lng":77.59}`)))
	recOn := httptest.NewRecorder()
	h.HandleDriverStatus(recOn, reqOn)
	if recOn.Code != http.StatusOK {
		t.Fatalf("expected 200 on online status, got %d (%s)", recOn.Code, recOn.Body.String())
	}
	if !locStore.TouchDriver("drv-1") {
		t.Fatalf("expected drv-1 to be present in locStore after going online")
	}

	// Offline removes driver immediately
	reqOff := withDriver(httptest.NewRequest(http.MethodPost, "/api/v2/driver/status", bytes.NewBufferString(`{"online":false}`)))
	recOff := httptest.NewRecorder()
	h.HandleDriverStatus(recOff, reqOff)
	if recOff.Code != http.StatusOK {
		t.Fatalf("expected 200 on offline status, got %d", recOff.Code)
	}
	if locStore.TouchDriver("drv-1") {
		t.Fatalf("expected drv-1 removed from locStore after going offline")
	}

	// Active offers list returns persisted offer payload
	reqOffers := withDriver(httptest.NewRequest(http.MethodPost, "/api/v2/driver/offers/active", nil))
	recOffers := httptest.NewRecorder()
	h.HandleActiveOffers(recOffers, reqOffers)
	if recOffers.Code != http.StatusOK {
		t.Fatalf("expected 200 on active offers, got %d", recOffers.Code)
	}
	if !bytes.Contains(recOffers.Body.Bytes(), []byte(`"ride_id":"r1"`)) {
		t.Fatalf("expected offer payload in response, got %s", recOffers.Body.String())
	}
}
