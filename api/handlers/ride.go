package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"strconv"
	"time"

	"ambigo-backend/api/middleware"
	"ambigo-backend/api/response"
	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/dispatch"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/ids"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/payment"
	"ambigo-backend/internal/pricing"
	"ambigo-backend/internal/referral"
	"ambigo-backend/internal/requestid"
	"ambigo-backend/internal/ride"
	"ambigo-backend/internal/websocket"

	"github.com/jackc/pgx/v5"
)

type RideHandler struct {
	Dispatcher      *dispatch.Dispatcher
	EventBus        *eventbus.InMemoryBus
	Realtime        RealtimePublisher
	PaymentStore    *payment.Store
	RazorpayService *payment.RazorpayService
	AuthStore       *auth.Store
	AdminStore      *admin.Store
	RouteClient     *dispatch.RouteClient
	PricingEngine   *pricing.Engine
	WalletStore     *payment.WalletStore
	ReferralService *referral.Service
	RegionStore     *pricing.RegionStore
	SettingsStore   *pricing.SettingsStore
}

func NewRideHandler(dispatcher *dispatch.Dispatcher, eventBus *eventbus.InMemoryBus, paymentStore *payment.Store, rzp *payment.RazorpayService, authStore *auth.Store, adminStore *admin.Store, routeClient *dispatch.RouteClient, walletStore *payment.WalletStore, referralService *referral.Service, regionStore *pricing.RegionStore, settingsStore *pricing.SettingsStore) *RideHandler {
	return &RideHandler{
		Dispatcher:      dispatcher,
		EventBus:        eventBus,
		PaymentStore:    paymentStore,
		RazorpayService: rzp,
		AuthStore:       authStore,
		AdminStore:      adminStore,
		RouteClient:     routeClient,
		PricingEngine:   pricing.NewEngine(),
		WalletStore:     walletStore,
		ReferralService: referralService,
		RegionStore:     regionStore,
		SettingsStore:   settingsStore,
	}
}

// surcharges resolves the admin-configured SOS/night multipliers for one fare
// computation. Falls back to the built-in defaults (1.5x / 1.2x) when the
// settings store is unavailable — fare computation must never block on it.
func (h *RideHandler) surcharges(ctx context.Context) (emgMult, nightMult float64) {
	if h.SettingsStore == nil {
		return 1.5, 1.2
	}
	return h.SettingsStore.Get(ctx).Multipliers()
}

// computeFareForType calculates the locked pricing breakdown for one ambulance
// type at the booking's creation timestamp and pickup location.
func (h *RideHandler) computeFareForType(
	ctx context.Context,
	pickupLat, pickupLng, distanceKm float64,
	isEmergency bool,
	at time.Time,
	emgMult, nightMult float64,
	ambType *admin.AmbulanceType,
) (*string, *ride.Fare) {
	effBase, pricingTiers, effShare, regionID := h.effectivePrice(ctx, pickupLat, pickupLng, ambType)
	base := h.PricingEngine.CalculateBaseAndDistanceFare(distanceKm, effBase, pricingTiers)
	emergency := h.PricingEngine.CalculateEmergencySurcharge(base, isEmergency, emgMult)
	night := h.PricingEngine.CalculateNightSurcharge(base, at, nightMult)
	totalAmount := payment.RoundRupees(base + emergency + night)
	driverShareTotal := payment.RoundRupees(totalAmount * effShare / 100.0)

	return regionID, &ride.Fare{
		BaseFare:           effBase,
		DistanceFare:       base - effBase,
		EmergencySurcharge: emergency,
		NightSurcharge:     night,
		Total:              totalAmount,
		DriverShare:        driverShareTotal,
		Currency:           "INR",
	}
}

// isBookingEmergency reports whether the ride was booked as an SOS/emergency.
// In-flight stopped-vehicle safety escalations set EmergencyPriority=10 with
// EmergencyType="stopped_vehicle" for ops alerting only and must never add an
// emergency surcharge to the passenger's fare.
func isBookingEmergency(r *ride.Ride) bool {
	if r == nil || r.EmergencyPriority <= 0 {
		return false
	}
	if r.EmergencyType != nil && *r.EmergencyType == "stopped_vehicle" {
		return false
	}
	return true
}

// effectivePrice resolves V2 H3 region override for a pickup, falling back to global.
func (h *RideHandler) effectivePrice(ctx context.Context, lat, lng float64, ambType *admin.AmbulanceType) (base float64, tiers []pricing.PricingTier, share float64, regionID *string) {
	base, share = ambType.BaseFare, ambType.DriverShare
	tiers = make([]pricing.PricingTier, len(ambType.PricingTier))
	for i, t := range ambType.PricingTier {
		tiers[i] = pricing.PricingTier{ThresholdDistance: t.ThresholdDistance, CostPerKm: t.CostPerKm}
	}
	if h.RegionStore == nil {
		return base, tiers, share, nil
	}
	resolved, err := h.RegionStore.ResolvePriceForPickup(ctx, lat, lng, ambType.ID, ambType.BaseFare, tiers, ambType.DriverShare, ambType.ListingThreshold, ambType.HelperIncluded, ambType.OTPRequired)
	if err != nil || resolved == nil || !resolved.IsOverride {
		logger.Log.Debug().Err(err).Float64("lat", lat).Float64("lng", lng).Str("amb_type", ambType.ID).Msg("Region fallback to global")
		return base, tiers, share, nil
	}
	logger.Log.Debug().Str("region_id", *resolved.RegionID).Float64("lat", lat).Float64("lng", lng).Msg("Region override applied")
	return resolved.BaseFare, resolved.Tiers, resolved.DriverShare, resolved.RegionID
}

// rideNeedsOTP resolves the region-aware OTP requirement for a ride:
// saved-region price -> parent state price -> pickup resolve -> global type.
// Defaults to true (secure) when the type can't be determined.
func (h *RideHandler) rideNeedsOTP(ctx context.Context, rd *ride.Ride) bool {
	if rd == nil || rd.AmbTypeID == nil || *rd.AmbTypeID == "" {
		return true
	}
	ambType, err := h.AdminStore.GetAmbulanceTypeByID(ctx, *rd.AmbTypeID)
	if err != nil || ambType == nil {
		return true
	}
	if h.RegionStore == nil {
		return ambType.OTPRequired
	}
	// Prefer the region locked at request time (in-memory for new rides,
	// persisted for stored ones).
	regionID := rd.RegionID
	if regionID == nil {
		if rid, err := h.Dispatcher.RideStore.GetRideRegionID(ctx, rd.ID); err == nil && rid != nil && *rid != "" {
			regionID = rid
		}
	}
	if regionID != nil && *regionID != "" {
		if rp, err := h.RegionStore.GetRegionPrice(ctx, *regionID, ambType.ID); err == nil && rp != nil {
			return rp.OTPRequired
		}
		if region, err := h.RegionStore.GetRegion(ctx, *regionID); err == nil && region != nil && region.ParentID != nil && *region.ParentID != "" {
			if rp, err := h.RegionStore.GetRegionPrice(ctx, *region.ParentID, ambType.ID); err == nil && rp != nil {
				return rp.OTPRequired
			}
		}
		return ambType.OTPRequired
	}
	if len(rd.Pickup.Coordinates) == 2 {
		if res, err := h.RegionStore.ResolvePriceForPickup(ctx, rd.Pickup.Coordinates[1], rd.Pickup.Coordinates[0], ambType.ID, ambType.BaseFare, nil, ambType.DriverShare, ambType.ListingThreshold, ambType.HelperIncluded, ambType.OTPRequired); err == nil && res != nil {
			return res.OTPRequired
		}
	}
	return ambType.OTPRequired
}

