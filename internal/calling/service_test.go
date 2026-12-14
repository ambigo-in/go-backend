package calling

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/ride"
	"github.com/google/uuid"
	lkauth "github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
)

type fakeRoomController struct {
	enabled         bool
	url             string
	mu              sync.Mutex
	createdRooms    []string
	deletedRooms    []string
	removedPeers    []string
	liveRooms       map[string][]string
	lastCanVideo    bool
	lastGrantRoom   string
	webhookToReturn *livekit.WebhookEvent
	webhookErr      error
}

func (f *fakeRoomController) Enabled() bool { return f.enabled }
func (f *fakeRoomController) ClientURL() string {
	return f.url
}
func (f *fakeRoomController) CreateRoom(_ context.Context, roomName string, _ uint32, _ uint32) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liveRooms == nil {
		f.liveRooms = make(map[string][]string)
	}
	f.createdRooms = append(f.createdRooms, roomName)
	f.liveRooms[roomName] = []string{}
	return "RM_test_" + roomName, nil
}
func (f *fakeRoomController) DeleteRoom(_ context.Context, roomName string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedRooms = append(f.deletedRooms, roomName)
	if f.liveRooms != nil {
		delete(f.liveRooms, roomName)
	}
	return nil
}
func (f *fakeRoomController) ListRoomParticipants(_ context.Context, roomName string) ([]string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.liveRooms == nil {
		return nil, true, nil
	}
	peers, ok := f.liveRooms[roomName]
	if !ok {
		return nil, false, nil
	}
	cp := append([]string(nil), peers...)
	return cp, true, nil
}
func (f *fakeRoomController) RemoveParticipant(_ context.Context, _ string, identity string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedPeers = append(f.removedPeers, identity)
	return nil
}
func (f *fakeRoomController) MintToken(roomName, identity, displayName string, canPublishVideo bool, _ time.Duration) (string, error) {
	f.mu.Lock()
	f.lastCanVideo = canPublishVideo
	f.lastGrantRoom = roomName
	f.mu.Unlock()
	return "jwt_" + identity + "_" + roomName, nil
}
func (f *fakeRoomController) ReceiveWebhook(_ *http.Request) (*livekit.WebhookEvent, error) {
	if f.webhookErr != nil {
		return nil, f.webhookErr
	}
	return f.webhookToReturn, nil
}

type fakeCallStore struct {
	mu           sync.Mutex
	calls        map[string]*CallSession
	roomToID     map[string]string
	participants map[string]map[string]*CallParticipant
	webhookIDs   map[string]bool
	tokens       []DevicePushToken
}

func newFakeCallStore() *fakeCallStore {
	return &fakeCallStore{
		calls:        make(map[string]*CallSession),
		roomToID:     make(map[string]string),
		participants: make(map[string]map[string]*CallParticipant),
		webhookIDs:   make(map[string]bool),
	}
}

