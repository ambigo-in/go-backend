package calling

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/ids"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/metrics"
	"ambigo-backend/internal/ride"
	"github.com/google/uuid"
	"github.com/livekit/protocol/livekit"
)

// CallStore defines durable persistence needed by calling.Service.
type CallStore interface {
	UpsertDevicePushToken(ctx context.Context, tok DevicePushToken) error
	ListActivePushTokens(ctx context.Context, role, accountID string) ([]DevicePushToken, error)
	DisableVoIPToken(ctx context.Context, id string) error
	HasActiveCall(ctx context.Context, role, accountID string) (bool, error)
	CreateCallSession(ctx context.Context, sess *CallSession, participants []CallParticipant) error
	GetCallByID(ctx context.Context, callID string) (*CallSession, error)
	GetCallByRoomName(ctx context.Context, roomName string) (*CallSession, error)
	TransitionCallStatus(ctx context.Context, callID string, fromStatuses []CallStatus, toStatus CallStatus, endReason *string, pstnFallback bool) (*CallSession, error)
	UpdateCallRoomSID(ctx context.Context, callID, roomSID string) error
	UpdateParticipantState(ctx context.Context, callID, identity, state string) error
	UpsertParticipantState(ctx context.Context, callID, role, participantID, identity, displayName, state string, canVideo bool) error
	CountJoinedParticipants(ctx context.Context, callID string) (int, error)
	GetActiveCallsForEntity(ctx context.Context, role, accountID, hospitalID string) ([]CallSession, error)
	ListCallsByRide(ctx context.Context, rideID string) ([]CallSession, error)
	ListExpiredRingingCalls(ctx context.Context, maxAge time.Duration) ([]CallSession, error)
	ListActiveRideCalls(ctx context.Context, rideID string) ([]CallSession, error)
	RecordWebhookEvent(ctx context.Context, eventID, eventType, roomName string) (bool, error)
	DeactivateOtherDeviceTokens(ctx context.Context, role, accountID, keepSessionID string) error
	DeactivatePushTokensByAccount(ctx context.Context, role, accountID string) error
}

type RideLookup interface {
	GetRideByID(ctx context.Context, rideID string) (*ride.Ride, error)
}

type AccountLookup interface {
	FindUserByID(ctx context.Context, id string) (*auth.User, error)
	FindDriverByID(ctx context.Context, id string) (*auth.Driver, error)
	FindAmbulanceAttendantByID(ctx context.Context, id string) (*auth.AmbulanceAttendant, error)
	FindHospitalMDByID(ctx context.Context, id string) (*auth.HospitalMD, error)
	FindHospitalMDByHospitalID(ctx context.Context, hospitalID string) (*auth.HospitalMD, error)
	FindHospitalReceptionistByID(ctx context.Context, id string) (*auth.HospitalReceptionist, error)
	GetUserFCMToken(ctx context.Context, userID string) (*string, error)
	GetDriverFCMToken(ctx context.Context, driverID string) (*string, error)
}

type HospitalStaffLister interface {
	ListReceptionistsByHospital(ctx context.Context, hospitalID string) ([]auth.HospitalReceptionist, error)
}

type HospitalLookup interface {
	FindByID(ctx context.Context, id string) (*admin.Hospital, error)
}

type PresenceChecker interface {
	IsConnected(role, id string) bool
}

// PushSender abstracts Firebase data wakes for Android/iOS background dismissal.
type PushSender interface {
	SendDataMessage(ctx context.Context, token string, data map[string]string) error
}

type ServiceConfig struct {
	RingTimeout   time.Duration
	PostRideGrace time.Duration
	TokenTTL      time.Duration
}

type Service struct {
	store     CallStore
	livekit   RoomController
	voip      VoIPPusher
	push      PushSender
	bus       *eventbus.InMemoryBus
	rides     RideLookup
	accounts  AccountLookup
	hospitals HospitalLookup
	presence    PresenceChecker
	cfg         ServiceConfig
	triageLocks sync.Map // map[rideID string]*sync.Mutex
}

