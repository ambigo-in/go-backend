package realtime

import (
	"encoding/json"

	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/websocket"
)

// CentrifugeNotifier subscribes to the application EventBus and publishes events
// into the embedded Centrifuge Hub channels while preserving exact JSON envelopes
// used by the Ambigo mobile apps.
type CentrifugeNotifier struct {
	hub      *Hub
	locStore *location.MemoryStore
}

// NewCentrifugeNotifier constructs a Centrifuge EventBus subscriber.
func NewCentrifugeNotifier(hub *Hub, locStore *location.MemoryStore) *CentrifugeNotifier {
	return &CentrifugeNotifier{
		hub:      hub,
		locStore: locStore,
	}
}

// SubscribeTo registers EventBus handlers that mirror WSNotifier onto Centrifuge channels.
func (n *CentrifugeNotifier) SubscribeTo(bus *eventbus.InMemoryBus) {
	if n == nil || n.hub == nil || bus == nil {
		return
	}
	bus.Subscribe(eventbus.ChannelRideDriverOffered, n.handleRideDriverOffered)
	bus.Subscribe(eventbus.ChannelRideWithdrawn, n.handleRideWithdrawn)
	bus.Subscribe(eventbus.ChannelRideAccepted, n.handleRideAccepted)
	bus.Subscribe(eventbus.ChannelRideArrived, n.handleRideStatusChanged)
	bus.Subscribe(eventbus.ChannelRideStarted, n.handleRideStatusChanged)
	bus.Subscribe(eventbus.ChannelRideCompleted, n.handleRideCompleted)
	bus.Subscribe(eventbus.ChannelRideCancelled, n.handleRideCancelled)
	bus.Subscribe(eventbus.ChannelDriverLocationUpdate, n.handleDriverLocationUpdate)
	bus.Subscribe(eventbus.ChannelRideETAUpdate, n.handleRideETAUpdate)
	bus.Subscribe(eventbus.ChannelAuthSessionReplaced, n.handleSessionReplaced)
	bus.Subscribe(eventbus.ChannelAuthLoggedOut, n.handleLoggedOut)
	bus.Subscribe(eventbus.ChannelSafetyStoppedWarn, n.handleSafetyStoppedWarn)
	bus.Subscribe(eventbus.ChannelSafetyStoppedAlarm, n.handleSafetyStoppedAlarm)
	activityChannels := []string{
		eventbus.ChannelRideRequested, eventbus.ChannelRideAccepted,
		eventbus.ChannelRideArrived, eventbus.ChannelRideStarted,
		eventbus.ChannelRideCompleted, eventbus.ChannelRideCancelled,
		eventbus.ChannelRideDestinationChanged, eventbus.ChannelRideConditionUpdated,
		eventbus.ChannelSafetyStoppedWarn, eventbus.ChannelSafetyStoppedAlarm,
	}
	for _, channel := range activityChannels {
		bus.Subscribe(channel, n.handleAdminActivity)
	}

	approvalChannels := []string{
		eventbus.ChannelAuthDriverCreated,
		eventbus.ChannelAuthDriverApproved,
		eventbus.ChannelAdminDriverRejected,
	}
	for _, channel := range approvalChannels {
		bus.Subscribe(channel, n.handleApprovalQueueUpdated)
	}
	bus.Subscribe(eventbus.ChannelCallInvited, n.handleCallSignal)
	bus.Subscribe(eventbus.ChannelCallStateChanged, n.handleCallSignal)
}

func (n *CentrifugeNotifier) handleSessionReplaced(payload []byte) {
	var p eventbus.AuthSessionReplacedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "auth:session_replaced").Msg("Centrifuge unmarshal error")
		return
	}
	n.hub.SetCurrentSession(p.Role, p.UserID, p.SessionID)
}

func (n *CentrifugeNotifier) handleLoggedOut(payload []byte) {
	var p eventbus.AuthLoggedOutPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "auth:logged_out").Msg("Centrifuge unmarshal error")
		return
	}
	n.hub.SetCurrentSession(p.Role, p.UserID, "")
}

func (n *CentrifugeNotifier) handleRideDriverOffered(payload []byte) {
	var p eventbus.RideDriverOfferedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "ride:driver_offered").Msg("Centrifuge unmarshal error")
		return
	}
	msg := map[string]interface{}{
		"ride_id":               p.RideID,
		"user_id":               p.UserID,
		"pickup_lat":            p.PickupLat,
		"pickup_lng":            p.PickupLng,
		"pickup_address":        p.PickupAddress,
		"dropoff_lat":           p.DropoffLat,
		"dropoff_lng":           p.DropoffLng,
		"drop_address":          p.DropAddress,
		"eta_seconds":           p.ETASeconds,
		"distance_km":           p.TripDistanceKm,
		"pickup_distance_km":    p.PickupDistanceKm,
		"trip_duration_seconds": p.TripDurationSeconds,
		"fare":                  p.Fare,
		"cost":                  p.DriverShare,
		"payment_mode":          p.PaymentMode,
		"is_sos":                p.IsSOS,
		"amb_type_id":           p.AmbTypeID,
		"offered_at":            p.OfferedAt,
		"offer_expires_in":      p.OfferExpiresIn,
	}
	n.hub.PublishToDriver(p.DriverID, websocket.EventRideRequested, msg)
}