func (s *fakeCallStore) UpsertDevicePushToken(_ context.Context, tok DevicePushToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens = append(s.tokens, tok)
	return nil
}
func (s *fakeCallStore) ListActivePushTokens(_ context.Context, role, accountID string) ([]DevicePushToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []DevicePushToken
	for _, t := range s.tokens {
		if t.AccountRole == role && t.AccountID == accountID {
			out = append(out, t)
		}
	}
	return out, nil
}
func (s *fakeCallStore) DisableVoIPToken(_ context.Context, _ string) error                   { return nil }
func (s *fakeCallStore) DeactivateOtherDeviceTokens(_ context.Context, _, _, _ string) error { return nil }
func (s *fakeCallStore) DeactivatePushTokensByAccount(_ context.Context, _, _ string) error   { return nil }
func (s *fakeCallStore) HasActiveCall(_ context.Context, role, accountID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if !c.Status.IsTerminal() {
			if (c.InitiatorRole == role && c.InitiatorID != nil && *c.InitiatorID == accountID) ||
				(c.CalleeRole == role && c.CalleeID != nil && *c.CalleeID == accountID) {
				return true, nil
			}
		}
	}
	return false, nil
}
func (s *fakeCallStore) CreateCallSession(_ context.Context, sess *CallSession, parts []CallParticipant) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess.ID == "" {
		sess.ID = uuid.NewString()
	}
	sess.InitiatedAt = time.Now()
	cp := *sess
	s.calls[sess.ID] = &cp
	s.roomToID[sess.RoomName] = sess.ID
	s.participants[sess.ID] = make(map[string]*CallParticipant)
	for i := range parts {
		p := parts[i]
		p.CallID = sess.ID
		s.participants[sess.ID][p.LiveKitIdentity] = &p
	}
	return nil
}
func (s *fakeCallStore) GetCallByID(_ context.Context, id string) (*CallSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.calls[id]
	if !ok {
		return nil, nil
	}
	cp := *c
	return &cp, nil
}
func (s *fakeCallStore) GetCallByRoomName(_ context.Context, roomName string) (*CallSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.roomToID[roomName]
	if !ok {
		return nil, nil
	}
	cp := *s.calls[id]
	return &cp, nil
}
func (s *fakeCallStore) TransitionCallStatus(_ context.Context, callID string, from []CallStatus, to CallStatus, reason *string, pstn bool) (*CallSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.calls[callID]
	if !ok {
		return nil, ErrNotFound
	}
	allowed := false
	for _, st := range from {
		if c.Status == st {
			allowed = true
			break
		}
	}
	if !allowed {
		return nil, ErrInvalidTransition
	}
	c.Status = to
	if reason != nil {
		r := *reason
		c.EndReason = &r
	}
	if pstn {
		c.PSTNFallbackUsed = true
	}
	now := time.Now()
	if to == StatusRinging && c.RingingAt == nil {
		c.RingingAt = &now
	}
	if to == StatusActive && c.AnsweredAt == nil {
		c.AnsweredAt = &now
	}
	if to.IsTerminal() && c.EndedAt == nil {
		c.EndedAt = &now
	}
	cp := *c
	return &cp, nil
}
func (s *fakeCallStore) UpdateCallRoomSID(_ context.Context, callID, sid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.calls[callID]; ok {
		c.LiveKitRoomSID = &sid
	}
	return nil
}
func (s *fakeCallStore) UpdateParticipantState(_ context.Context, callID, identity, state string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m, ok := s.participants[callID]; ok {
		if p, ok := m[identity]; ok {
			p.State = state
		}
	}
	return nil
}
func (s *fakeCallStore) UpsertParticipantState(_ context.Context, callID, role, participantID, identity, displayName, state string, canVideo bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.participants[callID]; !ok {
		s.participants[callID] = make(map[string]*CallParticipant)
	}
	pid := participantID
	s.participants[callID][identity] = &CallParticipant{
		CallID:          callID,
		ParticipantRole: role,
		ParticipantID:   &pid,
		LiveKitIdentity: identity,
		DisplayName:     displayName,
		State:           state,
		CanPublishVideo: canVideo,
	}
	return nil
}
func (s *fakeCallStore) CountJoinedParticipants(_ context.Context, callID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cnt := 0
	for _, p := range s.participants[callID] {
		if p.State == ParticipantJoined {
			cnt++
		}
	}
	return cnt, nil
}
func (s *fakeCallStore) GetActiveCallsForEntity(_ context.Context, role, accountID, _ string) ([]CallSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CallSession
	for _, c := range s.calls {
		if !c.Status.IsTerminal() && ((c.InitiatorRole == role && c.InitiatorID != nil && *c.InitiatorID == accountID) ||
			(c.CalleeRole == role && c.CalleeID != nil && *c.CalleeID == accountID)) {
			out = append(out, *c)
		}
	}
	return out, nil
}
func (s *fakeCallStore) ListCallsByRide(_ context.Context, rideID string) ([]CallSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CallSession
	for _, c := range s.calls {
		if c.RideID != nil && *c.RideID == rideID {
			out = append(out, *c)
		}
	}
	return out, nil
}
func (s *fakeCallStore) ListExpiredRingingCalls(_ context.Context, _ time.Duration) ([]CallSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CallSession
	for _, c := range s.calls {
		if c.Status == StatusInitiated || c.Status == StatusRinging {
			out = append(out, *c)
		}
	}
	return out, nil
}
func (s *fakeCallStore) ListActiveRideCalls(_ context.Context, rideID string) ([]CallSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []CallSession
	for _, c := range s.calls {
		if c.RideID != nil && *c.RideID == rideID && !c.Status.IsTerminal() {
			out = append(out, *c)
		}
	}
	return out, nil
}
func (s *fakeCallStore) RecordWebhookEvent(_ context.Context, eventID, _, _ string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.webhookIDs[eventID] {
		return false, nil
	}
	s.webhookIDs[eventID] = true
	return true, nil
}

type fakeRideLookup struct {
	rides map[string]*ride.Ride
}

