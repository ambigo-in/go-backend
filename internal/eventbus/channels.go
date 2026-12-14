package eventbus

import "strings"

// Channel constants for EventBus pub/sub
const (
	ChannelRideRequested        = "ride:requested"
	ChannelRideDriverOffered    = "ride:driver_offered"
	ChannelRideWithdrawn        = "ride:withdrawn"
	ChannelRideAccepted         = "ride:accepted"
	ChannelRideArrived          = "ride:arrived"
	ChannelRideStarted          = "ride:started"
	ChannelRideCompleted        = "ride:completed"
	ChannelRideCancelled        = "ride:cancelled"
	ChannelAuthOTPRequested     = "auth:otp_requested"
	ChannelAuthUserRegistered   = "auth:user_registered"
	ChannelAuthUserLoggedIn     = "auth:user_logged_in"
	ChannelAuthDriverCreated    = "auth:driver_created"
	ChannelAuthDriverLoggedIn   = "auth:driver_logged_in"
	ChannelAuthDriverApproved   = "auth:driver_approved"
	ChannelAuthSessionReplaced  = "auth:session_replaced"
	ChannelAuthLoggedOut        = "auth:logged_out"
	ChannelAuthAccountDeleted   = "auth:account_deleted"
	ChannelPaymentCompleted     = "payment:completed"
	ChannelWalletWithdrawal     = "wallet:withdrawal"
	ChannelDriverLocationUpdate = "driver:location_updated"
	ChannelAdminAmbTypeCreated  = "admin:ambulance_type_created"
	ChannelAdminAmbTypeDeleted  = "admin:ambulance_type_deleted"
	ChannelAdminHospitalAdded   = "admin:hospital_added"
	ChannelAdminHospitalUpdated = "admin:hospital_updated"
	ChannelAdminHospitalDeleted = "admin:hospital_deleted"
	ChannelAdminOfferCreated    = "admin:offer_created"
	ChannelAdminOfferDeleted    = "admin:offer_deleted"
	ChannelAdminDriverRejected  = "admin:driver_rejected"
	ChannelAdminStaffCreated    = "admin:staff_created"
	ChannelAdminStaffUpdated    = "admin:staff_updated"
	ChannelAdminStaffToggled    = "admin:staff_toggled"
	ChannelAdminStaffDeleted    = "admin:staff_deleted"
	ChannelReferralCredited     = "referral:credited"
	ChannelSafetyStoppedWarn    = "safety:stopped_warning"
	ChannelSafetyStoppedAlarm   = "safety:stopped_emergency"
	// ChannelRideDestinationChanged is published when a hospital desk
	// declines a mid-ride patient and the ride is rerouted to the nearest
	// other hospital. The user must learn the new destination even with
	// the app in background (FCM) — no re-fetch required (full payload).
	ChannelRideDestinationChanged = "ride:destination_changed"
	// ChannelRideConditionUpdated is published when a patient condition level
	// is updated during an active ride (stable/serious/critical/worsening) by
	// the user or an assigned attendant. The SOS/condition queue and history
	// depend on this event (audit + analytics).
	ChannelRideConditionUpdated = "ride:condition_updated"
	// ChannelRideETAUpdate is published when canonical server-side ETA is computed
	// for an active ride.
	ChannelRideETAUpdate = "ride:eta_update"

	// Call signaling channels (LiveKit media + Centrifuge signaling)
	ChannelCallInvited      = "call:invited"
	ChannelCallStateChanged = "call:state_changed"
)

// RideETAUpdatePayload carries the canonical server-side ETA broadcast to watchers.
type RideETAUpdatePayload struct {
	RideID          string  `json:"ride_id"`
	DriverID        string  `json:"driver_id,omitempty"`
	Stage           string  `json:"stage"` // "en_route_pickup" | "at_pickup" | "en_route_hospital"
	RemainingSecs   int     `json:"remaining_seconds"`
	RemainingKm     float64 `json:"remaining_km"`
	HospitalETASecs int     `json:"hospital_eta_seconds,omitempty"`
	HospitalETAKm   float64 `json:"hospital_eta_km,omitempty"`
	IsTrafficAware  bool    `json:"is_traffic_aware"`
	RequestID       string  `json:"request_id,omitempty"`
}

