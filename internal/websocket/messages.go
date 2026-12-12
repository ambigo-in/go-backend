package websocket

import "encoding/json"

// Event types
const (
	EventLocationUpdate     = "LOCATION_UPDATE"
	EventWatchRide          = "WATCH_RIDE"
	EventRideUpdate         = "RIDE_UPDATE"
	EventRideRequested      = "RIDE_REQUESTED"
	EventRideAccepted       = "RIDE_ACCEPTED"
	EventRideDeclined       = "RIDE_DECLINED"
	EventSOSAlert           = "SOS_ALERT"
	EventFleetLocation      = "FLEET_LOCATION_UPDATE"
	EventFleetStatus        = "FLEET_STATUS_UPDATE"
	EventAdminActivity      = "ADMIN_ACTIVITY"
	EventSafetyAlertUpdated = "SAFETY_ALERT_UPDATED"
	EventError              = "ERROR"
	// Hospital decline auto-reroute (mid-ride destination change).
	EventDestinationChanged = "DESTINATION_CHANGED"
	EventRideReassignedAway = "RIDE_REASSIGNED_AWAY"
	EventNewIncoming        = "NEW_INCOMING"
	EventRideETAUpdate      = "RIDE_ETA_UPDATE"
	EventRideChatMessage    = "RIDE_CHAT_MESSAGE"

	// Call signaling events (LiveKit + Centrifuge/WS)
	EventCallInvite       = "CALL_INVITE"
	EventCallRinging      = "CALL_RINGING"
	EventCallAccepted     = "CALL_ACCEPTED"
	EventCallDeclined     = "CALL_DECLINED"
	EventCallCancelled = "CALL_CANCELLED"
	EventCallEnded     = "CALL_ENDED"
)

// BaseMessage is the generic envelope for all websocket communications
type BaseMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// LocationUpdatePayload is sent by drivers continuously
type LocationUpdatePayload struct {
	Lat float64 `json:"lat"`
	Lng float64 `json:"lng"`
}

// RideRequestedPayload is broadcast to nearby drivers
type RideRequestedPayload struct {
	RideID     string  `json:"ride_id"`
	PickupLat  float64 `json:"pickup_lat"`
	PickupLng  float64 `json:"pickup_lng"`
	DropoffLat float64 `json:"dropoff_lat"`
	DropoffLng float64 `json:"dropoff_lng"`
	ETASeconds int     `json:"eta_seconds"`
	DistanceKm float64 `json:"distance_km"`
	Fare       float64 `json:"fare"`
}

// CallSignalEventType maps canonical call_sessions status + end_reason to WS/Centrifuge event types.
func CallSignalEventType(status, endReason string) string {
	switch status {
	case "INITIATED":
		return EventCallInvite
	case "RINGING":
		return EventCallRinging
	case "ACTIVE":
		return EventCallAccepted
	case "DECLINED":
		return EventCallDeclined
	case "ENDED":
		if endReason == "caller_cancelled" {
			return EventCallCancelled
		}
		return EventCallEnded
	case "MISSED", "FAILED":
		return EventCallEnded
	default:
		return ""
	}
}

// ErrorPayload is sent to the client if something goes wrong
type ErrorPayload struct {
	Message string `json:"message"`
}