func (f *fakeRideLookup) GetRideByID(_ context.Context, rideID string) (*ride.Ride, error) {
	return f.rides[rideID], nil
}

type fakeAccounts struct {
	users         map[string]*auth.User
	drivers       map[string]*auth.Driver
	attendants    map[string]*auth.AmbulanceAttendant
	receptionists []auth.HospitalReceptionist
	mds           map[string]*auth.HospitalMD
}

func (f *fakeAccounts) FindUserByID(_ context.Context, id string) (*auth.User, error) {
	return f.users[id], nil
}
func (f *fakeAccounts) FindDriverByID(_ context.Context, id string) (*auth.Driver, error) {
	return f.drivers[id], nil
}
func (f *fakeAccounts) FindAmbulanceAttendantByID(_ context.Context, id string) (*auth.AmbulanceAttendant, error) {
	if f.attendants != nil {
		return f.attendants[id], nil
	}
	return nil, nil
}
func (f *fakeAccounts) FindHospitalMDByID(_ context.Context, id string) (*auth.HospitalMD, error) {
	if f.mds != nil {
		return f.mds[id], nil
	}
	return nil, nil
}
func (f *fakeAccounts) FindHospitalMDByHospitalID(_ context.Context, _ string) (*auth.HospitalMD, error) {
	return nil, nil
}
func (f *fakeAccounts) FindHospitalReceptionistByID(_ context.Context, id string) (*auth.HospitalReceptionist, error) {
	for i := range f.receptionists {
		if f.receptionists[i].ID == id {
			return &f.receptionists[i], nil
		}
	}
	return nil, nil
}
func (f *fakeAccounts) ListReceptionistsByHospital(_ context.Context, hospitalID string) ([]auth.HospitalReceptionist, error) {
	var out []auth.HospitalReceptionist
	for _, r := range f.receptionists {
		if r.HospitalID == hospitalID {
			out = append(out, r)
		}
	}
	return out, nil
}
func (f *fakeAccounts) GetUserFCMToken(_ context.Context, _ string) (*string, error) {
	return nil, nil
}
func (f *fakeAccounts) GetDriverFCMToken(_ context.Context, _ string) (*string, error) {
	return nil, nil
}

func TestInitiateAcceptEndAndPrivacy(t *testing.T) {
	userID := uuid.NewString()
	driverID := uuid.NewString()
	rideID := uuid.NewString()

	store := newFakeCallStore()
	lk := &fakeRoomController{enabled: true, url: "wss://ambigo-test.livekit.cloud"}
	bus := eventbus.NewInMemoryBus()
	inviteCh := bus.SubscribeWithChan(eventbus.ChannelCallInvited)
	rides := &fakeRideLookup{rides: map[string]*ride.Ride{
		rideID: {
			ID:       rideID,
			UserID:   userID,
			DriverID: &driverID,
			Status:   ride.StatusAssigned,
		},
	}}
	accts := &fakeAccounts{
		users:   map[string]*auth.User{userID: {ID: userID, Name: "Suresh Kumar", Mobile: "9999900001"}},
		drivers: map[string]*auth.Driver{driverID: {ID: driverID, Name: "Ravi Teja", Mobile: "9999900002"}},
	}
	svc := NewService(store, lk, nil, nil, bus, rides, accts, nil, nil, ServiceConfig{})

	// 1. Initiate call from rider to driver
	res, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeRideVoice,
		RideID:        rideID,
		InitiatorRole: "user",
		InitiatorID:   userID,
	})
	if err != nil {
		t.Fatalf("InitiateCall error: %v", err)
	}
	if res.CalleeLabel != "Driver Ravi" || strings.Contains(res.Token, "99999") {
		t.Fatalf("unexpected callee label or PII leak: label=%q token=%q", res.CalleeLabel, res.Token)
	}
	if res.CanPublishVideo {
		t.Fatalf("RIDE_VOICE should not enable video")
	}

	// Verify EventBus published CALL_INVITE without mobile PII
	select {
	case raw := <-inviteCh:
		if strings.Contains(string(raw), "99999") {
			t.Fatalf("mobile leaked in signal: %s", string(raw))
		}
	case <-time.After(time.Second):
		t.Fatal("expected ChannelCallInvited event")
	}

	// 2. Unauthorized third user cannot ring/accept/end
	otherUser := uuid.NewString()
	if _, err := svc.AcceptCall(context.Background(), res.CallID, "user", otherUser, ""); err != ErrForbidden {
		t.Fatalf("expected ErrForbidden for unrelated user, got %v", err)
	}

	// 3. Busy check blocks another call while INITIATED
	if _, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeRideVoice,
		RideID:        rideID,
		InitiatorRole: "user",
		InitiatorID:   userID,
	}); err != ErrCallerBusy {
		t.Fatalf("expected ErrCallerBusy, got %v", err)
	}

	// 4. Mark ringing & Accept by driver
	if _, err := svc.MarkRinging(context.Background(), res.CallID, "driver", driverID, ""); err != nil {
		t.Fatalf("MarkRinging failed: %v", err)
	}
	acc, err := svc.AcceptCall(context.Background(), res.CallID, "driver", driverID, "")
	if err != nil {
		t.Fatalf("AcceptCall failed: %v", err)
	}
	if acc.Status != StatusActive || acc.Token == "" {
		t.Fatalf("unexpected AcceptResult: %+v", acc)
	}

	// 5. End call triggers LiveKit room cleanup
	ended, err := svc.EndCall(context.Background(), res.CallID, "user", userID, "")
	if err != nil {
		t.Fatalf("EndCall failed: %v", err)
	}
	if ended.Status != StatusEnded {
		t.Fatalf("expected StatusEnded, got %s", ended.Status)
	}
	time.Sleep(30 * time.Millisecond)
	lk.mu.Lock()
	deletedCount := len(lk.deletedRooms)
	lk.mu.Unlock()
	if deletedCount != 1 {
		t.Fatalf("expected DeleteRoom to run once, got %d", deletedCount)
	}
}