// RideDestinationChangedPayload carries the complete new destination so the
// user app can update its screen without an extra detail fetch.
type RideDestinationChangedPayload struct {
	RideID       string  `json:"ride_id"`
	UserID       string  `json:"user_id"`
	DriverID     string  `json:"driver_id,omitempty"`
	HospitalID   string  `json:"hospital_id"`
	HospitalName string  `json:"hospital_name"`
	DropLat      float64 `json:"drop_lat"`
	DropLng      float64 `json:"drop_lng"`
	DropAddress  string  `json:"drop_address"`
	FromHospital string  `json:"from_hospital_id,omitempty"`
	Status       string  `json:"status,omitempty"`
	RequestID    string  `json:"request_id,omitempty"`
}

// RideConditionUpdatedPayload is published when a patient condition level is
// updated during an active ride by the user or an assigned attendant.
type RideConditionUpdatedPayload struct {
	RideID     string `json:"ride_id"`
	UserID     string `json:"user_id,omitempty"`
	DriverID   string `json:"driver_id,omitempty"`
	HospitalID string `json:"hospital_id,omitempty"`
	Level      string `json:"level"` // stable | serious | critical | worsening
	Severity   int    `json:"severity,omitempty"`
	Note       string `json:"note,omitempty"`
	Source     string `json:"source"` // user | attendant
	RequestID  string `json:"request_id,omitempty"`
}

// RideRequestedPayload is published when a user requests a ride
type RideRequestedPayload struct {
	RideID        string  `json:"ride_id"`
	UserID        string  `json:"user_id"`
	PickupLat     float64 `json:"pickup_lat"`
	PickupLng     float64 `json:"pickup_lng"`
	PickupAddress string  `json:"pickup_address"`
	DropoffLat    float64 `json:"dropoff_lat"`
	DropoffLng    float64 `json:"dropoff_lng"`
	DropAddress   string  `json:"drop_address"`
	AmbTypeID     string  `json:"amb_type_id"`
	HospitalID    string  `json:"hospital_id"`
	PaymentMode   string  `json:"payment_mode"`
	IsSOS         bool    `json:"is_sos"`
	Fare          float64 `json:"fare"`
	DriverShare   float64 `json:"driver_share"`
	DistanceKm    float64 `json:"distance_km"`
	RequestID     string  `json:"request_id,omitempty"`
}

// RideDriverOfferedPayload is published when a ride is offered to a specific driver
type RideDriverOfferedPayload struct {
	RideID              string  `json:"ride_id"`
	DriverID            string  `json:"driver_id"`
	UserID              string  `json:"user_id"`
	PickupLat           float64 `json:"pickup_lat"`
	PickupLng           float64 `json:"pickup_lng"`
	PickupAddress       string  `json:"pickup_address"`
	DropoffLat          float64 `json:"dropoff_lat"`
	DropoffLng          float64 `json:"dropoff_lng"`
	DropAddress         string  `json:"drop_address"`
	ETASeconds          int     `json:"eta_seconds"`
	PickupDistanceKm    float64 `json:"pickup_distance_km"`
	TripDistanceKm      float64 `json:"trip_distance_km"`
	TripDurationSeconds int     `json:"trip_duration_seconds,omitempty"`
	Fare                float64 `json:"fare"`
	DriverShare         float64 `json:"driver_share"`
	PaymentMode         string  `json:"payment_mode"`
	IsSOS               bool    `json:"is_sos"`
	AmbTypeID           string  `json:"amb_type_id,omitempty"`
	OfferedAt           string  `json:"offered_at,omitempty"`
	OfferExpiresIn      int     `json:"offer_expires_in,omitempty"`
	RequestID           string  `json:"request_id,omitempty"`
}

// RideWithdrawnPayload is published to losing drivers when a broadcast
// offer is won by someone else — their offer card must disappear.
type RideWithdrawnPayload struct {
	RideID    string `json:"ride_id"`
	DriverID  string `json:"driver_id"`
	RequestID string `json:"request_id,omitempty"`
}