func (n *CentrifugeNotifier) handleRideWithdrawn(payload []byte) {
	var p eventbus.RideWithdrawnPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "ride:withdrawn").Msg("Centrifuge unmarshal error")
		return
	}
	n.hub.PublishToDriver(p.DriverID, "RIDE_WITHDRAWN", map[string]interface{}{
		"ride_id": p.RideID,
	})
}

func (n *CentrifugeNotifier) handleRideAccepted(payload []byte) {
	var p eventbus.RideAcceptedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "ride:accepted").Msg("Centrifuge unmarshal error")
		return
	}
	n.broadcastFleetStatus(p.DriverID)
	msg := map[string]string{
		"ride_id":   p.RideID,
		"driver_id": p.DriverID,
		"status":    p.Status,
	}
	n.hub.PublishToUser(p.UserID, websocket.EventRideUpdate, msg)
	n.hub.PublishToRide(p.RideID, websocket.EventRideUpdate, msg)
}

func (n *CentrifugeNotifier) handleRideStatusChanged(payload []byte) {
	var p eventbus.RideStatusChangedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "ride:status").Msg("Centrifuge unmarshal error")
		return
	}
	msg := map[string]string{
		"ride_id": p.RideID,
		"status":  p.Status,
	}
	n.hub.PublishToRide(p.RideID, websocket.EventRideUpdate, msg)
}

func (n *CentrifugeNotifier) handleRideCompleted(payload []byte) {
	var p eventbus.RideCompletedPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "ride:completed").Msg("Centrifuge unmarshal error")
		return
	}
	n.broadcastFleetStatus(p.DriverID)
	msg := map[string]interface{}{
		"ride_id":          p.RideID,
		"status":           "COMPLETED",
		"amount":           p.FinalAmount,
		"payment_id":       p.PaymentID,
		"payment_mode":     p.PaymentMode,
		"estimated_amount": p.EstimatedAmount,
		"extra_km":         p.ExtraKm,
		"fare_reason":      p.FareReason,
		"fare_note":        p.FareNote,
	}
	n.hub.PublishToRide(p.RideID, websocket.EventRideUpdate, msg)
	n.hub.PublishToUser(p.UserID, websocket.EventRideUpdate, msg)
}

func (n *CentrifugeNotifier) handleRideCancelled(payload []byte) {
	var p eventbus.RideCancelledPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "ride:cancelled").Msg("Centrifuge unmarshal error")
		return
	}
	if p.DriverID != "" {
		n.broadcastFleetStatus(p.DriverID)
	}
	msg := map[string]interface{}{
		"ride_id": p.RideID,
		"status":  "CANCELLED",
	}
	if p.Reason == "no_drivers" || p.Reason == "all_drivers_exhausted" {
		types := p.AvailableTypes
		if types == nil {
			types = []string{}
		}
		msg["available_types"] = types
		n.hub.PublishToUser(p.UserID, websocket.EventError, map[string]interface{}{
			"message":         "All nearby drivers are busy. Please try again.",
			"available_types": types,
		})
	}
	n.hub.PublishToRide(p.RideID, websocket.EventRideUpdate, msg)
	// Also deliver to the user's personal channel so a backgrounded or mid-handoff
	// user receives cancellation immediately even before joining ride:<id>.
	if p.UserID != "" {
		n.hub.PublishToUser(p.UserID, websocket.EventRideUpdate, msg)
	}
}

func (n *CentrifugeNotifier) handleRideETAUpdate(payload []byte) {
	var p eventbus.RideETAUpdatePayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "ride:eta_update").Msg("Centrifuge unmarshal error")
		return
	}
	n.hub.PublishToRide(p.RideID, websocket.EventRideETAUpdate, p)
}

func (n *CentrifugeNotifier) handleDriverLocationUpdate(payload []byte) {
	var p eventbus.DriverLocationUpdatePayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "driver:location").Msg("Centrifuge unmarshal error")
		return
	}
	if p.RideID != "" {
		n.hub.PublishToRide(p.RideID, websocket.EventLocationUpdate, map[string]float64{
			"lat": p.Lat,
			"lng": p.Lng,
		})
	}
	adminUpdate := map[string]interface{}{
		"driver_id":    p.DriverID,
		"driver_name":  p.DriverName,
		"lat":          p.Lat,
		"lng":          p.Lng,
		"ride_id":      p.RideID,
		"status":       p.Status,
		"vehicle_type": p.VehicleType,
		"updated_at":   p.UpdatedAt,
	}
	if p.StoppedSince != "" {
		adminUpdate["stopped_state"] = map[string]interface{}{
			"ride_id":         p.RideID,
			"driver_id":       p.DriverID,
			"stopped_since":   p.StoppedSince,
			"stopped_seconds": p.StoppedSeconds,
			"stage":           p.StoppedStage,
		}
	}
	n.hub.PublishToAdmin("fleet", websocket.EventFleetLocation, adminUpdate)
}