func TestWebhookIdempotency(t *testing.T) {
	userID := uuid.NewString()
	driverID := uuid.NewString()
	rideID := uuid.NewString()

	store := newFakeCallStore()
	lk := &fakeRoomController{enabled: true, url: "wss://ambigo-test.livekit.cloud"}
	rides := &fakeRideLookup{rides: map[string]*ride.Ride{
		rideID: {ID: rideID, UserID: userID, DriverID: &driverID, Status: ride.StatusInProgress},
	}}
	accts := &fakeAccounts{
		users:   map[string]*auth.User{userID: {ID: userID, Name: "Asha", Mobile: "8888800001"}},
		drivers: map[string]*auth.Driver{driverID: {ID: driverID, Name: "Kiran", Mobile: "8888800002"}},
	}
	svc := NewService(store, lk, nil, nil, nil, rides, accts, nil, nil, ServiceConfig{})

	// Webhook room_finished idempotency test
	res2, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeRideVoice,
		RideID:        rideID,
		InitiatorRole: "driver",
		InitiatorID:   driverID,
	})
	if err != nil {
		t.Fatalf("second InitiateCall failed: %v", err)
	}
	lk.webhookToReturn = &livekit.WebhookEvent{
		Id:    "EV_123",
		Event: "room_finished",
		Room:  &livekit.Room{Name: res2.RoomName, Sid: "RM_999"},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/webhooks/livekit", nil)
	if err := svc.HandleWebhook(req); err != nil {
		t.Fatalf("HandleWebhook failed: %v", err)
	}
	// Duplicate delivery should be a no-op without error
	if err := svc.HandleWebhook(req); err != nil {
		t.Fatalf("duplicate HandleWebhook failed: %v", err)
	}
	sess, _ := store.GetCallByID(context.Background(), res2.CallID)
	if sess.Status != StatusEnded {
		t.Fatalf("expected ENDED after webhook room_finished, got %s", sess.Status)
	}
}

func TestLiveKitMintTokenLeastPrivilege(t *testing.T) {
	c := NewLiveKitClient("wss://ambigo-test.livekit.cloud", "devkey", "supersecretkeythatislongenough32bytes!!")
	tok, err := c.MintToken("call_abc", "user:123", "Asha", false, 15*time.Minute)
	if err != nil {
		t.Fatalf("MintToken failed: %v", err)
	}
	verifier, err := lkauth.ParseAPIToken(tok)
	if err != nil {
		t.Fatalf("ParseAPIToken failed: %v", err)
	}
	_, grants, err := verifier.Verify("supersecretkeythatislongenough32bytes!!")
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if grants.Video.Room != "call_abc" || grants.Video.RoomCreate {
		t.Fatalf("unexpected VideoGrant: %+v", grants.Video)
	}
	if grants.Video.GetCanPublishSource(livekit.TrackSource_CAMERA) {
		t.Fatalf("voice-only token must forbid TrackSource_CAMERA")
	}
	if !grants.Video.GetCanPublishSource(livekit.TrackSource_MICROPHONE) {
		t.Fatalf("voice-only token must permit TrackSource_MICROPHONE")
	}

	// Verify wss -> https normalization
	ws, httpBase := normalizeLiveKitURLs("https://rtc.ambigo.in/")
	if ws != "wss://rtc.ambigo.in" || httpBase != "https://rtc.ambigo.in" {
		t.Fatalf("unexpected URL normalization: ws=%q http=%q", ws, httpBase)
	}
}