// RideAcceptedPayload is published when a driver accepts a ride
type RideAcceptedPayload struct {
	RideID    string `json:"ride_id"`
	DriverID  string `json:"driver_id"`
	UserID    string `json:"user_id"`
	Status    string `json:"status"`
	RequestID string `json:"request_id,omitempty"`
}

// RideStatusChangedPayload is used for arrived, started status transitions
type RideStatusChangedPayload struct {
	RideID    string `json:"ride_id"`
	UserID    string `json:"user_id,omitempty"`
	DriverID  string `json:"driver_id,omitempty"`
	Status    string `json:"status"`
	RequestID string `json:"request_id,omitempty"`
}

// RideCompletedPayload is published when a ride is completed
type RideCompletedPayload struct {
	RideID      string  `json:"ride_id"`
	DriverID    string  `json:"driver_id"`
	UserID      string  `json:"user_id"`
	PaymentID   string  `json:"payment_id,omitempty"`
	PaymentMode string  `json:"payment_mode"`
	FinalAmount float64 `json:"final_amount"`
	DriverShare float64 `json:"driver_share"`
	DropAddress string  `json:"drop_address"`
	RequestID   string  `json:"request_id,omitempty"`
	// Fare-change transparency ("your price rose by X km").
	EstimatedAmount float64 `json:"estimated_amount,omitempty"`
	ExtraKm         float64 `json:"extra_km,omitempty"`
	FareReason      string  `json:"fare_reason,omitempty"`
	FareNote        string  `json:"fare_note,omitempty"`
}

// RideCancelledPayload is published when a ride is cancelled
type RideCancelledPayload struct {
	RideID         string   `json:"ride_id"`
	Reason         string   `json:"reason"`
	UserID         string   `json:"user_id,omitempty"`
	DriverID       string   `json:"driver_id,omitempty"`
	RequestID      string   `json:"request_id,omitempty"`
	AvailableTypes []string `json:"available_types,omitempty"`
}