// scrubStartOTP removes the start OTP from a ride payload unless the caller
// is allowed to see it: user/admin role AND the ride actually needs OTP.
// Drivers verify OTP server-side in HandleStart and must never read it.
// Always stamps the resolved flag so all apps share one source of truth.
func (h *RideHandler) scrubStartOTP(ctx context.Context, callerRole string, rd *ride.Ride) {
	if rd == nil {
		return
	}
	needs := h.rideNeedsOTP(ctx, rd)
	rd.OtpRequired = &needs
	if callerRole != "user" && callerRole != "admin" {
		rd.StartOTP = ""
		return
	}
	if !needs {
		rd.StartOTP = ""
	}
}

// upgradeUnvrfDriverRole checks if an unverified driver has been promoted to verified.
// If so, returns "driver" so they can query rides without re-logging in.
func (h *RideHandler) upgradeUnvrfDriverRole(uidStr, role string) string {
	if role != "unvrf_driver" {
		return role
	}
	if !ids.IsValid(uidStr) {
		return role
	}
	found, err := h.AuthStore.FindDriverByID(context.Background(), uidStr)
	if err == nil && found != nil {
		return "driver"
	}
	return role
}

func (h *RideHandler) HandleRequestRide(w http.ResponseWriter, r *http.Request) {
	log := logger.Ctx(r.Context())

	uidStr, ok := r.Context().Value(middleware.UserIDKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var req struct {
		PickupLat     float64 `json:"pickup_lat" validate:"required,min=-90,max=90"`
		PickupLng     float64 `json:"pickup_lng" validate:"required,min=-180,max=180"`
		DropoffLat    float64 `json:"dropoff_lat" validate:"required,min=-90,max=90"`
		DropoffLng    float64 `json:"dropoff_lng" validate:"required,min=-180,max=180"`
		AmbTypeID     string  `json:"amb_type_id"`
		HospitalID    string  `json:"hospital_id"`
		PickupAddress string  `json:"pickup_address" validate:"required"`
		DropAddress   string  `json:"drop_address" validate:"required"`
		PaymentMode   string  `json:"payment_mode" validate:"omitempty,oneof=cash online"`
		IsSOS         bool    `json:"is_sos"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid request payload", http.StatusBadRequest)
		return
	}
	if !response.Validate(w, &req) {
		return
	}

	// Book Any / SOS: confirm at least one eligible ambulance is available nearby,
	// while leaving amb_type_id unset so dispatch broadcasts across all eligible types.
	if req.AmbTypeID == "" {
		maxCand := 10
		if h.Dispatcher != nil && h.Dispatcher.MaxCandidates > 0 {
			maxCand = h.Dispatcher.MaxCandidates
		}
		candidates, err := h.Dispatcher.Matcher.FindBestDrivers(r.Context(), req.PickupLat, req.PickupLng, maxCand, "")
		if err != nil || len(candidates) == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":           http.StatusText(http.StatusNotFound),
				"detail":          "No ambulances available nearby",
				"code":            http.StatusNotFound,
				"available_types": []string{},
			})
			return
		}
	}

	// Generate a 4-digit OTP for starting the ride
	otp := fmt.Sprintf("%04d", rand.Intn(10000))

	paymentMode := req.PaymentMode
	if paymentMode == "" {
		paymentMode = "cash"
	}
	priority := 0
	if req.IsSOS {
		priority = 10
	}

	bookingAt := time.Now()
	newRide := &ride.Ride{
		UserID:            uidStr,
		AmbTypeID:         optionalString(req.AmbTypeID),
		HospitalID:        optionalString(req.HospitalID),
		StartOTP:          otp,
		PickupAddress:     req.PickupAddress,
		DropAddress:       req.DropAddress,
		EmergencyPriority: priority,
		PaymentMode:       paymentMode,
		Time:              ride.TimeLog{CreatedAt: bookingAt},
		Pickup: ride.GeoJSONPoint{
			Type:        "Point",
			Coordinates: []float64{req.PickupLng, req.PickupLat},
		},
		Drop: ride.GeoJSONPoint{
			Type:        "Point",
			Coordinates: []float64{req.DropoffLng, req.DropoffLat},
		},
	}

	// Compute distance server-side using Google Routes API
	route, err := h.RouteClient.CalculateETA(r.Context(), req.PickupLat, req.PickupLng, req.DropoffLat, req.DropoffLng)
	if err != nil {
		log.Error().Err(err).Msg("Failed to compute route")
	} else if route != nil {
		newRide.Route = route
	}

	distanceKm := 0.0
	if newRide.Route != nil {
		distanceKm = newRide.Route.DistanceKm
	}
	emgMult, nightMult := h.surcharges(r.Context())
	isEmergency := isBookingEmergency(newRide)

	// Calculate estimated fare upfront (per-type quotes for Book Any / SOS; single locked fare otherwise)
	if newRide.AmbTypeID == nil || *newRide.AmbTypeID == "" {
		ambTypes, err := h.AdminStore.ListAmbulanceTypes(r.Context())
		if err != nil {
			log.Error().Err(err).Msg("Failed to list ambulance types for Book Any pricing")
			response.Error(w, "Failed to compute ambulance fares", http.StatusInternalServerError)
			return
		}
		quotes := make(map[string]ride.TypeQuote, len(ambTypes))
		for i := range ambTypes {
			ambType := &ambTypes[i]
			if dispatch.IsExcludedBookAnyTypeName(ambType.Name) {
				continue
			}
			regionID, fare := h.computeFareForType(r.Context(), req.PickupLat, req.PickupLng, distanceKm, isEmergency, bookingAt, emgMult, nightMult, ambType)
			quotes[ambType.ID] = ride.TypeQuote{
				AmbTypeID: ambType.ID,
				RegionID:  regionID,
				Fare:      fare,
			}
		}
		if len(quotes) == 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":           http.StatusText(http.StatusNotFound),
				"detail":          "No eligible ambulances available nearby",
				"code":            http.StatusNotFound,
				"available_types": []string{},
			})
			return
		}
		newRide.TypeQuotes = quotes
	} else {
		ambType, err := h.AdminStore.GetAmbulanceTypeByID(r.Context(), *newRide.AmbTypeID)
		if err != nil {
			log.Error().Err(err).Msg("Fare skipped: GetAmbulanceTypeByID error")
		} else if ambType == nil {
			log.Warn().Str("amb_type_id", *newRide.AmbTypeID).Msg("Fare skipped: ambType not found")
		} else {
			regionID, fare := h.computeFareForType(r.Context(), req.PickupLat, req.PickupLng, distanceKm, isEmergency, bookingAt, emgMult, nightMult, ambType)
			newRide.RegionID = regionID
			newRide.Fare = fare
			log.Debug().Float64("total", fare.Total).Float64("driver_share", fare.DriverShare).Msg("Fare computed")
		}
	}

	// Resolve once: stamps the flag for clients. The secret is ALWAYS minted
	// so a price edit between booking and start can never leave a ride that
	// requires an OTP it doesn't have. Display + enforcement stay flag-gated.
	otpNeeded := h.rideNeedsOTP(r.Context(), newRide)
	newRide.OtpRequired = &otpNeeded

	// Reject if user already has an active ride
	existing, _ := h.Dispatcher.RideStore.GetCurrentRide(r.Context(), uidStr, "user")
	if existing != nil {
		response.Error(w, "You already have an active ride", http.StatusConflict)
		return
	}

	// This triggers the database creation and starts the matching loop
	if err := h.Dispatcher.RequestRide(r.Context(), newRide); err != nil {
		log.Error().Err(err).Str("user_id", uidStr).Msg("Failed to request ride")
		response.Error(w, "Failed to request ride", http.StatusInternalServerError)
		return
	}

	regionIDStr := ""
	if newRide.RegionID != nil {
		regionIDStr = *newRide.RegionID
	}
	log.Info().Str("ride_id", newRide.ID).Str("region_id", regionIDStr).Msg("Ride requested with region")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(map[string]string{
		"message":   "Ride requested successfully",
		"ride_id":   newRide.ID,
		"otp":       otp, // Returning OTP so the user's app can display it
		"region_id": regionIDStr,
	})
}

func (h *RideHandler) HandleDriverAccept(w http.ResponseWriter, r *http.Request) {
	driverID, ok := r.Context().Value(middleware.UserIDKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	rideID := r.PathValue("id")

	// Send to dispatcher
	err := h.Dispatcher.HandleDriverAccept(r.Context(), rideID, driverID)
	if err != nil {
		logger.Log.Warn().Err(err).Str("ride_id", rideID).Str("driver_id", driverID).Msg("Failed to accept ride")
		response.Error(w, "Failed to accept ride", http.StatusConflict)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	json.NewEncoder(w).Encode(map[string]string{
		"message": "Ride accepted successfully",
	})
}

// ----------------------------------------------------------------------------
// PHASE 6: FULL RIDE LIFECYCLE ENDPOINTS
// ----------------------------------------------------------------------------

func (h *RideHandler) HandleArrive(w http.ResponseWriter, r *http.Request) {
	rideID := r.PathValue("id")
	callerID, _ := r.Context().Value(middleware.UserIDKey).(string)
	reqID := requestid.FromContext(r.Context())

	rideData, err := h.Dispatcher.RideStore.GetRideByID(r.Context(), rideID)
	if err != nil || rideData == nil {
		response.Error(w, "Ride not found", http.StatusNotFound)
		return
	}

	// A3: Only the assigned driver can advance the ride
	if rideData.DriverID == nil || callerID != *rideData.DriverID {
		response.Error(w, "Forbidden: you are not the assigned driver for this ride", http.StatusForbidden)
		return
	}

	if rideData.Status == ride.StatusArrived || rideData.Status == ride.StatusInProgress || rideData.Status == ride.StatusCompleted {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"detail": "Already arrived"})
		return
	}

	err = h.Dispatcher.RideStore.UpdateRideStatus(r.Context(), rideID, ride.StatusAssigned, ride.StatusArrived)
	if err != nil {
		logger.Log.Warn().Err(err).Str("ride_id", rideID).Str("request_id", reqID).Msg("Failed to arrive at pickup")
		response.Error(w, "Failed to arrive at pickup", http.StatusBadRequest)
		return
	}
	h.EventBus.PublishEvent(eventbus.ChannelRideArrived, eventbus.RideStatusChangedPayload{
		RideID: rideID, UserID: rideData.UserID, DriverID: callerID, Status: string(ride.StatusArrived), RequestID: reqID,
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"detail": "Driver Arrived"})
}

func (h *RideHandler) HandleStart(w http.ResponseWriter, r *http.Request) {
	rideID := r.PathValue("id")
	callerID, _ := r.Context().Value(middleware.UserIDKey).(string)
	reqID := requestid.FromContext(r.Context())

	var req struct {
		OTP     string `json:"otp"`
		UserOTP string `json:"user_otp"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	rideData, err := h.Dispatcher.RideStore.GetRideByID(r.Context(), rideID)
	if err != nil || rideData == nil {
		response.Error(w, "Ride not found", http.StatusNotFound)
		return
	}

	// A3/A8: Only the assigned driver can start the ride (even when OTP is disabled)
	if rideData.DriverID == nil || callerID != *rideData.DriverID {
		response.Error(w, "Forbidden: you are not the assigned driver for this ride", http.StatusForbidden)
		return
	}

	// Idempotent: already started
	if rideData.Status == ride.StatusInProgress {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"detail": "Ride already started"})
		return
	}
	if rideData.Status == ride.StatusCompleted || rideData.Status == ride.StatusCancelled {
		response.Error(w, "Ride is already completed or cancelled", http.StatusBadRequest)
		return
	}

	// Verify OTP if the resolved type+region requires it
	otpRequired := h.rideNeedsOTP(r.Context(), rideData)
	if otpRequired {
		otp := req.OTP
		if otp == "" {
			otp = req.UserOTP
		}
		if rideData.StartOTP == "" {
			// Gap ride (booked before its price row demanded OTP): mint now,
			// persist, and ask the driver to retry once the customer refreshes
			// (their app re-reads the ride and the box appears).
			fresh := fmt.Sprintf("%04d", rand.Intn(10000))
			rideData.StartOTP = fresh
			if _, uerr := h.Dispatcher.RideStore.Pool().Exec(r.Context(), `UPDATE rides SET start_otp=$2 WHERE id=$1::uuid`, rideID, fresh); uerr != nil {
				response.Error(w, "Failed to re-issue OTP, retry", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":      http.StatusText(http.StatusConflict),
				"detail":     "OTP was missing and has been re-issued — ask the customer to refresh their screen, then retry",
				"code":       http.StatusConflict,
				"otp_issued": true,
			})
			return
		}
		if otp == "" || rideData.StartOTP != otp {
			response.Error(w, "Invalid OTP", http.StatusBadRequest)
			return
		}
	}

	if rideData.Status == ride.StatusAssigned {
		_ = h.Dispatcher.RideStore.UpdateRideStatus(r.Context(), rideID, ride.StatusAssigned, ride.StatusArrived)
		rideData.Status = ride.StatusArrived
	}
	err = h.Dispatcher.RideStore.UpdateRideStatus(r.Context(), rideID, rideData.Status, ride.StatusInProgress)
	if err != nil {
		logger.Log.Warn().Err(err).Str("ride_id", rideID).Str("request_id", reqID).Msg("Failed to start ride")
		response.Error(w, "Failed to start ride", http.StatusBadRequest)
		return
	}
	h.EventBus.PublishEvent(eventbus.ChannelRideStarted, eventbus.RideStatusChangedPayload{
		RideID: rideID, UserID: rideData.UserID, DriverID: callerID, Status: string(ride.StatusInProgress), RequestID: reqID,
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"detail": "Ride Started"})
}