func TestTriageAuthorizationAndHospitalRole(t *testing.T) {
	userID := uuid.NewString()
	driverID := uuid.NewString()
	hospitalID := uuid.NewString()
	otherHospitalID := uuid.NewString()
	rideID := uuid.NewString()

	store := newFakeCallStore()
	lk := &fakeRoomController{enabled: true, url: "wss://ambigo-test.livekit.cloud"}
	rides := &fakeRideLookup{rides: map[string]*ride.Ride{
		rideID: {
			ID:         rideID,
			UserID:     userID,
			DriverID:   &driverID,
			HospitalID: &hospitalID,
			Status:     ride.StatusInProgress,
		},
	}}
	svc := NewService(store, lk, nil, nil, nil, rides, &fakeAccounts{}, nil, nil, ServiceConfig{})

	// Wrong hospital MD cannot start triage call for this ride
	if _, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeTriageVideo,
		RideID:        rideID,
		InitiatorRole: "hospital_md",
		InitiatorID:   uuid.NewString(),
		HospitalCtxID: otherHospitalID,
	}); err != ErrForbidden {
		t.Fatalf("expected ErrForbidden for wrong hospital, got %v", err)
	}

	// Assigned driver can start triage video call with receiving hospital
	res, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeTriageVideo,
		RideID:        rideID,
		InitiatorRole: "driver",
		InitiatorID:   driverID,
	})
	if err != nil {
		t.Fatalf("driver triage call failed: %v", err)
	}
	if !res.CanPublishVideo {
		t.Fatalf("expected TRIAGE_VIDEO to allow video")
	}
	_ = &admin.Hospital{}
}