func (s *Service) lockRideTriage(rideID string) func() {
	v, _ := s.triageLocks.LoadOrStore(rideID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func NewService(
	store CallStore,
	lk RoomController,
	voip VoIPPusher,
	push PushSender,
	bus *eventbus.InMemoryBus,
	rides RideLookup,
	accounts AccountLookup,
	hospitals HospitalLookup,
	presence PresenceChecker,
	cfg ServiceConfig,
) *Service {
	if cfg.RingTimeout <= 0 {
		cfg.RingTimeout = 30 * time.Second
	}
	if cfg.PostRideGrace <= 0 {
		cfg.PostRideGrace = 15 * time.Minute
	}
	if cfg.TokenTTL <= 0 {
		cfg.TokenTTL = 15 * time.Minute
	}
	return &Service{
		store:     store,
		livekit:   lk,
		voip:      voip,
		push:      push,
		bus:       bus,
		rides:     rides,
		accounts:  accounts,
		hospitals: hospitals,
		presence:  presence,
		cfg:       cfg,
	}
}

type InitiateInput struct {
	CallType      CallType
	RideID        string
	SafetyAlertID string
	HospitalID    string
	CalleeRole    string
	CalleeID      string
	InitiatorRole string
	InitiatorID   string
	HospitalCtxID string
	RequestID     string
}

type InitiateResult struct {
	CallID          string     `json:"call_id"`
	RoomName        string     `json:"room_name"`
	LiveKitURL      string     `json:"livekit_url"`
	Token           string     `json:"token"`
	CallType        CallType   `json:"call_type"`
	Status          CallStatus `json:"status"`
	CalleeLabel     string     `json:"callee_display_name"`
	CanPublishVideo bool       `json:"can_publish_video"`
	RideID          string     `json:"ride_id,omitempty"`
}

type AcceptResult struct {
	CallID          string     `json:"call_id"`
	RoomName        string     `json:"room_name"`
	LiveKitURL      string     `json:"livekit_url"`
	Token           string     `json:"token"`
	CallType        CallType   `json:"call_type"`
	Status          CallStatus `json:"status"`
	CallerLabel     string     `json:"caller_display_name"`
	CanPublishVideo bool       `json:"can_publish_video"`
	RideID          string     `json:"ride_id,omitempty"`
}

type partyDetails struct {
	role           string
	id             string
	displayName    string
	hospitalID     string
	targetStaffIDs []string
}

// SetPresenceChecker wires Centrifuge live connection presence after Hub initialization.
func (s *Service) SetPresenceChecker(p PresenceChecker) {
	s.presence = p
}

// RegisterDeviceTokens upserts a device's dual push tokens (FCM + iOS PushKit VoIP).
func (s *Service) RegisterDeviceTokens(ctx context.Context, tok DevicePushToken) error {
	return s.store.UpsertDevicePushToken(ctx, tok)
}

func (s *Service) InitiateCall(ctx context.Context, in InitiateInput) (*InitiateResult, error) {
	if s.livekit == nil || !s.livekit.Enabled() {
		return nil, ErrLiveKitDisabled
	}
	if in.InitiatorID == "" || in.InitiatorRole == "" {
		return nil, ErrForbidden
	}

	callerParty, calleeParty, hospitalID, canVideo, err := s.resolveParties(ctx, in)
	if err != nil {
		return nil, err
	}

	if in.CallType == CallTypeTriageVideo && in.RideID != "" {
		unlock := s.lockRideTriage(in.RideID)
		defer unlock()

		if existingCalls, listErr := s.store.ListActiveRideCalls(ctx, in.RideID); listErr == nil {
			for i := range existingCalls {
				ex := &existingCalls[i]
				if ex.CallType != CallTypeTriageVideo || ex.Status.IsTerminal() {
					continue
				}
				if s.reconcileSessionIfStale(ctx, ex) {
					continue
				}
				if !s.isActorParticipant(ctx, ex, callerParty.role, callerParty.id, hospitalID) {
					continue
				}
				// Simultaneous glare or 3rd-party join (e.g. Hospital MD joining ongoing Paramedic+Staff call):
				// mint a fresh token for the existing active LiveKit room instead of rejecting or creating a second room.
				callerIdentity := Identity(callerParty.role, callerParty.id)
				if ex.InitiatorRole == callerParty.role && ex.InitiatorID != nil && *ex.InitiatorID == callerParty.id {
					_ = s.store.UpsertParticipantState(ctx, ex.ID, callerParty.role, callerParty.id, callerIdentity, callerParty.displayName, ParticipantJoined, canVideo)
					tok, tErr := s.livekit.MintToken(ex.RoomName, callerIdentity, callerParty.displayName, canVideo, s.cfg.TokenTTL)
					if tErr != nil {
						return nil, tErr
					}
					return &InitiateResult{
						CallID:          ex.ID,
						RoomName:        ex.RoomName,
						LiveKitURL:      s.livekit.ClientURL(),
						Token:           tok,
						CallType:        ex.CallType,
						Status:          ex.Status,
						CalleeLabel:     calleeParty.displayName,
						CanPublishVideo: canVideo,
						RideID:          in.RideID,
					}, nil
				}
				acc, accErr := s.AcceptCall(ctx, ex.ID, callerParty.role, callerParty.id, hospitalID)
				if accErr != nil {
					return nil, accErr
				}
				return &InitiateResult{
					CallID:          acc.CallID,
					RoomName:        acc.RoomName,
					LiveKitURL:      acc.LiveKitURL,
					Token:           acc.Token,
					CallType:        acc.CallType,
					Status:          acc.Status,
					CalleeLabel:     acc.CallerLabel,
					CanPublishVideo: acc.CanPublishVideo,
					RideID:          acc.RideID,
				}, nil
			}
		}
	}

	callerBusy, err := s.hasLiveActiveCall(ctx, callerParty.role, callerParty.id)
	if err == nil && callerBusy {
		return nil, ErrCallerBusy
	}
	if calleeParty.id != "" {
		calleeBusy, err := s.hasLiveActiveCall(ctx, calleeParty.role, calleeParty.id)
		if err == nil && calleeBusy {
			return nil, ErrCalleeBusy
		}
	}

	roomName := "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	maxParticipants := uint32(2)
	if in.CallType == CallTypeSOS || in.CallType == CallTypeTriageVideo {
		maxParticipants = 4
	}

	roomSID, err := s.livekit.CreateRoom(ctx, roomName, maxParticipants, 60)
	if err != nil {
		return nil, err
	}

	var ridePtr, alertPtr, hospPtr, initIDPtr, calleeIDPtr, sidPtr *string
	if in.RideID != "" {
		ridePtr = &in.RideID
	}
	if in.SafetyAlertID != "" {
		alertPtr = &in.SafetyAlertID
	}
	if hospitalID != "" {
		hospPtr = &hospitalID
	}
	initIDPtr = &callerParty.id
	if calleeParty.id != "" {
		calleeIDPtr = &calleeParty.id
	}
	if roomSID != "" {
		sidPtr = &roomSID
	}

	metaBytes, _ := json.Marshal(map[string]any{
		"caller_label": callerParty.displayName,
		"callee_label": calleeParty.displayName,
	})

	sess := &CallSession{
		RideID:         ridePtr,
		SafetyAlertID:  alertPtr,
		HospitalID:     hospPtr,
		RoomName:       roomName,
		LiveKitRoomSID: sidPtr,
		CallType:       in.CallType,
		InitiatorRole:  callerParty.role,
		InitiatorID:    initIDPtr,
		CalleeRole:     calleeParty.role,
		CalleeID:       calleeIDPtr,
		Status:         StatusInitiated,
		Metadata:       metaBytes,
	}

	callerIdentity := Identity(callerParty.role, callerParty.id)
	participants := []CallParticipant{
		{
			ParticipantRole: callerParty.role,
			ParticipantID:   initIDPtr,
			LiveKitIdentity: callerIdentity,
			DisplayName:     callerParty.displayName,
			State:           ParticipantJoined,
			CanPublishVideo: canVideo,
		},
	}
	if calleeParty.id != "" {
		participants = append(participants, CallParticipant{
			ParticipantRole: calleeParty.role,
			ParticipantID:   calleeIDPtr,
			LiveKitIdentity: Identity(calleeParty.role, calleeParty.id),
			DisplayName:     calleeParty.displayName,
			State:           ParticipantInvited,
			CanPublishVideo: canVideo,
		})
	}

	if err := s.store.CreateCallSession(ctx, sess, participants); err != nil {
		_ = s.livekit.DeleteRoom(context.Background(), roomName)
		return nil, err
	}

	callerToken, err := s.livekit.MintToken(roomName, callerIdentity, callerParty.displayName, canVideo, s.cfg.TokenTTL)
	if err != nil {
		_ = s.livekit.DeleteRoom(context.Background(), roomName)
		return nil, err
	}

	metrics.CallsInitiatedTotal.WithLabelValues(string(in.CallType)).Inc()

	sig := eventbus.CallSignalPayload{
		CallID:          sess.ID,
		RoomName:        sess.RoomName,
		CallType:        string(sess.CallType),
		Status:          string(sess.Status),
		RideID:          in.RideID,
		HospitalID:      hospitalID,
		SafetyAlertID:   in.SafetyAlertID,
		InitiatorRole:   callerParty.role,
		InitiatorID:     callerParty.id,
		InitiatorLabel:  callerParty.displayName,
		CalleeRole:      calleeParty.role,
		CalleeID:        calleeParty.id,
		CalleeLabel:     calleeParty.displayName,
		CanPublishVideo: canVideo,
		TargetStaffIDs:  calleeParty.targetStaffIDs,
		RequestID:       in.RequestID,
	}
	s.publishSignal(eventbus.ChannelCallInvited, sig)

	go s.dispatchWakeWithCentrifugeGrace(sess, sig)

	return &InitiateResult{
		CallID:          sess.ID,
		RoomName:        sess.RoomName,
		LiveKitURL:      s.livekit.ClientURL(),
		Token:           callerToken,
		CallType:        sess.CallType,
		Status:          sess.Status,
		CalleeLabel:     calleeParty.displayName,
		CanPublishVideo: canVideo,
		RideID:          in.RideID,
	}, nil
}

func (s *Service) resolveParties(ctx context.Context, in InitiateInput) (caller partyDetails, callee partyDetails, hospitalID string, canVideo bool, err error) {
	caller = partyDetails{
		role:        in.InitiatorRole,
		id:          in.InitiatorID,
		displayName: s.resolveDisplayName(ctx, in.InitiatorRole, in.InitiatorID),
		hospitalID:  in.HospitalCtxID,
	}

	switch in.CallType {
	case CallTypeRideVoice:
		if !ids.IsValid(in.RideID) || s.rides == nil {
			return caller, callee, "", false, ErrUnsupportedRequest
		}
		r, rErr := s.rides.GetRideByID(ctx, in.RideID)
		if rErr != nil || r == nil {
			return caller, callee, "", false, ErrNotFound
		}
		if !s.isRideCallable(r) {
			return caller, callee, "", false, ErrRideNotCallable
		}
		if r.HospitalID != nil {
			hospitalID = *r.HospitalID
		}
		switch {
		case in.InitiatorRole == "user" && r.UserID == in.InitiatorID:
			if r.DriverID == nil || *r.DriverID == "" {
				return caller, callee, "", false, ErrRideNotCallable
			}
			callee = partyDetails{
				role:        "driver",
				id:          *r.DriverID,
				displayName: s.resolveDisplayName(ctx, "driver", *r.DriverID),
			}
		case isDriverOrAttendantForRide(ctx, s.accounts, in.InitiatorRole, in.InitiatorID, r):
			callee = partyDetails{
				role:        "user",
				id:          r.UserID,
				displayName: s.resolveDisplayName(ctx, "user", r.UserID),
			}
		default:
			return caller, callee, "", false, ErrForbidden
		}
		return caller, callee, hospitalID, false, nil

	case CallTypeTriageVideo:
		if !ids.IsValid(in.RideID) || s.rides == nil {
			return caller, callee, "", true, ErrUnsupportedRequest
		}
		r, rErr := s.rides.GetRideByID(ctx, in.RideID)
		if rErr != nil || r == nil {
			return caller, callee, "", true, ErrNotFound
		}
		if !s.isRideActiveForTriage(r) || r.HospitalID == nil || *r.HospitalID == "" {
			return caller, callee, "", true, ErrRideNotCallable
		}
		hospitalID = *r.HospitalID
		hospName := s.resolveHospitalName(ctx, hospitalID)
		switch {
		case isDriverOrAttendantForRide(ctx, s.accounts, in.InitiatorRole, in.InitiatorID, r) ||
			(in.InitiatorRole == "user" && r.UserID == in.InitiatorID):
			eligible := s.eligibleTriageStaff(ctx, hospitalID)
			targetStaffIDs := make([]string, 0, len(eligible))
			for _, st := range eligible {
				targetStaffIDs = append(targetStaffIDs, st.ID)
			}
			callee = partyDetails{
				role:           "hospital_receptionist",
				displayName:    hospName,
				hospitalID:     hospitalID,
				targetStaffIDs: targetStaffIDs,
			}
		case isHospitalRole(in.InitiatorRole) && in.HospitalCtxID == hospitalID:
			caller.displayName = hospName
			if r.DriverID == nil || *r.DriverID == "" {
				return caller, callee, "", true, ErrRideNotCallable
			}
			callee = partyDetails{
				role:        "driver",
				id:          *r.DriverID,
				displayName: s.resolveDisplayName(ctx, "driver", *r.DriverID),
			}
		default:
			return caller, callee, "", true, ErrForbidden
		}
		return caller, callee, hospitalID, true, nil

	case CallTypeSOS:
		if in.InitiatorRole == "admin" {
			if !ids.IsValid(in.CalleeID) || (in.CalleeRole != "user" && in.CalleeRole != "driver" && in.CalleeRole != "attendant") {
				return caller, callee, "", false, ErrUnsupportedRequest
			}
			callee = partyDetails{
				role:        in.CalleeRole,
				id:          in.CalleeID,
				displayName: s.resolveDisplayName(ctx, in.CalleeRole, in.CalleeID),
			}
			return caller, callee, hospitalID, false, nil
		}
		// User, driver, or attendant dialing Ambigo Emergency Support
		callee = partyDetails{
			role:        "admin",
			id:          in.CalleeID,
			displayName: "Ambigo Emergency Support",
		}
		return caller, callee, hospitalID, false, nil

	case CallTypeSupport:
		if in.InitiatorRole == "admin" {
			if !ids.IsValid(in.CalleeID) {
				return caller, callee, "", false, ErrUnsupportedRequest
			}
			callee = partyDetails{
				role:        in.CalleeRole,
				id:          in.CalleeID,
				displayName: s.resolveDisplayName(ctx, in.CalleeRole, in.CalleeID),
			}
			return caller, callee, hospitalID, false, nil
		}
		callee = partyDetails{
			role:        "admin",
			id:          in.CalleeID,
			displayName: "Ambigo Support",
		}
		return caller, callee, hospitalID, false, nil

	default:
		return caller, callee, "", false, ErrUnsupportedRequest
	}
}

func (s *Service) isRideCallable(r *ride.Ride) bool {
	switch r.Status {
	case ride.StatusAssigned, ride.StatusArrived, ride.StatusInProgress:
		return true
	case ride.StatusCompleted:
		if r.Time.CompletedAt == nil {
			return false
		}
		return time.Since(*r.Time.CompletedAt) <= s.cfg.PostRideGrace
	default:
		return false
	}
}

func (s *Service) isRideActiveForTriage(r *ride.Ride) bool {
	return r.Status == ride.StatusAssigned || r.Status == ride.StatusArrived || r.Status == ride.StatusInProgress
}

func isHospitalRole(role string) bool {
	return role == "hospital_md" || role == "hospital_receptionist" || role == "hospital_staff"
}

func isDriverOrAttendantForRide(ctx context.Context, accounts AccountLookup, role, id string, r *ride.Ride) bool {
	if (role == "driver" || role == "unvrf_driver") && r.DriverID != nil && *r.DriverID == id {
		return true
	}
	if role == "attendant" && accounts != nil && r.DriverID != nil {
		if att, err := accounts.FindAmbulanceAttendantByID(ctx, id); err == nil && att != nil && att.Active &&
			att.AssignedDriverID != nil && *att.AssignedDriverID == *r.DriverID {
			return true
		}
	}
	return false
}

func (s *Service) resolveDisplayName(ctx context.Context, role, id string) string {
	switch role {
	case "user":
		if s.accounts != nil && ids.IsValid(id) {
			if u, err := s.accounts.FindUserByID(ctx, id); err == nil && u != nil && u.Name != "" {
				return firstWord(u.Name)
			}
		}
		return "Passenger"
	case "driver", "unvrf_driver":
		if s.accounts != nil && ids.IsValid(id) {
			if d, err := s.accounts.FindDriverByID(ctx, id); err == nil && d != nil && d.Name != "" {
				return "Driver " + firstWord(d.Name)
			}
		}
		return "Ambulance Driver"
	case "attendant":
		if s.accounts != nil && ids.IsValid(id) {
			if a, err := s.accounts.FindAmbulanceAttendantByID(ctx, id); err == nil && a != nil && a.Name != "" {
				return "Paramedic " + firstWord(a.Name)
			}
		}
		return "Ambulance Paramedic"
	case "admin":
		return "Ambigo Support"
	case "hospital_md", "hospital_receptionist", "hospital_staff":
		return "Hospital Desk"
	default:
		return "Ambigo"
	}
}

func (s *Service) resolveHospitalName(ctx context.Context, hospitalID string) string {
	if s.hospitals != nil && ids.IsValid(hospitalID) {
		if h, err := s.hospitals.FindByID(ctx, hospitalID); err == nil && h != nil {
			for _, key := range []string{"en_US", "en"} {
				if v := strings.TrimSpace(h.Name[key]); v != "" {
					return v
				}
			}
			for _, v := range h.Name {
				if trimmed := strings.TrimSpace(v); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return "Receiving Hospital"
}

func firstWord(name string) string {
	parts := strings.Fields(strings.TrimSpace(name))
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

func (s *Service) MarkRinging(ctx context.Context, callID, actorRole, actorID, hospitalCtxID string) (*CallSession, error) {
	sess, err := s.store.GetCallByID(ctx, callID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, ErrNotFound
	}
	if !s.isActorParticipant(ctx, sess, actorRole, actorID, hospitalCtxID) {
		return nil, ErrForbidden
	}
	if sess.Status == StatusRinging || sess.Status == StatusActive {
		return sess, nil
	}
	updated, err := s.store.TransitionCallStatus(ctx, callID, []CallStatus{StatusInitiated}, StatusRinging, nil, false)
	if err != nil {
		return nil, err
	}
	if actorID != "" {
		_ = s.store.UpdateParticipantState(ctx, callID, Identity(actorRole, actorID), ParticipantRinging)
	}
	s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
	return updated, nil
}

func (s *Service) AcceptCall(ctx context.Context, callID, actorRole, actorID, hospitalCtxID string) (*AcceptResult, error) {
	if s.livekit == nil || !s.livekit.Enabled() {
		return nil, ErrLiveKitDisabled
	}
	sess, err := s.store.GetCallByID(ctx, callID)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return nil, ErrNotFound
	}
	if !s.isActorParticipant(ctx, sess, actorRole, actorID, hospitalCtxID) {
		return nil, ErrForbidden
	}
	if sess.Status.IsTerminal() {
		return nil, ErrInvalidTransition
	}

	updated := sess
	if sess.Status != StatusActive {
		updated, err = s.store.TransitionCallStatus(ctx, callID, []CallStatus{StatusInitiated, StatusRinging}, StatusActive, nil, false)
		if err != nil {
			return nil, err
		}
	}

	canVideo := updated.CallType == CallTypeTriageVideo
	identity := Identity(actorRole, actorID)
	displayName := s.resolveDisplayName(ctx, actorRole, actorID)
	_ = s.store.UpsertParticipantState(ctx, callID, actorRole, actorID, identity, displayName, ParticipantJoined, canVideo)
	token, err := s.livekit.MintToken(updated.RoomName, identity, displayName, canVideo, s.cfg.TokenTTL)
	if err != nil {
		return nil, err
	}

	callerLabel, _ := extractLabel(updated.Metadata, "caller_label", "Ambigo Caller")
	sig := signalFromSession(updated)
	sig.InitiatorLabel = callerLabel
	s.publishSignal(eventbus.ChannelCallStateChanged, sig)

	if updated.AnsweredAt != nil {
		metrics.CallSetupDuration.Observe(updated.AnsweredAt.Sub(updated.InitiatedAt).Seconds())
	}

	rideID := ""
	if updated.RideID != nil {
		rideID = *updated.RideID
	}
	return &AcceptResult{
		CallID:          updated.ID,
		RoomName:        updated.RoomName,
		LiveKitURL:      s.livekit.ClientURL(),
		Token:           token,
		CallType:        updated.CallType,
		Status:          updated.Status,
		CallerLabel:     callerLabel,
		CanPublishVideo: canVideo,
		RideID:          rideID,
	}, nil
}

func (s *Service) IssueFreshToken(ctx context.Context, callID, actorRole, actorID, hospitalCtxID string) (string, string, error) {
	if s.livekit == nil || !s.livekit.Enabled() {
		return "", "", ErrLiveKitDisabled
	}
	sess, err := s.store.GetCallByID(ctx, callID)
	if err != nil || sess == nil {
		return "", "", ErrNotFound
	}
	if !s.isActorParticipant(ctx, sess, actorRole, actorID, hospitalCtxID) {
		return "", "", ErrForbidden
	}
	if sess.Status.IsTerminal() {
		return "", "", ErrInvalidTransition
	}
	canVideo := sess.CallType == CallTypeTriageVideo
	tok, err := s.livekit.MintToken(sess.RoomName, Identity(actorRole, actorID), s.resolveDisplayName(ctx, actorRole, actorID), canVideo, s.cfg.TokenTTL)
	return tok, s.livekit.ClientURL(), err
}

func (s *Service) DeclineCall(ctx context.Context, callID, actorRole, actorID, hospitalCtxID, reason string) (*CallSession, error) {
	sess, err := s.store.GetCallByID(ctx, callID)
	if err != nil || sess == nil {
		return nil, ErrNotFound
	}
	if !s.isActorParticipant(ctx, sess, actorRole, actorID, hospitalCtxID) {
		return nil, ErrForbidden
	}
	if sess.Status.IsTerminal() || sess.Status == StatusActive {
		// Another staff member already answered or the caller already cancelled; decline is idempotent.
		return sess, nil
	}
	endReason := EndReasonDeclined
	if reason == "busy" {
		endReason = EndReasonBusy
	}
	updated, err := s.store.TransitionCallStatus(ctx, callID, []CallStatus{StatusInitiated, StatusRinging}, StatusDeclined, &endReason, false)
	if err != nil {
		latest, _ := s.store.GetCallByID(ctx, callID)
		if latest != nil && (latest.Status.IsTerminal() || latest.Status == StatusActive) {
			return latest, nil
		}
		return nil, err
	}
	_ = s.store.UpdateParticipantState(ctx, callID, Identity(actorRole, actorID), ParticipantDeclined)
	metrics.CallsOutcomeTotal.WithLabelValues(string(updated.CallType), string(updated.Status), endReason).Inc()
	s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
	go s.cleanupLiveKitRoom(updated.RoomName)
	return updated, nil
}

func (s *Service) CancelCall(ctx context.Context, callID, actorRole, actorID, hospitalCtxID string) (*CallSession, error) {
	sess, err := s.store.GetCallByID(ctx, callID)
	if err != nil || sess == nil {
		return nil, ErrNotFound
	}
	if !s.isActorParticipant(ctx, sess, actorRole, actorID, hospitalCtxID) {
		return nil, ErrForbidden
	}
	if sess.Status.IsTerminal() {
		return sess, nil
	}
	if sess.Status == StatusActive {
		// Callee already accepted right as caller cancelled -> delegate to graceful EndCall/leave.
		return s.EndCall(ctx, callID, actorRole, actorID, hospitalCtxID)
	}
	reason := EndReasonCallerCancelled
	updated, err := s.store.TransitionCallStatus(ctx, callID, []CallStatus{StatusInitiated, StatusRinging}, StatusEnded, &reason, false)
	if err != nil {
		latest, _ := s.store.GetCallByID(ctx, callID)
		if latest != nil {
			if latest.Status.IsTerminal() {
				return latest, nil
			}
			if latest.Status == StatusActive {
				return s.EndCall(ctx, callID, actorRole, actorID, hospitalCtxID)
			}
		}
		return nil, err
	}
	metrics.CallsOutcomeTotal.WithLabelValues(string(updated.CallType), string(updated.Status), reason).Inc()
	sig := signalFromSession(updated)
	s.publishSignal(eventbus.ChannelCallStateChanged, sig)
	go s.dispatchCancelWake(updated)
	go s.cleanupLiveKitRoom(updated.RoomName)
	return updated, nil
}

func (s *Service) EndCall(ctx context.Context, callID, actorRole, actorID, hospitalCtxID string) (*CallSession, error) {
	sess, err := s.store.GetCallByID(ctx, callID)
	if err != nil || sess == nil {
		return nil, ErrNotFound
	}
	if !s.isActorParticipant(ctx, sess, actorRole, actorID, hospitalCtxID) {
		return nil, ErrForbidden
	}
	if sess.Status.IsTerminal() {
		return sess, nil
	}
	identity := Identity(actorRole, actorID)
	_ = s.store.UpdateParticipantState(ctx, callID, identity, ParticipantLeft)
	if sess.CallType == CallTypeTriageVideo && sess.Status == StatusActive {
		remaining := 0
		if s.livekit != nil && s.livekit.Enabled() {
			if idsList, exists, lErr := s.livekit.ListRoomParticipants(ctx, sess.RoomName); lErr == nil && exists {
				for _, pid := range idsList {
					if pid != identity {
						remaining++
					}
				}
			}
		}
		if dbJoined, err := s.store.CountJoinedParticipants(ctx, callID); err == nil && dbJoined > remaining {
			remaining = dbJoined
		}
		if remaining >= 2 {
			// WhatsApp 3-party leave: remove only this participant and keep room/call ACTIVE for the rest.
			if s.livekit != nil && s.livekit.Enabled() {
				go func(roomName, id string) {
					rCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
					defer cancel()
					_ = s.livekit.RemoveParticipant(rCtx, roomName, id)
				}(sess.RoomName, identity)
			}
			return sess, nil
		}
	}
	reason := EndReasonCalleeHangup
	if sess.InitiatorID != nil && *sess.InitiatorID == actorID && sess.InitiatorRole == actorRole {
		reason = EndReasonCallerHangup
	} else if actorRole == "admin" {
		reason = EndReasonAdminTerminated
	}
	updated, err := s.store.TransitionCallStatus(ctx, callID, []CallStatus{StatusInitiated, StatusRinging, StatusActive}, StatusEnded, &reason, false)
	if err != nil {
		latest, _ := s.store.GetCallByID(ctx, callID)
		if latest != nil && latest.Status.IsTerminal() {
			return latest, nil
		}
		return nil, err
	}
	metrics.CallsOutcomeTotal.WithLabelValues(string(updated.CallType), string(updated.Status), reason).Inc()
	s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
	if sess.Status == StatusInitiated || sess.Status == StatusRinging {
		go s.dispatchCancelWake(updated)
	}
	go s.cleanupLiveKitRoom(updated.RoomName)
	return updated, nil
}

func (s *Service) GetActiveCalls(ctx context.Context, role, id, hospitalID string) ([]CallSession, error) {
	return s.store.GetActiveCallsForEntity(ctx, role, id, hospitalID)
}

func (s *Service) ListRideCalls(ctx context.Context, rideID, actorRole, actorID, hospitalID string) ([]CallSession, error) {
	if s.rides == nil || !ids.IsValid(rideID) {
		return nil, ErrNotFound
	}
	r, err := s.rides.GetRideByID(ctx, rideID)
	if err != nil || r == nil {
		return nil, ErrNotFound
	}
	allowed := actorRole == "admin" ||
		(actorRole == "user" && r.UserID == actorID) ||
		isDriverOrAttendantForRide(ctx, s.accounts, actorRole, actorID, r) ||
		(isHospitalRole(actorRole) && r.HospitalID != nil && *r.HospitalID == hospitalID)
	if !allowed {
		return nil, ErrForbidden
	}
	return s.store.ListCallsByRide(ctx, rideID)
}

// HandleWebhook validates, deduplicates, and reconciles LiveKit room/participant events.
func (s *Service) HandleWebhook(r *http.Request) error {
	if s.livekit == nil || !s.livekit.Enabled() {
		return ErrLiveKitDisabled
	}
	ev, err := s.livekit.ReceiveWebhook(r)
	if err != nil {
		metrics.LiveKitWebhooksTotal.WithLabelValues("unknown", "invalid_signature").Inc()
		return err
	}
	ctx := r.Context()
	roomName := ev.GetRoom().GetName()
	inserted, err := s.store.RecordWebhookEvent(ctx, ev.GetId(), ev.GetEvent(), roomName)
	if err != nil {
		metrics.LiveKitWebhooksTotal.WithLabelValues(ev.GetEvent(), "db_error").Inc()
		return err
	}
	if !inserted {
		metrics.LiveKitWebhooksTotal.WithLabelValues(ev.GetEvent(), "duplicate").Inc()
		return nil
	}
	sess, err := s.store.GetCallByRoomName(ctx, roomName)
	if err != nil || sess == nil {
		metrics.LiveKitWebhooksTotal.WithLabelValues(ev.GetEvent(), "untracked_room").Inc()
		return nil
	}

	switch ev.GetEvent() {
	case "room_started":
		_ = s.store.UpdateCallRoomSID(ctx, sess.ID, ev.GetRoom().GetSid())
	case "participant_joined":
		if p := ev.GetParticipant(); p != nil {
			_ = s.store.UpdateParticipantState(ctx, sess.ID, p.GetIdentity(), ParticipantJoined)
		}
	case "participant_left":
		if p := ev.GetParticipant(); p != nil {
			_ = s.store.UpdateParticipantState(ctx, sess.ID, p.GetIdentity(), ParticipantLeft)
		}
		if sess.Status == StatusActive {
			if joined, qErr := s.store.CountJoinedParticipants(ctx, sess.ID); qErr == nil && joined == 0 {
				reason := EndReasonRoomFinished
				if updated, tErr := s.store.TransitionCallStatus(ctx, sess.ID, []CallStatus{StatusActive}, StatusEnded, &reason, false); tErr == nil {
					metrics.CallsOutcomeTotal.WithLabelValues(string(updated.CallType), string(updated.Status), reason).Inc()
					s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
					go s.cleanupLiveKitRoom(updated.RoomName)
				}
			}
		}
	case "room_finished":
		if !sess.Status.IsTerminal() {
			reason := EndReasonRoomFinished
			if updated, tErr := s.store.TransitionCallStatus(ctx, sess.ID, []CallStatus{StatusInitiated, StatusRinging, StatusActive}, StatusEnded, &reason, false); tErr == nil {
				metrics.CallsOutcomeTotal.WithLabelValues(string(updated.CallType), string(updated.Status), reason).Inc()
				s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
			}
		}
	}
	metrics.LiveKitWebhooksTotal.WithLabelValues(ev.GetEvent(), "ok").Inc()
	return nil
}

// SweepExpiredCalls marks unanswered calls older than RingTimeout as MISSED and tears down rooms.
func (s *Service) SweepExpiredCalls(ctx context.Context) error {
	expired, err := s.store.ListExpiredRingingCalls(ctx, s.cfg.RingTimeout)
	if err != nil {
		return err
	}
	reason := EndReasonNoAnswer
	for i := range expired {
		updated, tErr := s.store.TransitionCallStatus(ctx, expired[i].ID, []CallStatus{StatusInitiated, StatusRinging}, StatusMissed, &reason, false)
		if tErr == nil && updated != nil {
			metrics.CallsOutcomeTotal.WithLabelValues(string(updated.CallType), string(updated.Status), reason).Inc()
			s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
			go s.dispatchCancelWake(updated)
			go s.cleanupLiveKitRoom(updated.RoomName)
		}
	}
	return nil
}

// SubscribeToRideEvents ends active ride calls when a ride cancels and clears stale device VoIP tokens on session replace/logout.
func (s *Service) SubscribeToRideEvents(bus *eventbus.InMemoryBus) {
	if bus == nil {
		return
	}
	bus.Subscribe(eventbus.ChannelRideCancelled, func(payload []byte) {
		var p eventbus.RideCancelledPayload
		if err := json.Unmarshal(payload, &p); err != nil || p.RideID == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		calls, err := s.store.ListActiveRideCalls(ctx, p.RideID)
		if err != nil {
			return
		}
		reason := EndReasonRideEnded
		for i := range calls {
			updated, tErr := s.store.TransitionCallStatus(ctx, calls[i].ID, []CallStatus{StatusInitiated, StatusRinging, StatusActive}, StatusEnded, &reason, false)
			if tErr == nil && updated != nil {
				s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
				go s.dispatchCancelWake(updated)
				go s.cleanupLiveKitRoom(updated.RoomName)
			}
		}
	})
	bus.Subscribe(eventbus.ChannelAuthSessionReplaced, func(payload []byte) {
		var p eventbus.AuthSessionReplacedPayload
		if err := json.Unmarshal(payload, &p); err != nil || p.UserID == "" || p.Role == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.store.DeactivateOtherDeviceTokens(ctx, p.Role, p.UserID, p.SessionID)
	})
	bus.Subscribe(eventbus.ChannelAuthLoggedOut, func(payload []byte) {
		var p eventbus.AuthLoggedOutPayload
		if err := json.Unmarshal(payload, &p); err != nil || p.UserID == "" || p.Role == "" {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.store.DeactivatePushTokensByAccount(ctx, p.Role, p.UserID)
	})
}

func (s *Service) publishSignal(channel string, sig eventbus.CallSignalPayload) {
	if s.bus != nil {
		_ = s.bus.PublishEvent(channel, sig)
	}
}

func (s *Service) cleanupLiveKitRoom(roomName string) {
	if s.livekit == nil || roomName == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.livekit.DeleteRoom(ctx, roomName)
}

// collectHospitalCallPushTokens gathers active push tokens for eligible triage
// hospital staff (can_manage_rides == true) when waking a hospital for a
// TRIAGE_VIDEO call, excluding non-ride staff and Hospital MDs.
func (s *Service) collectHospitalCallPushTokens(ctx context.Context, sess *CallSession) []DevicePushToken {
	var tokens []DevicePushToken
	seen := make(map[string]bool)
	appendUnique := func(list []DevicePushToken) {
		for _, tok := range list {
			key := tok.ID
			if key == "" {
				key = tok.Platform + ":" + tok.FCMToken + ":" + tok.APNsVoIPToken
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			tokens = append(tokens, tok)
		}
	}
	if sess.CallType == CallTypeTriageVideo && sess.HospitalID != nil && *sess.HospitalID != "" && isHospitalRole(sess.CalleeRole) {
		for _, st := range s.eligibleTriageStaff(ctx, *sess.HospitalID) {
			stTokens, _ := s.store.ListActivePushTokens(ctx, "hospital_receptionist", st.ID)
			appendUnique(stTokens)
		}
		return tokens
	}
	if sess.CalleeID != nil && *sess.CalleeID != "" {
		primary, _ := s.store.ListActivePushTokens(ctx, sess.CalleeRole, *sess.CalleeID)
		appendUnique(primary)
	}
	return tokens
}

func (s *Service) eligibleTriageStaff(ctx context.Context, hospitalID string) []auth.HospitalReceptionist {
	if hospitalID == "" || s.accounts == nil {
		return nil
	}
	lister, ok := s.accounts.(HospitalStaffLister)
	if !ok {
		return nil
	}
	staff, err := lister.ListReceptionistsByHospital(ctx, hospitalID)
	if err != nil {
		return nil
	}
	var out []auth.HospitalReceptionist
	for _, st := range staff {
		if !st.Active || st.Status == "disabled" || st.ID == "" || !st.CanManageRides {
			continue
		}
		out = append(out, st)
	}
	return out
}

func (s *Service) isActorParticipant(ctx context.Context, sess *CallSession, role, id, hospitalCtxID string) bool {
	if sess.IsParticipant(role, id, hospitalCtxID) {
		return true
	}
	if role == "attendant" && sess.CallType == CallTypeTriageVideo && sess.RideID != nil && s.rides != nil && s.accounts != nil {
		if r, err := s.rides.GetRideByID(ctx, *sess.RideID); err == nil && r != nil {
			return isDriverOrAttendantForRide(ctx, s.accounts, role, id, r)
		}
	}
	return false
}

func (s *Service) hasLiveActiveCall(ctx context.Context, role, accountID string) (bool, error) {
	sessions, err := s.store.GetActiveCallsForEntity(ctx, role, accountID, "")
	if err != nil {
		return false, err
	}
	for i := range sessions {
		if !s.reconcileSessionIfStale(ctx, &sessions[i]) {
			return true, nil
		}
	}
	return false, nil
}

// reconcileSessionIfStale heals orphaned DB call sessions whose RingTimeout elapsed
// or whose LiveKit room no longer exists / is empty, returning true if the session
// was terminalized and should no longer block new calls.
func (s *Service) reconcileSessionIfStale(ctx context.Context, sess *CallSession) bool {
	if sess == nil || sess.Status.IsTerminal() {
		return true
	}
	if (sess.Status == StatusInitiated || sess.Status == StatusRinging) && time.Since(sess.InitiatedAt) >= s.cfg.RingTimeout {
		reason := EndReasonNoAnswer
		if updated, err := s.store.TransitionCallStatus(ctx, sess.ID, []CallStatus{StatusInitiated, StatusRinging}, StatusMissed, &reason, false); err == nil && updated != nil {
			s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
			go s.dispatchCancelWake(updated)
			go s.cleanupLiveKitRoom(updated.RoomName)
		}
		return true
	}
	if s.livekit != nil && s.livekit.Enabled() && sess.RoomName != "" {
		participants, roomExists, lkErr := s.livekit.ListRoomParticipants(ctx, sess.RoomName)
		if lkErr == nil {
			deadRoom := !roomExists || (sess.Status == StatusActive && len(participants) == 0 && sess.AnsweredAt != nil && time.Since(*sess.AnsweredAt) > 5*time.Second)
			if deadRoom {
				reason := EndReasonRoomFinished
				if updated, err := s.store.TransitionCallStatus(ctx, sess.ID, []CallStatus{StatusInitiated, StatusRinging, StatusActive}, StatusEnded, &reason, false); err == nil && updated != nil {
					s.publishSignal(eventbus.ChannelCallStateChanged, signalFromSession(updated))
					go s.cleanupLiveKitRoom(updated.RoomName)
				}
				return true
			}
		}
	}
	return false
}

// dispatchWakeWithCentrifugeGrace gives an active Centrifuge client 600ms to ACK
// CALL_INVITE before triggering OS-level APNs PushKit / high-priority FCM wake.
func (s *Service) dispatchWakeWithCentrifugeGrace(sess *CallSession, sig eventbus.CallSignalPayload) {
	isHospitalTriage := sess.CallType == CallTypeTriageVideo && sess.HospitalID != nil && *sess.HospitalID != "" && isHospitalRole(sess.CalleeRole)
	if (sess.CalleeID == nil || *sess.CalleeID == "") && !isHospitalTriage {
		return
	}
	calleeID := derefStr(sess.CalleeID)
	if calleeID != "" && s.presence != nil && s.presence.IsConnected(sess.CalleeRole, calleeID) {
		time.Sleep(600 * time.Millisecond)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		latest, err := s.store.GetCallByID(ctx, sess.ID)
		cancel()
		if err != nil || latest == nil || latest.Status != StatusInitiated {
			return
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	tokens := s.collectHospitalCallPushTokens(ctx, sess)
	voipPayload := map[string]any{
		"call_id":           sig.CallID,
		"room_name":         sig.RoomName,
		"call_type":         sig.CallType,
		"caller_label":      sig.InitiatorLabel,
		"ride_id":           sig.RideID,
		"can_publish_video": sig.CanPublishVideo,
	}
	fcmData := map[string]string{
		"type":              "CALL_INVITE",
		"call_id":           sig.CallID,
		"room_name":         sig.RoomName,
		"call_type":         sig.CallType,
		"caller_label":      sig.InitiatorLabel,
		"ride_id":           sig.RideID,
		"can_publish_video": boolStr(sig.CanPublishVideo),
		"title":             sig.InitiatorLabel,
		"body":              "Incoming Ambigo call",
	}

	exp := time.Now().Add(s.cfg.RingTimeout).Unix()
	fcmSent := make(map[string]bool)

	for _, dev := range tokens {
		if dev.Platform == "ios" && dev.APNsVoIPToken != "" && dev.VoIPEnabled && s.voip != nil && s.voip.Enabled() {
			invalidated, err := s.voip.SendVoIP(ctx, dev, voipPayload, exp)
			if invalidated {
				_ = s.store.DisableVoIPToken(ctx, dev.ID)
			}
			if err != nil {
				logger.Log.Warn().Err(err).Str("call_id", sess.ID).Str("role", sess.CalleeRole).Msg("APNs VoIP wake failed")
			} else {
				continue
			}
		}
		if dev.FCMToken != "" && !fcmSent[dev.FCMToken] && s.push != nil {
			fcmSent[dev.FCMToken] = true
			if err := s.push.SendDataMessage(ctx, dev.FCMToken, fcmData); err != nil {
				logger.Log.Warn().Err(err).Str("call_id", sess.ID).Msg("FCM call wake failed")
			}
		}
	}

	// Backward-compatible fallback if callee hasn't synced device_push_tokens yet.
	if len(tokens) == 0 && calleeID != "" && s.push != nil && s.accounts != nil {
		if fallbackTok := s.lookupLegacyFCMToken(ctx, sess.CalleeRole, calleeID); fallbackTok != "" {
			_ = s.push.SendDataMessage(ctx, fallbackTok, fcmData)
		}
	}
}

func (s *Service) dispatchCancelWake(sess *CallSession) {
	isHospitalTriage := sess.CallType == CallTypeTriageVideo && sess.HospitalID != nil && *sess.HospitalID != "" && isHospitalRole(sess.CalleeRole)
	if ((sess.CalleeID == nil || *sess.CalleeID == "") && !isHospitalTriage) || s.push == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tokens := s.collectHospitalCallPushTokens(ctx, sess)
	cancelData := map[string]string{
		"type":    "CALL_CANCELLED",
		"call_id": sess.ID,
		"ride_id": derefStr(sess.RideID),
	}
	sent := make(map[string]bool)
	for _, dev := range tokens {
		if dev.FCMToken != "" && !sent[dev.FCMToken] {
			sent[dev.FCMToken] = true
			_ = s.push.SendDataMessage(ctx, dev.FCMToken, cancelData)
		}
	}
	if len(sent) == 0 && sess.CalleeID != nil && *sess.CalleeID != "" && s.accounts != nil {
		if tok := s.lookupLegacyFCMToken(ctx, sess.CalleeRole, *sess.CalleeID); tok != "" {
			_ = s.push.SendDataMessage(ctx, tok, cancelData)
		}
	}
}

func (s *Service) lookupLegacyFCMToken(ctx context.Context, role, id string) string {
	switch role {
	case "user":
		if t, err := s.accounts.GetUserFCMToken(ctx, id); err == nil && t != nil {
			return *t
		}
	case "driver", "unvrf_driver":
		if t, err := s.accounts.GetDriverFCMToken(ctx, id); err == nil && t != nil {
			return *t
		}
	}
	return ""
}

func signalFromSession(c *CallSession) eventbus.CallSignalPayload {
	callerLabel, _ := extractLabel(c.Metadata, "caller_label", "Ambigo Caller")
	calleeLabel, _ := extractLabel(c.Metadata, "callee_label", "Ambigo")
	return eventbus.CallSignalPayload{
		CallID:          c.ID,
		RoomName:        c.RoomName,
		CallType:        string(c.CallType),
		Status:          string(c.Status),
		EndReason:       derefStr(c.EndReason),
		RideID:          derefStr(c.RideID),
		HospitalID:      derefStr(c.HospitalID),
		SafetyAlertID:   derefStr(c.SafetyAlertID),
		InitiatorRole:   c.InitiatorRole,
		InitiatorID:     derefStr(c.InitiatorID),
		InitiatorLabel:  callerLabel,
		CalleeRole:      c.CalleeRole,
		CalleeID:        derefStr(c.CalleeID),
		CalleeLabel:     calleeLabel,
		CanPublishVideo: c.CallType == CallTypeTriageVideo,
	}
}

func extractLabel(meta json.RawMessage, key, fallback string) (string, bool) {
	if len(meta) == 0 {
		return fallback, false
	}
	var m map[string]any
	if err := json.Unmarshal(meta, &m); err != nil {
		return fallback, false
	}
	if v, ok := m[key].(string); ok && v != "" {
		return v, true
	}
	return fallback, false
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func boolStr(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func (r *LiveKitClient) _compileCheck(_ *livekit.WebhookEvent) {}