// AuthOTPRequestedPayload is published when an OTP is sent
type AuthOTPRequestedPayload struct {
	Mobile    string `json:"mobile"`
	Role      string `json:"role"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthUserRegisteredPayload is published when a new user is created
type AuthUserRegisteredPayload struct {
	UserID    string `json:"user_id"`
	Mobile    string `json:"mobile"`
	Name      string `json:"name"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthUserLoggedInPayload is published when a user logs in
type AuthUserLoggedInPayload struct {
	UserID    string `json:"user_id"`
	Mobile    string `json:"mobile"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthDriverCreatedPayload is published when a new unverified driver is created
type AuthDriverCreatedPayload struct {
	DriverID  string `json:"driver_id"`
	Mobile    string `json:"mobile"`
	Name      string `json:"name"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthDriverLoggedInPayload is published when a driver logs in
type AuthDriverLoggedInPayload struct {
	DriverID  string `json:"driver_id"`
	Mobile    string `json:"mobile"`
	Role      string `json:"role"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthDriverApprovedPayload is published when an admin approves a driver
type AuthDriverApprovedPayload struct {
	DriverID  string `json:"driver_id"`
	Name      string `json:"name"`
	Mobile    string `json:"mobile"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthSessionReplacedPayload is published when a new login revokes an existing session
type AuthSessionReplacedPayload struct {
	UserID    string `json:"user_id"`
	Role      string `json:"role"`
	SessionID string `json:"session_id,omitempty"`
	Mobile    string `json:"mobile,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthLoggedOutPayload is published when a user or driver logs out
type AuthLoggedOutPayload struct {
	UserID    string `json:"user_id"`
	Role      string `json:"role"`
	Mobile    string `json:"mobile,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// AuthAccountDeletedPayload is published when an account is permanently deleted.
// Contains no PII (no mobile/name/email).
type AuthAccountDeletedPayload struct {
	UserID    string `json:"user_id"`
	Role      string `json:"role"`
	RequestID string `json:"request_id,omitempty"`
}

// PaymentCompletedPayload is published when a payment is processed
type PaymentCompletedPayload struct {
	PaymentID string  `json:"payment_id"`
	RideID    string  `json:"ride_id"`
	UserID    string  `json:"user_id"`
	DriverID  string  `json:"driver_id"`
	Amount    float64 `json:"amount"`
	Mode      string  `json:"mode"`
	RequestID string  `json:"request_id,omitempty"`
}

// WalletWithdrawalPayload is published when a driver initiates a withdrawal
type WalletWithdrawalPayload struct {
	DriverID  string  `json:"driver_id"`
	Amount    float64 `json:"amount"`
	Status    string  `json:"status"`
	RequestID string  `json:"request_id,omitempty"`
}

// DriverLocationUpdatePayload is published when a driver sends a GPS ping
type DriverLocationUpdatePayload struct {
	DriverID       string  `json:"driver_id"`
	DriverName     string  `json:"driver_name,omitempty"`
	Lat            float64 `json:"lat"`
	Lng            float64 `json:"lng"`
	RideID         string  `json:"ride_id,omitempty"`
	Status         string  `json:"status"`
	VehicleType    string  `json:"vehicle_type,omitempty"`
	UpdatedAt      string  `json:"updated_at"`
	StoppedSince   string  `json:"stopped_since,omitempty"`
	StoppedSeconds int64   `json:"stopped_seconds,omitempty"`
	StoppedStage   string  `json:"stopped_stage,omitempty"`
	RequestID      string  `json:"request_id,omitempty"`
}

// AdminAmbTypePayload is published for ambulance type CRUD events
type AdminAmbTypePayload struct {
	AmbTypeID string `json:"amb_type_id"`
	Name      string `json:"name,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// AdminHospitalPayload is published for hospital CRUD events
type AdminHospitalPayload struct {
	HospitalID string `json:"hospital_id"`
	Name       string `json:"name,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
}

// AdminOfferPayload is published for offer CRUD events
type AdminOfferPayload struct {
	OfferID     string `json:"offer_id"`
	Description string `json:"description,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
}

// AdminDriverRejectedPayload is published when an admin rejects a driver
type AdminDriverRejectedPayload struct {
	DriverID  string `json:"driver_id"`
	RequestID string `json:"request_id,omitempty"`
}

// AdminStaffPayload is published for staff/admin CRUD events
type AdminStaffPayload struct {
	AdminID   string `json:"admin_id"`
	Username  string `json:"username"`
	Name      string `json:"name"`
	Role      string `json:"role"`
	Action    string `json:"action"` // created, updated, toggled, deleted
	ActorID   string `json:"actor_id,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// ReferralCreditedPayload is published when a referral reward is credited
type ReferralCreditedPayload struct {
	RecordID      string  `json:"record_id"`
	RecipientID   string  `json:"recipient_id"`
	RecipientRole string  `json:"recipient_role"` // "user" or "driver"
	Amount        float64 `json:"amount"`
	Reason        string  `json:"reason"` // "signup_referral", "ride_threshold_met", "welcome_bonus"
	RequestID     string  `json:"request_id,omitempty"`
}

// SafetyStoppedWarningPayload is published when an IN_PROGRESS ride
// (excluding auto/bike/cab, SOS included) stays within the move threshold
// for 3 minutes. Stage 1: nudge the driver only.
type SafetyStoppedWarningPayload struct {
	RideID         string  `json:"ride_id"`
	DriverID       string  `json:"driver_id"`
	UserID         string  `json:"user_id,omitempty"`
	Lat            float64 `json:"lat"`
	Lng            float64 `json:"lng"`
	StoppedMinutes int     `json:"stopped_minutes"`
	AmbType        string  `json:"amb_type,omitempty"`
	AmbTypeName    string  `json:"amb_type_name,omitempty"`
	DriverName     string  `json:"driver_name,omitempty"`
	DriverMobile   string  `json:"driver_mobile,omitempty"`
	RideRef        string  `json:"ride_ref,omitempty"`
	RequestID      string  `json:"request_id,omitempty"`
}

// SafetyStoppedEmergencyPayload is published when the same stop reaches
// 5 minutes total. Stage 2: emergency flag is escalated (no-op if already
// SOS) and admins are notified with actionable contact details.
type SafetyStoppedEmergencyPayload struct {
	RideID         string  `json:"ride_id"`
	DriverID       string  `json:"driver_id"`
	UserID         string  `json:"user_id,omitempty"`
	Lat            float64 `json:"lat"`
	Lng            float64 `json:"lng"`
	StoppedMinutes int     `json:"stopped_minutes"`
	AmbType        string  `json:"amb_type,omitempty"`
	AmbTypeName    string  `json:"amb_type_name,omitempty"`
	DriverName     string  `json:"driver_name,omitempty"`
	DriverMobile   string  `json:"driver_mobile,omitempty"`
	RideRef        string  `json:"ride_ref,omitempty"`
	RequestID      string  `json:"request_id,omitempty"`
}

// CallSignalPayload carries Centrifuge/WS/Push call-signaling transitions so
// callers, callees, and hospital/ops desks synchronize immediately without exposing PII.
type CallSignalPayload struct {
	CallID         string `json:"call_id"`
	RoomName       string `json:"room_name"`
	CallType       string `json:"call_type"`
	Status         string `json:"status"`
	EndReason      string `json:"end_reason,omitempty"`
	RideID         string `json:"ride_id,omitempty"`
	HospitalID     string `json:"hospital_id,omitempty"`
	SafetyAlertID  string `json:"safety_alert_id,omitempty"`
	InitiatorRole  string `json:"initiator_role"`
	InitiatorID    string `json:"initiator_id"`
	InitiatorLabel string `json:"initiator_label,omitempty"`
	CalleeRole     string `json:"callee_role"`
	CalleeID       string `json:"callee_id,omitempty"`
	CalleeLabel     string   `json:"callee_label,omitempty"`
	CanPublishVideo bool     `json:"can_publish_video"`
	TargetStaffIDs  []string `json:"target_staff_ids,omitempty"`
	RequestID       string   `json:"request_id,omitempty"`
}

// ShortRideRef returns the last 6 alphanumeric chars of a ride UUID,
// uppercase, for human reference ("quote trip 3F2A29 on a call").
func ShortRideRef(rideID string) string {
	var b strings.Builder
	for _, r := range rideID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	s := strings.ToUpper(b.String())
	if len(s) <= 6 {
		return s
	}
	return s[len(s)-6:]
}

// CanonicalEventName converts a channel name to its underscore event name
// ("ride:driver_offered" -> "ride_driver_offered"). Single source of truth
// for the envelope's _event field so every sink logs the same event name.
func CanonicalEventName(channel string) string {
	return strings.ReplaceAll(channel, ":", "_")
}

// AnalyticsChannels lists the channels whose events belong in the analytics
// stream (Axiom today, BigQuery next). Excludes driver:location_updated by
// policy (~1 ping per 3s per driver would flood the stream; location data
// lives in the H3 store). Subscribers must not maintain their own list —
// use this one so coverage cannot drift.
func AnalyticsChannels() []string {
	return []string{
		ChannelRideRequested, ChannelRideDriverOffered, ChannelRideWithdrawn,
		ChannelRideAccepted, ChannelRideArrived, ChannelRideStarted,
		ChannelRideCompleted, ChannelRideCancelled,
		ChannelRideDestinationChanged, ChannelRideConditionUpdated,
		ChannelAuthOTPRequested, ChannelAuthUserRegistered, ChannelAuthUserLoggedIn,
		ChannelAuthDriverCreated, ChannelAuthDriverLoggedIn, ChannelAuthDriverApproved,
		ChannelAuthSessionReplaced, ChannelAuthLoggedOut, ChannelAuthAccountDeleted,
		ChannelPaymentCompleted, ChannelWalletWithdrawal,
		ChannelAdminAmbTypeCreated, ChannelAdminAmbTypeDeleted,
		ChannelAdminHospitalAdded, ChannelAdminHospitalUpdated, ChannelAdminHospitalDeleted,
		ChannelAdminOfferCreated, ChannelAdminOfferDeleted,
		ChannelAdminDriverRejected,
		ChannelAdminStaffCreated, ChannelAdminStaffUpdated,
		ChannelAdminStaffToggled, ChannelAdminStaffDeleted,
		ChannelReferralCredited,
		ChannelSafetyStoppedWarn, ChannelSafetyStoppedAlarm,
		ChannelCallInvited, ChannelCallStateChanged,
	}
}