func (h *RideHandler) HandleComplete(w http.ResponseWriter, r *http.Request) {
	rideID := r.PathValue("id")
	driverID, _ := r.Context().Value(middleware.UserIDKey).(string)
	reqID := requestid.FromContext(r.Context())

	var req struct {
		DropAddress string  `json:"drop_address"`
		PaymentMode string  `json:"payment_mode"`
		DropLat     float64 `json:"drop_lat"`
		DropLng     float64 `json:"drop_lng"`
		// Nested GeoJSON drop {type, coordinates:[lng,lat]} sent by driver
		// apps (old builds send only this). Flat fields win when present.
		Drop struct {
			Coordinates []float64 `json:"coordinates"`
		} `json:"drop"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	if req.DropLat == 0 && req.DropLng == 0 && len(req.Drop.Coordinates) == 2 {
		req.DropLng, req.DropLat = req.Drop.Coordinates[0], req.Drop.Coordinates[1]
	}

	rideData, err := h.Dispatcher.RideStore.GetRideByID(r.Context(), rideID)
	if err != nil || rideData == nil {
		response.Error(w, "Ride not found", http.StatusNotFound)
		return
	}

	// A3: Only the assigned driver can complete the ride
	if rideData.DriverID == nil || driverID != *rideData.DriverID {
		response.Error(w, "Forbidden: you are not the assigned driver for this ride", http.StatusForbidden)
		return
	}

	// The payment mode chosen by the user at booking is authoritative. Driver
	// builds may omit it or send their own default; trusting the request let a
	// cash-only client mark an online ride as pre-paid cash.
	paymentMode := rideData.PaymentMode
	if paymentMode != string(payment.ModeCash) && paymentMode != string(payment.ModeOnline) {
		paymentMode = req.PaymentMode
	}
	if paymentMode != string(payment.ModeCash) && paymentMode != string(payment.ModeOnline) {
		paymentMode = string(payment.ModeCash)
	}

	// Idempotent replay: a client that timed out after the commit retries the
	// same complete call. Return the existing bill instead of a 409 that
	// strands the driver and the user's post-ride flow.
	if rideData.Status == ride.StatusCompleted {
		existing, perr := h.PaymentStore.FindPaymentByRideID(r.Context(), rideID)
		if perr != nil {
			logger.Log.Error().Err(perr).Str("ride_id", rideID).Str("request_id", reqID).Msg("Failed to look up payment for completed ride")
			response.Error(w, "Failed to complete ride", http.StatusInternalServerError)
			return
		}
		if existing == nil {
			response.Error(w, "Ride already completed", http.StatusConflict)
			return
		}
		encodeRideCompletion(w, existing, existing.OriginalAmount, routeDistanceKm(rideData), 0, 0, "", "", nil)
		return
	}
	if rideData.Status != ride.StatusInProgress {
		response.Error(w, "Ride is not in progress", http.StatusConflict)
		return
	}

	// Use the pre-calculated fare from when the ride was requested.
	// Gated re-rate below may override it when the actual trip differs
	// (moved drop >=500m, or trail detour >=20% AND >=0.5km).
	finalAmount := 0.0
	lockedShare := 0.0
	if rideData.Fare != nil && rideData.Fare.Total > 0 {
		finalAmount = rideData.Fare.Total
		lockedShare = rideData.Fare.DriverShare
	} else if rideData.AmbTypeID != nil && *rideData.AmbTypeID != "" {
		// Fallback in case Fare was somehow not computed (e.g. old rides)
		ambType, err := h.AdminStore.GetAmbulanceTypeByID(r.Context(), *rideData.AmbTypeID)
		if err == nil && ambType != nil {
			distanceKm := 0.0
			if rideData.Route != nil {
				distanceKm = rideData.Route.DistanceKm
			}

			pricingTiers := make([]pricing.PricingTier, len(ambType.PricingTier))
			for i, t := range ambType.PricingTier {
				pricingTiers[i] = pricing.PricingTier{
					ThresholdDistance: t.ThresholdDistance,
					CostPerKm:         t.CostPerKm,
				}
			}

			base := h.PricingEngine.CalculateBaseAndDistanceFare(distanceKm, ambType.BaseFare, pricingTiers)
			emgMult, nightMult := h.surcharges(r.Context())
			emergency := h.PricingEngine.CalculateEmergencySurcharge(base, isBookingEmergency(rideData), emgMult)
			night := h.PricingEngine.CalculateNightSurcharge(base, time.Now(), nightMult)
			finalAmount = base + emergency + night
			finalAmount = payment.RoundRupees(finalAmount)
			lockedShare = payment.RoundRupees(finalAmount * ambType.DriverShare / 100.0)
		}
	}

	// ---- Gated re-rate: estimate vs actual ----
	var recalcFare *ride.Fare
	var recalcDropJSON []byte
	recalcKm := 0.0
	recalcSecs := 0
	recalcPoly := ""
	recalcReason := ""
	// Locked estimate, kept for the receipt ("you were told X, you drove Y").
	lockedTotal := finalAmount
	lockedKm := 0.0
	if rideData.Route != nil {
		lockedKm = rideData.Route.DistanceKm
	}
	if rideData.AmbTypeID != nil && *rideData.AmbTypeID != "" && len(rideData.Pickup.Coordinates) == 2 && len(rideData.Drop.Coordinates) == 2 {
		estimateKm := 0.0
		if rideData.Route != nil {
			estimateKm = rideData.Route.DistanceKm
		}
		// Final point: request coords win, else planned drop (trail covers the path).
		finalLat, finalLng := 0.0, 0.0
		if req.DropLat != 0 && req.DropLng != 0 {
			finalLat, finalLng = req.DropLat, req.DropLng
		} else {
			finalLng, finalLat = rideData.Drop.Coordinates[0], rideData.Drop.Coordinates[1]
		}
		plannedLng, plannedLat := rideData.Drop.Coordinates[0], rideData.Drop.Coordinates[1]
		dropMovedM := ride.HaversineKm(plannedLat, plannedLng, finalLat, finalLng) * 1000.0

		trailKm := 0.0
		if points, terr := h.Dispatcher.RideStore.ListTrail(r.Context(), rideID); terr == nil {
			trailKm = ride.TrailDistanceKm(points)
		}

		if ok, reason := ride.ShouldRecalc(dropMovedM, trailKm, estimateKm); ok {
			if ride.ExceedsCap(trailKm, estimateKm) && dropMovedM < ride.DropGateMeters {
				// Fraud-level trail with same drop: keep lock, flag for ops.
				recalcReason = "fare_review"
				logger.Log.Warn().Str("ride_id", rideID).Float64("trail_km", trailKm).Float64("estimate_km", estimateKm).Msg("Trail exceeds cap, keeping locked fare for review")
			} else {
				billKm := trailKm
				billSecs := 0
				endedAtPickup := false
				// Moved drop: need road distance pickup->final (1 Routes call).
				// Same-drop detour: trail already proves it, no API cost.
				if dropMovedM >= ride.DropGateMeters {
					pickupLng, pickupLat := rideData.Pickup.Coordinates[0], rideData.Pickup.Coordinates[1]
					distFromPickupM := ride.HaversineKm(pickupLat, pickupLng, finalLat, finalLng) * 1000.0
					if distFromPickupM < 200.0 {
						// Ended at or immediately around pickup (<200m) -> 0 km extra travel, Base Fare applies.
						endedAtPickup = true
						billKm = 0.0
					} else if h.RouteClient != nil {
						rctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
						route, rerr := h.RouteClient.CalculateETA(rctx, pickupLat, pickupLng, finalLat, finalLng)
						cancel()
						if rerr == nil && route != nil && route.DistanceKm > 0 {
							if route.DistanceKm > billKm {
								billKm = route.DistanceKm
							}
							billSecs = route.DurationSeconds
							recalcPoly = route.Polyline
						}
					}
				}
				if billKm <= 0 && !endedAtPickup {
					billKm = estimateKm
				}
				if ambType, aerr := h.AdminStore.GetAmbulanceTypeByID(r.Context(), *rideData.AmbTypeID); aerr == nil && ambType != nil {
					effBase, tiers, effShare := ambType.BaseFare, func() []pricing.PricingTier {
						ts := make([]pricing.PricingTier, len(ambType.PricingTier))
						for i, t := range ambType.PricingTier {
							ts[i] = pricing.PricingTier{ThresholdDistance: t.ThresholdDistance, CostPerKm: t.CostPerKm}
						}
						return ts
					}(), ambType.DriverShare
					// Prefer saved ride region (pickup region locked at request).
					if h.RegionStore != nil {
						if rid, rerr := h.Dispatcher.RideStore.GetRideRegionID(r.Context(), rideID); rerr == nil && rid != nil && *rid != "" {
							if rp, perr := h.RegionStore.GetRegionPriceWithParent(r.Context(), *rid, ambType.ID); perr == nil && rp != nil {
								effBase, tiers, effShare = rp.BaseFare, rp.PricingTier, rp.DriverShare
							}
						}
						// If rid was missing or didn't yield an override, resolve using pickup coordinates
						if (effBase == ambType.BaseFare && len(tiers) == len(ambType.PricingTier)) && len(rideData.Pickup.Coordinates) == 2 {
							if res, rerr := h.RegionStore.ResolvePriceForPickup(r.Context(), rideData.Pickup.Coordinates[1], rideData.Pickup.Coordinates[0], ambType.ID, effBase, tiers, effShare, ambType.ListingThreshold, ambType.HelperIncluded, ambType.OTPRequired); rerr == nil && res != nil && res.IsOverride {
								effBase, tiers, effShare = res.BaseFare, res.Tiers, res.DriverShare
							}
						}
					}
					base := h.PricingEngine.CalculateBaseAndDistanceFare(billKm, effBase, tiers)
					emgMult, nightMult := h.surcharges(r.Context())
					emg := h.PricingEngine.CalculateEmergencySurcharge(base, isBookingEmergency(rideData), emgMult)
					ngt := h.PricingEngine.CalculateNightSurcharge(base, time.Now(), nightMult)
					total := payment.RoundRupees(base + emg + ngt)
					share := payment.RoundRupees(total * effShare / 100.0)
					if billKm >= lockedKm && total < lockedTotal {
						total = lockedTotal
						share = lockedShare
					}
					if total > 0 {
						finalAmount = total
						lockedShare = share
						recalcFare = &ride.Fare{
							BaseFare: effBase, DistanceFare: base - effBase,
							EmergencySurcharge: emg, NightSurcharge: ngt,
							Total: total, DriverShare: share, Currency: "INR",
						}
						recalcKm, recalcSecs, recalcReason = billKm, billSecs, reason
						if drop, merr := json.Marshal(ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{finalLng, finalLat}}); merr == nil {
							recalcDropJSON = drop
						}
					}
				}
			}
		}
	}

	if finalAmount <= 0 {
		logger.Log.Error().Str("ride_id", rideID).Str("request_id", reqID).Msg("Ride completed with non-positive fare and no fallback available")
		response.Error(w, "Cannot complete ride: fare could not be determined", http.StatusUnprocessableEntity)
		return
	}

	// Apply referral credit discount. The claim is atomic (single-statement
	// DELETE...RETURNING): concurrent completions cannot spend the same
	// credit twice. Claimed value is restored on every failure below, so the
	// user never loses credit for a ride that did not complete.
	referralDiscount := 0.0
	if h.ReferralService != nil {
		discount, err := h.ReferralService.ConsumeUserReferralCredit(r.Context(), rideData.UserID)
		if err == nil {
			referralDiscount = discount
		} else {
			logger.Log.Error().Err(err).Str("user_id", rideData.UserID).Str("request_id", reqID).Msg("Failed to consume referral credit")
		}
	}
	restoreDiscount := func() {
		if h.ReferralService != nil && referralDiscount > 0 {
			h.ReferralService.RestoreUserReferralCredit(r.Context(), rideData.UserID, referralDiscount)
		}
	}

	userAmount := finalAmount - referralDiscount
	if userAmount < 0 {
		userAmount = 0
	}

	// Human-readable fare-change note for receipts ("price rose by X km").
	extraKm := 0.0
	fareNote := ""
	if recalcFare != nil && recalcReason != "" && recalcReason != "fare_review" {
		extraKm = recalcKm - lockedKm
		if extraKm < 0 {
			extraKm = 0
		}
		extraKm = payment.RoundRupees(extraKm*10) / 10 // 1 decimal
		switch recalcReason {
		case "drop_moved":
			if extraKm > 0 {
				fareNote = fmt.Sprintf("Ended %.1f km past the planned drop", extraKm)
			}
		case "detour":
			if extraKm > 0 {
				fareNote = fmt.Sprintf("Route was %.1f km longer than estimated", extraKm)
			}
		default:
			if extraKm > 0 {
				fareNote = fmt.Sprintf("Adjusted for %.1f km extra travel", extraKm)
			}
		}
	}

	paymentDesc := fmt.Sprintf("Charges for ride to %s", req.DropAddress)
	if fareNote != "" {
		paymentDesc += " (" + fareNote + ")"
	}
	driverShare := lockedShare
	pmt := &payment.Payment{
		UserID:         rideData.UserID,
		PartnerID:      driverID,
		RideID:         rideID,
		Description:    paymentDesc,
		OriginalAmount: finalAmount,
		ChargedAmount:  userAmount,
		DriverShare:    driverShare,
		PaymentMode:    payment.PaymentMode(paymentMode),
		CreatedAt:      time.Now(),
	}

	// Idempotency: a retried complete (client timeout after commit) must not
	// mint a second bill. If a bill already exists, the discount (if any) was
	// consumed for nothing — restore it before answering the conflict.
	if existing, err := h.PaymentStore.FindPaymentByRideID(r.Context(), rideID); err != nil {
		logger.Log.Error().Err(err).Str("ride_id", rideID).Str("request_id", reqID).Msg("Duplicate-payment check failed")
		restoreDiscount()
		response.Error(w, "Failed to complete ride", http.StatusInternalServerError)
		return
	} else if existing != nil {
		restoreDiscount()
		encodeRideCompletion(w, existing, lockedTotal, lockedKm, recalcKm, 0, "", "", nil)
		return
	}

	if paymentMode == string(payment.ModeOnline) {
		if userAmount <= 0 {
			// Fully discounted: nothing to collect. Settle immediately as
			// paid so the bill never sticks unpaid; the platform absorbs
			// the driver share (same rule as referral discounts).
			pmt.Paid = true
			now := time.Now()
			pmt.PaidAt = &now
		} else {
			orderID, err := h.RazorpayService.CreateOrder(userAmount, rideID)
			if err != nil {
				logger.Log.Error().Err(err).Str("ride_id", rideID).Str("request_id", reqID).Msg("Razorpay order creation failed; ride not completed")
				restoreDiscount()
				response.Error(w, "Failed to create online payment order, please retry", http.StatusBadGateway)
				return
			}
			pmt.RazorpayOrderID = &orderID
		}
	} else {
		pmt.Paid = true
		now := time.Now()
		pmt.PaidAt = &now
	}

	// Prepare fare update payload: recalc wins, else referral discount patch.
	var fareToUpdate *ride.Fare
	if recalcFare != nil {
		recalcFare.ReferralDiscount = referralDiscount
		// Total stays pre-discount actual; ChargedAmount carries discount.
		fareToUpdate = recalcFare
	} else if referralDiscount > 0 && rideData.Fare != nil {
		rideData.Fare.ReferralDiscount = referralDiscount
		rideData.Fare.Total = userAmount
		fareToUpdate = rideData.Fare
	}

	// Atomic Saga: ride status + fare + payment + wallet commission in single Tx
	// Uses payment.WithTx with rideStore.WithTx / paymentStore.WithTx / walletStore.WithTx per 03 §6 and SYSTEM_DESIGN_AUDIT §4.2
	// Pool is shared (single Postgres DB), so any store's pool is valid; use PaymentStore.Pool()
	if err := payment.WithTx(r.Context(), h.Dispatcher.RideStore.Pool(), func(tx pgx.Tx) error {
		rTx := h.Dispatcher.RideStore.WithTx(tx)
		sTx := h.PaymentStore.WithTx(tx)
		wTx := h.WalletStore.WithTx(tx)
		if err := rTx.UpdateRideStatus(r.Context(), rideID, ride.StatusInProgress, ride.StatusCompleted); err != nil {
			return err
		}
		if recalcFare != nil {
			if err := rTx.UpdateRideActuals(r.Context(), rideID, recalcDropJSON, recalcKm, recalcSecs, recalcPoly, fareToUpdate, recalcReason); err != nil {
				return err
			}
		} else if fareToUpdate != nil {
			if err := rTx.UpdateRideFare(r.Context(), rideID, fareToUpdate); err != nil {
				return err
			}
		}
		if err := sTx.CreatePayment(r.Context(), pmt); err != nil {
			return err
		}
		// Link the ride to its bill so receipt/recovery reads a single source
		// of truth instead of racing the separate payment lookup.
		if err := rTx.UpdateRidePayment(r.Context(), rideID, pmt.ID, paymentMode); err != nil {
			return err
		}
		if paymentMode != string(payment.ModeOnline) {
			commission := pmt.OriginalAmount - pmt.DriverShare
			if commission > 0 {
				if !ids.IsValid(driverID) {
					return errors.New("invalid driver for commission debit")
				}
				var exists bool
				if qerr := tx.QueryRow(r.Context(), `SELECT EXISTS(SELECT 1 FROM drivers WHERE id=$1)`, driverID).Scan(&exists); qerr != nil {
					return qerr
				}
				if !exists {
					return errors.New("driver not found for commission debit")
				}
				if err := wTx.UpdateWalletBalance(r.Context(), driverID, -commission); err != nil {
					return err
				}
				bal, berr := wTx.GetBalance(r.Context(), driverID)
				if berr != nil {
					return berr
				}
				if err := wTx.InsertLedgerEntry(r.Context(), &payment.WalletTransaction{
					DriverID:     driverID,
					Amount:       commission,
					Direction:    "debit",
					TxnType:      "commission_debit",
					ReferenceID:  pmt.ID,
					Status:       "success",
					BalanceAfter: &bal,
				}); err != nil {
					return err
				}
			}
		} else if pmt.Paid && pmt.DriverShare > 0 {
			// Fully-discounted online ride settled above: credit the driver
			// share now (platform absorbs), with a ledger row.
			if !ids.IsValid(driverID) {
				return errors.New("invalid driver for zero-amount credit")
			}
			if err := wTx.UpdateWalletBalance(r.Context(), driverID, pmt.DriverShare); err != nil {
				return err
			}
			bal, berr := wTx.GetBalance(r.Context(), driverID)
			if berr != nil {
				return berr
			}
			if err := wTx.InsertLedgerEntry(r.Context(), &payment.WalletTransaction{
				DriverID:     driverID,
				Amount:       pmt.DriverShare,
				Direction:    "credit",
				TxnType:      "ride_credit",
				ReferenceID:  pmt.ID,
				Status:       "success",
				BalanceAfter: &bal,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		restoreDiscount()
		// A concurrent completion may have won the status CAS while this
		// request was in flight. Replay the winning bill instead of failing
		// a retry that would otherwise strand the apps.
		if fresh, ferr := h.Dispatcher.RideStore.GetRideByID(r.Context(), rideID); ferr == nil && fresh != nil && fresh.Status == ride.StatusCompleted {
			if existing, perr := h.PaymentStore.FindPaymentByRideID(r.Context(), rideID); perr == nil && existing != nil {
				encodeRideCompletion(w, existing, lockedTotal, lockedKm, recalcKm, extraKm, recalcReason, fareNote, nil)
				return
			}
		}
		logger.Log.Error().Err(err).Str("ride_id", rideID).Str("request_id", reqID).Msg("Failed to complete ride transaction")
		response.Error(w, "Failed to complete ride", http.StatusInternalServerError)
		return
	}

	h.EventBus.PublishEvent(eventbus.ChannelRideCompleted, eventbus.RideCompletedPayload{
		RideID:          rideID,
		DriverID:        driverID,
		UserID:          rideData.UserID,
		PaymentID:       pmt.ID,
		PaymentMode:     paymentMode,
		FinalAmount:     userAmount,
		DriverShare:     driverShare,
		DropAddress:     req.DropAddress,
		RequestID:       reqID,
		EstimatedAmount: lockedTotal,
		ExtraKm:         extraKm,
		FareReason:      recalcReason,
		FareNote:        fareNote,
	})

	// V20: Process referral ride completion
	if h.ReferralService != nil {
		go h.ReferralService.ProcessRideCompletion(context.Background(), rideData.UserID, driverID)
	}

	// Fare breakdown for the receipt (estimate vs actual).
	breakup := map[string]interface{}{}
	if src := fareToUpdate; src != nil {
		breakup = map[string]interface{}{
			"base_fare": src.BaseFare, "distance_fare": src.DistanceFare,
			"emergency_surcharge": src.EmergencySurcharge, "night_surcharge": src.NightSurcharge,
			"total": src.Total, "driver_share": src.DriverShare,
		}
	} else if rideData.Fare != nil {
		f := rideData.Fare
		breakup = map[string]interface{}{
			"base_fare": f.BaseFare, "distance_fare": f.DistanceFare,
			"emergency_surcharge": f.EmergencySurcharge, "night_surcharge": f.NightSurcharge,
			"total": f.Total, "driver_share": f.DriverShare,
		}
	}
	encodeRideCompletion(w, pmt, lockedTotal, lockedKm, recalcKm, extraKm, recalcReason, fareNote, breakup)
}

// encodeRideCompletion writes the canonical completion/replay response.
// Retried completes must return exactly the same shape as the winning call.
func encodeRideCompletion(w http.ResponseWriter, pmt *payment.Payment, estimatedAmount, estimatedKm, actualKm, extraKm float64, fareReason, fareNote string, breakup map[string]interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"detail":            "Ride Completed",
		"payment_id":        pmt.ID,
		"razorpay_order_id": pmt.RazorpayOrderID,
		"take_cash":         pmt.PaymentMode != payment.ModeOnline,
		"amount":            pmt.ChargedAmount,
		"estimated_amount":  estimatedAmount,
		"estimated_km":      estimatedKm,
		"actual_km":         actualKm,
		"extra_km":          extraKm,
		"fare_reason":       fareReason,
		"fare_note":         fareNote,
		"fare_breakup":      breakup,
	})
}

func routeDistanceKm(r *ride.Ride) float64 {
	if r != nil && r.Route != nil {
		return r.Route.DistanceKm
	}
	return 0
}

func (h *RideHandler) HandleCancel(w http.ResponseWriter, r *http.Request) {
	rideID := r.PathValue("id")
	callerID, _ := r.Context().Value(middleware.UserIDKey).(string)
	callerRole, _ := r.Context().Value(middleware.UserRoleKey).(string)
	reqID := requestid.FromContext(r.Context())

	rideData, err := h.Dispatcher.RideStore.GetRideByID(r.Context(), rideID)
	if err != nil || rideData == nil {
		response.Error(w, "Ride not found", http.StatusNotFound)
		return
	}

	// Verify ownership: only the ride's user or assigned driver can cancel
	if callerID != rideData.UserID && (rideData.DriverID == nil || callerID != *rideData.DriverID) {
		response.Error(w, "Forbidden: you do not own this ride", http.StatusForbidden)
		return
	}

	if rideData.Status == ride.StatusCancelled || rideData.Status == ride.StatusCompleted {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"detail": "Ride already cancelled"})
		return
	}

	cancelReason := ""
	switch {
	case callerRole == "driver":
		cancelReason = "driver_cancelled"
	case rideData.DriverID == nil || *rideData.DriverID == "":
		cancelReason = "user_cancelled_before_assignment"
	default:
		cancelReason = "user_cancelled"
	}
	err = h.Dispatcher.RideStore.CancelRide(r.Context(), rideID, rideData.Status, cancelReason)
	if err != nil {
		logger.Log.Warn().Err(err).Str("ride_id", rideID).Str("request_id", reqID).Msg("Failed to cancel ride")
		response.Error(w, "Failed to cancel ride", http.StatusBadRequest)
		return
	}
	if h.Dispatcher.OfferStore != nil {
		_ = h.Dispatcher.OfferStore.CloseRideOffers(r.Context(), rideID, "WITHDRAWN")
	}
	h.EventBus.PublishEvent(eventbus.ChannelRideCancelled, eventbus.RideCancelledPayload{
		RideID: rideID,
		Reason: cancelReason,
		UserID: rideData.UserID,
		DriverID: func() string {
			if rideData.DriverID != nil {
				return *rideData.DriverID
			}
			return ""
		}(),
		RequestID: reqID,
	})
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"detail": "Ride Cancelled"})
}

func (h *RideHandler) HandleGetHistory(w http.ResponseWriter, r *http.Request) {
	uidStr, ok := r.Context().Value(middleware.UserIDKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	role, ok := r.Context().Value(middleware.UserRoleKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	role = h.upgradeUnvrfDriverRole(uidStr, role)

	limit, _ := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64)
	if limit <= 0 {
		limit = 10
	}
	skip, _ := strconv.ParseInt(r.URL.Query().Get("skip"), 10, 64)

	rides, err := h.Dispatcher.RideStore.GetRideHistory(r.Context(), uidStr, role, limit, skip)
	if err != nil {
		logger.Log.Error().Err(err).Str("user_id", uidStr).Msg("Failed to fetch ride history")
		response.Error(w, "Failed to fetch history", http.StatusInternalServerError)
		return
	}

	for _, rd := range rides {
		h.scrubStartOTP(r.Context(), role, rd)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rides)
}

func (h *RideHandler) HandleGetCurrentRide(w http.ResponseWriter, r *http.Request) {
	uidStr, ok := r.Context().Value(middleware.UserIDKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	role, ok := r.Context().Value(middleware.UserRoleKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	role = h.upgradeUnvrfDriverRole(uidStr, role)

	var req struct {
		RideID string `json:"ride_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	var rideData *ride.Ride
	var err error

	if req.RideID != "" {
		rideData, err = h.Dispatcher.RideStore.GetRideByID(r.Context(), req.RideID)
	} else {
		rideData, err = h.Dispatcher.RideStore.GetCurrentRide(r.Context(), uidStr, role)
	}

	if err != nil {
		logger.Log.Error().Err(err).Str("ride_id", req.RideID).Str("user_id", uidStr).Msg("Failed to fetch current ride")
		response.Error(w, "Failed to fetch ride", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if rideData == nil {
		w.Write([]byte(`{"found": false}`))
		return
	}

	// Explicit-ID fetch bypasses the scoped current-ride query: enforce
	// ownership so strangers can't pull other rides (incl. their OTP).
	if req.RideID != "" && role != "admin" && uidStr != rideData.UserID && (rideData.DriverID == nil || uidStr != *rideData.DriverID) {
		response.Error(w, "Forbidden: you do not own this ride", http.StatusForbidden)
		return
	}

	h.scrubStartOTP(r.Context(), role, rideData)

	// Flutter expects legacy status strings (searching_rides, accepted_rides, ongoing_rides)
	statusStr := string(rideData.Status)
	if rideData.Status == ride.StatusSearching {
		statusStr = "searching_rides"
	} else if rideData.Status == ride.StatusAssigned || rideData.Status == ride.StatusArrived {
		statusStr = "accepted_rides"
	} else if rideData.Status == ride.StatusInProgress {
		statusStr = "ongoing_rides"
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"found":  true,
		"status": statusStr,
		"data":   rideData,
	})
}

// HandleGetRecentCompletedRide returns a COMPLETED ride that is recent enough
// to still need post-ride handling (payment, rating, receipt). Callers pass
// completed_after to bound recovery; old receipts must never resurface on
// every launch.
func (h *RideHandler) HandleGetRecentCompletedRide(w http.ResponseWriter, r *http.Request) {
	uidStr, ok := r.Context().Value(middleware.UserIDKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	role, ok := r.Context().Value(middleware.UserRoleKey).(string)
	if !ok {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	role = h.upgradeUnvrfDriverRole(uidStr, role)

	var req struct {
		RideID         string `json:"ride_id"`
		CompletedAfter string `json:"completed_after"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)

	cutoff := time.Now().Add(-24 * time.Hour)
	if req.CompletedAfter != "" {
		if t, terr := time.Parse(time.RFC3339, req.CompletedAfter); terr == nil {
			cutoff = t
		}
	}

	var rideData *ride.Ride
	var err error
	if role == "driver" {
		// Driver app parity: newest ride, still gated by completion freshness.
		var rides []*ride.Ride
		rides, err = h.Dispatcher.RideStore.GetRideHistory(r.Context(), uidStr, role, 1, 0)
		if err == nil && len(rides) > 0 && rides[0].Status == ride.StatusCompleted &&
			rides[0].Time.CompletedAt != nil && !rides[0].Time.CompletedAt.Before(cutoff) {
			rideData = rides[0]
			if req.RideID != "" && rideData.ID != req.RideID {
				rideData = nil
			}
		}
	} else {
		rideData, err = h.Dispatcher.RideStore.GetLatestCompletedRide(r.Context(), uidStr, req.RideID, &cutoff)
	}
	if err != nil {
		logger.Log.Error().Err(err).Str("user_id", uidStr).Msg("Failed to fetch recent completed ride")
		response.Error(w, "Failed to fetch ride history", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if rideData == nil {
		w.Write([]byte(`{"found": false}`))
		return
	}

	h.scrubStartOTP(r.Context(), role, rideData)

	finalAmount := 0.0
	paymentMode := rideData.PaymentMode
	paymentID := ""
	paymentPaid := false
	var razorpayOrderID any
	if pmt, perr := h.PaymentStore.FindPaymentByRideID(r.Context(), rideData.ID); perr == nil && pmt != nil {
		finalAmount = pmt.ChargedAmount
		paymentMode = string(pmt.PaymentMode)
		paymentID = pmt.ID
		paymentPaid = pmt.Paid
		razorpayOrderID = pmt.RazorpayOrderID
	}

	completedAt := ""
	if rideData.Time.CompletedAt != nil {
		completedAt = rideData.Time.CompletedAt.Format(time.RFC3339)
	}

	json.NewEncoder(w).Encode(map[string]interface{}{
		"found":             true,
		"status":            "completed_rides",
		"data":              rideData,
		"final_amount":      finalAmount,
		"payment_mode":      paymentMode,
		"payment_id":        paymentID,
		"payment_paid":      paymentPaid,
		"razorpay_order_id": razorpayOrderID,
		"completed_at":      completedAt,
	})
}

// HandleGetDriverDetails is used by the User App to get the driver's info
type rideDriverDetails struct {
	ID                 string             `json:"_id"`
	Name               string             `json:"name"`
	Mobile             string             `json:"mobile"`
	Photo              string             `json:"photo"`
	VehicleType        string             `json:"vehicle_type"`
	VehicleReg         string             `json:"vehicle_registration"`
	Location           *auth.GeoJSONPoint `json:"location,omitempty"`
	LastLocationUpdate *time.Time         `json:"last_location_update,omitempty"`
}

type rideUserDetails struct {
	ID     string `json:"_id"`
	Name   string `json:"name"`
	Mobile string `json:"mobile"`
}

func (h *RideHandler) HandleGetDriverDetails(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RideID string `json:"ride_id" validate:"required"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	if !response.Validate(w, &req) {
		return
	}

	callerID, _ := r.Context().Value(middleware.UserIDKey).(string)
	callerRole, _ := r.Context().Value(middleware.UserRoleKey).(string)

	rideData, err := h.Dispatcher.RideStore.GetRideByID(r.Context(), req.RideID)
	if err != nil || rideData == nil {
		response.Error(w, "Ride not found", http.StatusNotFound)
		return
	}

	// A2: Only the ride's user, driver, or admin can view driver PII
	if callerRole != "admin" && callerID != rideData.UserID && (rideData.DriverID == nil || callerID != *rideData.DriverID) {
		response.Error(w, "Forbidden: you do not own this ride", http.StatusForbidden)
		return
	}

	if rideData.DriverID == nil {
		response.Error(w, "No driver assigned yet", http.StatusNotFound)
		return
	}

	if !ids.IsValid(*rideData.DriverID) {
		response.Error(w, "Invalid driver ID", http.StatusBadRequest)
		return
	}

	driver, err := h.AuthStore.FindDriverByID(r.Context(), *rideData.DriverID)
	if err != nil || driver == nil {
		response.Error(w, "Driver not found", http.StatusNotFound)
		return
	}

	// Resolve vehicle_type ObjectId to the actual type name
	if driver.VehicleType != "" {
		if ambType, err := h.AdminStore.GetAmbulanceTypeByID(r.Context(), driver.VehicleType); err == nil && ambType != nil {
			driver.VehicleType = ambType.Name
		}
	}

	// Live driver position: the accepted screen needs an initial fix to compute
	// the "driver on the way" ETA before any LOCATION_UPDATE frame arrives.
	// Prefer the realtime store; fall back to the last persisted fix only when
	// it is fresh, so a stale row can never seed a wildly wrong ETA.
	if lat, lng, ok := h.liveDriverLocation(*rideData.DriverID); ok {
		driver.Location = &auth.GeoJSONPoint{Type: "Point", Coordinates: []float64{lng, lat}}
	} else if driver.LastLocationUpdate == nil || time.Since(*driver.LastLocationUpdate) > 2*time.Minute {
		driver.Location = nil
	}

	h.publishOngoingDriverLocation(rideData, driver, callerID)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rideDriverDetails{
		ID:                 driver.ID,
		Name:               driver.Name,
		Mobile:             driver.Mobile,
		Photo:              driver.Photo,
		VehicleType:        driver.VehicleType,
		VehicleReg:         driver.VehicleReg,
		Location:           driver.Location,
		LastLocationUpdate: driver.LastLocationUpdate,
	})
}

// publishOngoingDriverLocation pushes the resolved driver coordinates onto
// ride:<rideID> as a LOCATION_UPDATE when the passenger fetches driver details
// during an IN_PROGRESS ride. This lets live user-app builds draw the ongoing
// polyline immediately after Start Ride even if the ambulance hasn't moved
// past the GPS distance filter yet.
func (h *RideHandler) publishOngoingDriverLocation(rideData *ride.Ride, driver *auth.Driver, callerID string) {
	if h.Realtime == nil || rideData == nil || driver == nil {
		return
	}
	if rideData.Status != ride.StatusInProgress || callerID != rideData.UserID {
		return
	}
	if driver.Location == nil || len(driver.Location.Coordinates) < 2 {
		return
	}
	lng, lat := driver.Location.Coordinates[0], driver.Location.Coordinates[1]
	if lat == 0 && lng == 0 {
		return
	}
	h.Realtime.PublishToRide(rideData.ID, websocket.EventLocationUpdate, map[string]float64{
		"lat": lat,
		"lng": lng,
	})
}

// liveDriverLocation returns the driver's current GPS fix from the realtime
// store. ok is false when the driver has no live position.
func (h *RideHandler) liveDriverLocation(driverID string) (lat, lng float64, ok bool) {
	if driverID == "" || h.Dispatcher == nil || h.Dispatcher.Matcher == nil || h.Dispatcher.Matcher.LocStore == nil {
		return 0, 0, false
	}
	lat, lng, err := h.Dispatcher.Matcher.LocStore.GetLocation(driverID)
	if err != nil || (lat == 0 && lng == 0) {
		return 0, 0, false
	}
	return lat, lng, true
}

// HandleGetUserDetails is used by the Driver App to get the user's info
func (h *RideHandler) HandleGetUserDetails(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RideID string `json:"ride_id" validate:"required"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	if !response.Validate(w, &req) {
		return
	}

	callerID, _ := r.Context().Value(middleware.UserIDKey).(string)
	callerRole, _ := r.Context().Value(middleware.UserRoleKey).(string)

	rideData, err := h.Dispatcher.RideStore.GetRideByID(r.Context(), req.RideID)
	if err != nil || rideData == nil {
		response.Error(w, "Ride not found", http.StatusNotFound)
		return
	}

	// A2: Only the ride's user, driver, or admin can view user PII
	if callerRole != "admin" && callerID != rideData.UserID && (rideData.DriverID == nil || callerID != *rideData.DriverID) {
		response.Error(w, "Forbidden: you do not own this ride", http.StatusForbidden)
		return
	}

	if !ids.IsValid(rideData.UserID) {
		response.Error(w, "Invalid user ID", http.StatusBadRequest)
		return
	}

	user, err := h.AuthStore.FindUserByID(r.Context(), rideData.UserID)
	if err != nil || user == nil {
		response.Error(w, "User not found", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(rideUserDetails{
		ID:     user.ID,
		Name:   user.Name,
		Mobile: user.Mobile,
	})
}

func (h *RideHandler) HandleRoutePreview(w http.ResponseWriter, r *http.Request) {
	var req struct {
		OriginLat float64 `json:"origin_lat" validate:"required,min=-90,max=90"`
		OriginLng float64 `json:"origin_lng" validate:"required,min=-180,max=180"`
		DestLat   float64 `json:"dest_lat" validate:"required,min=-90,max=90"`
		DestLng   float64 `json:"dest_lng" validate:"required,min=-180,max=180"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	if !response.Validate(w, &req) {
		return
	}

	// Cap upstream Google latency: one slow routing call must never wedge
	// every client polling ETAs on live ride screens.
	rctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	route, err := h.RouteClient.CalculateETA(rctx, req.OriginLat, req.OriginLng, req.DestLat, req.DestLng)
	if err != nil || route == nil {
		// Ride screens poll this endpoint for their ETA: degrading to a
		// straight-line estimate keeps them alive instead of leaving
		// "Calculating..." forever on a transient upstream failure.
		if err != nil {
			logger.Log.Warn().Err(err).Msg("route preview failed, serving straight-line fallback")
		}
		km := ride.HaversineKm(req.OriginLat, req.OriginLng, req.DestLat, req.DestLng) * 1.35
		route = &ride.Route{DistanceKm: km, DurationSeconds: int((km / 38.0) * 3600.0)}
	}

	coords := ride.DecodePolyline(route.Polyline)
	if len(coords) == 0 {
		coords = [][2]float64{{req.OriginLat, req.OriginLng}, {req.DestLat, req.DestLng}}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"distance_km":      route.DistanceKm,
		"duration_seconds": route.DurationSeconds,
		"polyline_coords":  coords,
	})
}

func (h *RideHandler) HandleFareEstimate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DistanceKm float64 `json:"distance_km" validate:"required,gt=0"`
		AmbTypeID  string  `json:"amb_type_id"`
		IsSOS      bool    `json:"is_sos"`
		PickupLat  float64 `json:"pickup_lat"`
		PickupLng  float64 `json:"pickup_lng"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	if !response.Validate(w, &req) {
		return
	}

	// If amb_type_id is provided, estimate for that type only
	if req.AmbTypeID != "" {
		ambType, err := h.AdminStore.GetAmbulanceTypeByID(r.Context(), req.AmbTypeID)
		if err != nil || ambType == nil {
			response.Error(w, "Ambulance type not found", http.StatusNotFound)
			return
		}

		effBase, pricingTiers, effShare, regionID := h.effectivePrice(r.Context(), req.PickupLat, req.PickupLng, ambType)

		base := h.PricingEngine.CalculateBaseAndDistanceFare(req.DistanceKm, effBase, pricingTiers)
		emgMult, nightMult := h.surcharges(r.Context())
		emergency := h.PricingEngine.CalculateEmergencySurcharge(base, req.IsSOS, emgMult)
		night := h.PricingEngine.CalculateNightSurcharge(base, time.Now(), nightMult)
		total := payment.RoundRupees(base + emergency + night)

		driverShare := payment.RoundRupees(total * effShare / 100.0)
		regionIDStr := ""
		if regionID != nil {
			regionIDStr = *regionID
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"region_id": regionIDStr,
			"estimates": []map[string]interface{}{
				{
					"amb_type_id":  ambType.ID,
					"name":         ambType.Name,
					"base_fare":    effBase,
					"total":        total,
					"driver_share": driverShare,
					"region_id":    regionIDStr,
				},
			},
		})
		return
	}

	// No amb_type_id — estimate for all types
	allTypes, err := h.AdminStore.ListAmbulanceTypes(r.Context())
	if err != nil {
		response.Error(w, "Failed to load ambulance types", http.StatusInternalServerError)
		return
	}

	type estimate struct {
		AmbTypeID   string  `json:"amb_type_id"`
		Name        string  `json:"name"`
		BaseFare    float64 `json:"base_fare"`
		Total       float64 `json:"total"`
		DriverShare float64 `json:"driver_share"`
	}
	estimates := make([]estimate, 0, len(allTypes))
	for _, ambType := range allTypes {
		ambType := ambType
		effBase, pricingTiers, effShare, _ := h.effectivePrice(r.Context(), req.PickupLat, req.PickupLng, &ambType)

		base := h.PricingEngine.CalculateBaseAndDistanceFare(req.DistanceKm, effBase, pricingTiers)
		emgMult, nightMult := h.surcharges(r.Context())
		emergency := h.PricingEngine.CalculateEmergencySurcharge(base, req.IsSOS, emgMult)
		night := h.PricingEngine.CalculateNightSurcharge(base, time.Now(), nightMult)
		total := payment.RoundRupees(base + emergency + night)

		driverShare := payment.RoundRupees(total * effShare / 100.0)

		estimates = append(estimates, estimate{
			AmbTypeID:   ambType.ID,
			Name:        ambType.Name,
			BaseFare:    effBase,
			Total:       total,
			DriverShare: driverShare,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"estimates": estimates,
	})
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