func TestPhase8TargetedRingingThreePartyLeaveAndIdempotency(t *testing.T) {
	userID := uuid.NewString()
	driverID := uuid.NewString()
	attendantID := uuid.NewString()
	hospitalID := uuid.NewString()
	rideID := uuid.NewString()
	mdID := uuid.NewString()
	rideStaffID := uuid.NewString()
	otherStaffID := uuid.NewString()

	store := newFakeCallStore()
	_ = store.UpsertDevicePushToken(context.Background(), DevicePushToken{AccountRole: "hospital_receptionist", AccountID: rideStaffID, Platform: "android", FCMToken: "tok_ride_staff", IsActive: true})
	_ = store.UpsertDevicePushToken(context.Background(), DevicePushToken{AccountRole: "hospital_receptionist", AccountID: otherStaffID, Platform: "android", FCMToken: "tok_other_staff", IsActive: true})
	_ = store.UpsertDevicePushToken(context.Background(), DevicePushToken{AccountRole: "hospital_md", AccountID: mdID, Platform: "android", FCMToken: "tok_md", IsActive: true})

	lk := &fakeRoomController{enabled: true, url: "wss://ambigo-test.livekit.cloud"}
	bus := eventbus.NewInMemoryBus()
	inviteCh := bus.SubscribeWithChan(eventbus.ChannelCallInvited)

	rides := &fakeRideLookup{rides: map[string]*ride.Ride{
		rideID: {
			ID:         rideID,
			UserID:     userID,
			DriverID:   &driverID,
			HospitalID: &hospitalID,
			Status:     ride.StatusInProgress,
		},
	}}
	accts := &fakeAccounts{
		attendants: map[string]*auth.AmbulanceAttendant{
			attendantID: {ID: attendantID, Name: "Arjun Paramedic", AssignedDriverID: &driverID, Active: true},
		},
		mds: map[string]*auth.HospitalMD{
			mdID: {ID: mdID, Name: "Dr Rao", HospitalID: &hospitalID},
		},
		receptionists: []auth.HospitalReceptionist{
			{ID: rideStaffID, HospitalID: hospitalID, Name: "Nurse A", Active: true, Status: "active", CanManageRides: true},
			{ID: otherStaffID, HospitalID: hospitalID, Name: "Billing Desk", Active: true, Status: "active", CanManageRides: false},
		},
	}

	svc := NewService(store, lk, nil, nil, bus, rides, accts, nil, nil, ServiceConfig{})

	// 1. Paramedic initiates TRIAGE_VIDEO -> signal targets only rideStaffID, excluding otherStaffID and mdID.
	res, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeTriageVideo,
		RideID:        rideID,
		InitiatorRole: "attendant",
		InitiatorID:   attendantID,
	})
	if err != nil {
		t.Fatalf("InitiateCall failed: %v", err)
	}
	sess, _ := store.GetCallByID(context.Background(), res.CallID)
	pushTokens := svc.collectHospitalCallPushTokens(context.Background(), sess)
	if len(pushTokens) != 1 || pushTokens[0].AccountID != rideStaffID {
		t.Fatalf("expected only ride-enabled staff push token, got %+v", pushTokens)
	}
	raw := <-inviteCh
	if !strings.Contains(string(raw), rideStaffID) || strings.Contains(string(raw), otherStaffID) || strings.Contains(string(raw), mdID) {
		t.Fatalf("unexpected target_staff_ids in CALL_INVITE: %s", string(raw))
	}

	// 2. Staff accepts (2 joined: attendant + rideStaff), then CancelCall delegates to EndCall and DeclineCall stays idempotent.
	if _, err := svc.AcceptCall(context.Background(), res.CallID, "hospital_receptionist", rideStaffID, hospitalID); err != nil {
		t.Fatalf("staff AcceptCall failed: %v", err)
	}
	if dec, err := svc.DeclineCall(context.Background(), res.CallID, "hospital_receptionist", rideStaffID, hospitalID, "declined"); err != nil || dec.Status != StatusActive {
		t.Fatalf("expected idempotent DeclineCall on active call, got status=%v err=%v", dec, err)
	}

	// 3. MD taps Video Call on the same ride -> joins existing room (3 joined participants).
	mdJoin, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeTriageVideo,
		RideID:        rideID,
		InitiatorRole: "hospital_md",
		InitiatorID:   mdID,
		HospitalCtxID: hospitalID,
	})
	if err != nil {
		t.Fatalf("MD join failed: %v", err)
	}
	if mdJoin.CallID != res.CallID || mdJoin.RoomName != res.RoomName {
		t.Fatalf("expected MD to join existing room %s, got %s", res.RoomName, mdJoin.RoomName)
	}

	// 4. MD leaves 3-way call -> call remains ACTIVE for Paramedic + Staff!
	afterMDLeave, err := svc.EndCall(context.Background(), res.CallID, "hospital_md", mdID, hospitalID)
	if err != nil {
		t.Fatalf("MD EndCall failed: %v", err)
	}
	if afterMDLeave.Status != StatusActive {
		t.Fatalf("expected call to stay ACTIVE when MD leaves 3-way call, got %s", afterMDLeave.Status)
	}

	// 5. Staff hangs up via CancelCall (even though call is ACTIVE) -> ends cleanly without ErrInvalidTransition.
	afterStaffHangup, err := svc.CancelCall(context.Background(), res.CallID, "hospital_receptionist", rideStaffID, hospitalID)
	if err != nil {
		t.Fatalf("Staff CancelCall on ACTIVE call failed: %v", err)
	}
	if afterStaffHangup.Status != StatusEnded {
		t.Fatalf("expected StatusEnded after 2nd participant leaves, got %s", afterStaffHangup.Status)
	}

	// 6. Stale dead LiveKit room reconciles cleanly instead of blocking with ErrCallerBusy.
	staleRes, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeTriageVideo,
		RideID:        rideID,
		InitiatorRole: "attendant",
		InitiatorID:   attendantID,
	})
	if err != nil {
		t.Fatalf("new InitiateCall after ended call failed: %v", err)
	}
	_ = lk.DeleteRoom(context.Background(), staleRes.RoomName) // Simulate SFU room destroyed externally
	freshRes, err := svc.InitiateCall(context.Background(), InitiateInput{
		CallType:      CallTypeTriageVideo,
		RideID:        rideID,
		InitiatorRole: "attendant",
		InitiatorID:   attendantID,
	})
	if err != nil || freshRes.CallID == staleRes.CallID {
		t.Fatalf("expected stale dead room to auto-heal and start fresh call, got res=%+v err=%v", freshRes, err)
	}
}