func (n *CentrifugeNotifier) broadcastFleetStatus(driverID string) {
	if n.locStore == nil || driverID == "" {
		return
	}
	if driver, ok := n.locStore.FleetDriver(driverID); ok {
		n.hub.PublishToAdmin("fleet", websocket.EventFleetStatus, driver)
	}
}

func (n *CentrifugeNotifier) handleAdminActivity(payload []byte) {
	var event map[string]interface{}
	if err := json.Unmarshal(payload, &event); err != nil {
		return
	}
	channel, _ := event["_channel"].(string)
	eventType, _ := event["_event"].(string)
	createdAt, _ := event["_ts"].(string)
	delete(event, "_channel")
	delete(event, "_event")
	delete(event, "_ts")
	delete(event, "_request_id")
	delete(event, "request_id")
	n.hub.PublishToAdmin("activity", websocket.EventAdminActivity, map[string]interface{}{
		"event_type": eventType,
		"channel":    channel,
		"payload":    event,
		"created_at": createdAt,
	})
}

func (n *CentrifugeNotifier) handleApprovalQueueUpdated(payload []byte) {
	var event map[string]interface{}
	if err := json.Unmarshal(payload, &event); err != nil {
		return
	}
	channel, _ := event["_channel"].(string)
	eventType, _ := event["_event"].(string)
	createdAt, _ := event["_ts"].(string)
	n.hub.PublishToAdmin("approvals", "APPROVAL_QUEUE_UPDATED", map[string]interface{}{
		"event_type": eventType,
		"channel":    channel,
		"created_at": createdAt,
	})
}

func (n *CentrifugeNotifier) handleSafetyStoppedWarn(payload []byte) {
	var p eventbus.SafetyStoppedWarningPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "safety:stopped_warning").Msg("Centrifuge unmarshal error")
		return
	}
	n.hub.PublishToDriver(p.DriverID, "STOPPED_WARNING", map[string]interface{}{
		"ride_id":         p.RideID,
		"ride_ref":        p.RideRef,
		"stopped_minutes": p.StoppedMinutes,
		"lat":             p.Lat,
		"lng":             p.Lng,
		"amb_type_name":   p.AmbTypeName,
	})
}

func (n *CentrifugeNotifier) handleSafetyStoppedAlarm(payload []byte) {
	var p eventbus.SafetyStoppedEmergencyPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Str("channel", "safety:stopped_emergency").Msg("Centrifuge unmarshal error")
		return
	}
	msg := map[string]interface{}{
		"ride_id":         p.RideID,
		"ride_ref":        p.RideRef,
		"driver_id":       p.DriverID,
		"driver_name":     p.DriverName,
		"driver_mobile":   p.DriverMobile,
		"amb_type_name":   p.AmbTypeName,
		"reason":          "stopped_vehicle",
		"stopped_minutes": p.StoppedMinutes,
		"lat":             p.Lat,
		"lng":             p.Lng,
	}
	n.hub.PublishToRide(p.RideID, websocket.EventSOSAlert, msg)
	n.hub.PublishToDriver(p.DriverID, websocket.EventSOSAlert, msg)
	n.hub.PublishToAdmin("safety", websocket.EventSOSAlert, msg)
}

func (n *CentrifugeNotifier) handleCallSignal(payload []byte) {
	var p eventbus.CallSignalPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		logger.Log.Error().Err(err).Msg("Centrifuge call signal unmarshal error")
		return
	}
	msgType := websocket.CallSignalEventType(p.Status, p.EndReason)
	if msgType == "" {
		return
	}
	publishEntity := func(role, id string) {
		switch role {
		case "user", "attendant":
			n.hub.PublishToUser(id, msgType, p)
		case "driver", "unvrf_driver":
			n.hub.PublishToDriver(id, msgType, p)
		case "admin":
			n.hub.PublishToAdmin("safety", msgType, p)
		}
	}
	publishEntity(p.InitiatorRole, p.InitiatorID)
	if p.CalleeID != "" {
		publishEntity(p.CalleeRole, p.CalleeID)
	} else if p.CalleeRole == "admin" {
		n.hub.PublishToAdmin("safety", msgType, p)
	}
	if p.HospitalID != "" && p.CallType == "TRIAGE_VIDEO" {
		n.hub.PublishToHospital(p.HospitalID, msgType, p)
	}
	if p.RideID != "" {
		n.hub.PublishToRide(p.RideID, msgType, p)
	}
}
