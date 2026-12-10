package calling

import (
	"encoding/json"
	"errors"
	"time"
)

// CallType classifies the authorization rules and allowed media tracks for a call.
type CallType string

const (
	CallTypeRideVoice   CallType = "RIDE_VOICE"
	CallTypeTriageVideo CallType = "TRIAGE_VIDEO"
	CallTypeSOS         CallType = "SOS_CALL"
	CallTypeSupport     CallType = "SUPPORT"
)

// CallStatus represents the canonical state machine stored in call_sessions.
type CallStatus string

const (
	StatusInitiated    CallStatus = "INITIATED"
	StatusRinging      CallStatus = "RINGING"
	StatusActive       CallStatus = "ACTIVE"
	StatusDeclined  CallStatus = "DECLINED"
	StatusMissed    CallStatus = "MISSED"
	StatusEnded     CallStatus = "ENDED"
	StatusFailed    CallStatus = "FAILED"
)

const (
	EndReasonCallerCancelled = "caller_cancelled"
	EndReasonCallerHangup    = "caller_hangup"
	EndReasonCalleeHangup    = "callee_hangup"
	EndReasonRoomFinished    = "room_finished"
	EndReasonRideEnded       = "ride_ended"
	EndReasonNoAnswer        = "no_answer"
	EndReasonDeclined        = "callee_declined"
	EndReasonBusy            = "callee_busy"
	EndReasonAdminTerminated = "admin_terminated"
	EndReasonAccountDeleted  = "account_deleted"
)

const (
	ParticipantInvited  = "INVITED"
	ParticipantRinging  = "RINGING"
	ParticipantJoined   = "JOINED"
	ParticipantLeft     = "LEFT"
	ParticipantDeclined = "DECLINED"
	ParticipantKicked   = "KICKED"
)

var (
	ErrForbidden          = errors.New("forbidden for this call")
	ErrNotFound           = errors.New("call not found")
	ErrInvalidTransition  = errors.New("invalid call state transition")
	ErrCalleeBusy         = errors.New("recipient is already on another call")
	ErrCallerBusy         = errors.New("you already have an active call")
	ErrLiveKitDisabled    = errors.New("livekit calling is not configured")
	ErrRideNotCallable    = errors.New("ride is not in a callable state")
	ErrUnsupportedRequest = errors.New("invalid call parameters")
)

// DevicePushToken stores a device's dual push credentials (FCM + Apple PushKit VoIP).
type DevicePushToken struct {
	ID            string    `json:"id"`
	AccountRole   string    `json:"account_role"`
	AccountID     string    `json:"account_id"`
	DeviceID      string    `json:"device_id"`
	SessionID     string    `json:"session_id,omitempty"`
	Platform      string    `json:"platform"` // ios | android | web
	FCMToken      string    `json:"fcm_token,omitempty"`
	APNsVoIPToken string    `json:"apns_voip_token,omitempty"`
	APNsEnv       string    `json:"apns_env"` // production | sandbox
	VoIPEnabled   bool      `json:"voip_enabled"`
	IsActive      bool      `json:"is_active"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CallSession is the durable Postgres representation of a LiveKit voice/video call.
type CallSession struct {
	ID               string          `json:"call_id"`
	RideID           *string         `json:"ride_id,omitempty"`
	SafetyAlertID    *string         `json:"safety_alert_id,omitempty"`
	HospitalID       *string         `json:"hospital_id,omitempty"`
	RoomName         string          `json:"room_name"`
	LiveKitRoomSID   *string         `json:"livekit_room_sid,omitempty"`
	CallType         CallType        `json:"call_type"`
	InitiatorRole    string          `json:"initiator_role"`
	InitiatorID      *string         `json:"initiator_id,omitempty"`
	CalleeRole       string          `json:"callee_role"`
	CalleeID         *string         `json:"callee_id,omitempty"`
	Status           CallStatus      `json:"status"`
	EndReason        *string         `json:"end_reason,omitempty"`
	EgressID         *string         `json:"egress_id,omitempty"`
	RecordingURL     *string         `json:"recording_url,omitempty"`
	PSTNFallbackUsed bool            `json:"pstn_fallback_used"`
	InitiatedAt      time.Time       `json:"initiated_at"`
	RingingAt        *time.Time      `json:"ringing_at,omitempty"`
	AnsweredAt       *time.Time      `json:"answered_at,omitempty"`
	EndedAt          *time.Time      `json:"ended_at,omitempty"`
	DurationSeconds  int             `json:"duration_seconds"`
	Metadata         json.RawMessage `json:"metadata,omitempty"`
}

// CallParticipant tracks an individual participant's LiveKit identity and state.
type CallParticipant struct {
	ID              string     `json:"id"`
	CallID          string     `json:"call_id"`
	ParticipantRole string     `json:"participant_role"`
	ParticipantID   *string    `json:"participant_id,omitempty"`
	LiveKitIdentity string     `json:"livekit_identity"`
	DisplayName     string     `json:"display_name"`
	State           string     `json:"state"`
	CanPublishVideo bool       `json:"can_publish_video"`
	JoinedAt        *time.Time `json:"joined_at,omitempty"`
	LeftAt          *time.Time `json:"left_at,omitempty"`
}

// IsTerminal returns true if no further live media or state transitions are expected.
func (s CallStatus) IsTerminal() bool {
	switch s {
	case StatusDeclined, StatusMissed, StatusEnded, StatusFailed:
		return true
	default:
		return false
	}
}

// Identity returns a deterministic, non-PII LiveKit participant identity.
func Identity(role, id string) string {
	return role + ":" + id
}

// IsActiveParticipant returns true if (role, id) matches either initiator or callee
// (or any active admin/hospital pool member when applicable).
func (c *CallSession) IsParticipant(role, id, hospitalID string) bool {
	if role == "admin" && (c.CallType == CallTypeSOS || c.CallType == CallTypeSupport) {
		return true
	}
	if (role == "hospital_md" || role == "hospital_receptionist" || role == "hospital_staff") &&
		c.CallType == CallTypeTriageVideo && c.HospitalID != nil && hospitalID != "" && *c.HospitalID == hospitalID {
		return true
	}
	if c.InitiatorID != nil && *c.InitiatorID == id && c.InitiatorRole == role {
		return true
	}
	if c.CalleeID != nil && *c.CalleeID == id && c.CalleeRole == role {
		return true
	}
	return false
}
