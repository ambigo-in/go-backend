package handlers

import (
	"context"
	"encoding/json"
	"math"
	"net/http"

	"ambigo-backend/api/middleware"
	"ambigo-backend/api/response"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/websocket"
)

// ActiveOfferLister lists currently valid pending offers for a driver.
type ActiveOfferLister interface {
	ListActiveOffersForDriver(ctx context.Context, driverID string) ([]json.RawMessage, error)
}

// RealtimePublisher mirrors direct handler pushes onto Centrifuge channels.
type RealtimePublisher interface {
	PublishToDriver(driverID, msgType string, payload any)
	PublishToUser(userID, msgType string, payload any)
	PublishToRide(rideID, msgType string, payload any)
	PublishToHospital(hospitalID, msgType string, payload any)
	PublishToAdmin(channelSuffix, msgType string, payload any)
}

// DriverRealtimeHandler serves REST endpoints paired with Centrifuge realtime
// transport (availability transitions and active-offer hydration after wake/reconnect).
type DriverRealtimeHandler struct {
	LocStore   *location.MemoryStore
	WSManager  *websocket.Manager
	OfferStore ActiveOfferLister
}

// HandleDriverStatus transitions a driver explicitly between ONLINE and OFFLINE.
// POST /api/v2/driver/status
func (h *DriverRealtimeHandler) HandleDriverStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	driverID, _ := r.Context().Value(middleware.UserIDKey).(string)
	role, _ := r.Context().Value(middleware.UserRoleKey).(string)
	if driverID == "" {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		Online bool    `json:"online"`
		Lat    float64 `json:"lat"`
		Lng    float64 `json:"lng"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	if !req.Online {
		if h.LocStore != nil {
			if err := h.LocStore.RemoveDriver(driverID); err != nil {
				logger.Log.Warn().Err(err).Str("driver_id", driverID).Msg("RemoveDriver failed on offline status")
			}
		}
		response.Success(w, http.StatusOK, map[string]interface{}{
			"online": false,
			"status": "OFFLINE",
		})
		return
	}

	if h.LocStore != nil && !h.LocStore.TouchDriver(driverID) {
		if !validLatLng(req.Lat, req.Lng) || (req.Lat == 0 && req.Lng == 0) {
			response.Error(w, "Valid lat and lng required to go online", http.StatusBadRequest)
			return
		}
	}
	if validLatLng(req.Lat, req.Lng) && (req.Lat != 0 || req.Lng != 0) && h.WSManager != nil {
		h.WSManager.ProcessDriverLocation(driverID, role, "", req.Lat, req.Lng)
	}

	response.Success(w, http.StatusOK, map[string]interface{}{
		"online": true,
		"status": "ONLINE",
	})
}

// HandleActiveOffers returns any unexpired PENDING offers whose rides are still SEARCHING.
// POST /api/v2/driver/offers/active
func (h *DriverRealtimeHandler) HandleActiveOffers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		response.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	driverID, _ := r.Context().Value(middleware.UserIDKey).(string)
	if driverID == "" {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if h.OfferStore == nil {
		response.Success(w, http.StatusOK, map[string]interface{}{"offers": []json.RawMessage{}})
		return
	}

	offers, err := h.OfferStore.ListActiveOffersForDriver(r.Context(), driverID)
	if err != nil {
		logger.Log.Error().Err(err).Str("driver_id", driverID).Msg("Failed to list active offers")
		response.Error(w, "Failed to load active offers", http.StatusInternalServerError)
		return
	}
	if offers == nil {
		offers = []json.RawMessage{}
	}
	response.Success(w, http.StatusOK, map[string]interface{}{
		"offers": offers,
	})
}

func validLatLng(lat, lng float64) bool {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lng) || math.IsInf(lng, 0) {
		return false
	}
	return lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180
}
