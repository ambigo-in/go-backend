package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ambigo-backend/api/middleware"
	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/calling"
	"ambigo-backend/internal/ride"
	"github.com/google/uuid"
	"github.com/livekit/protocol/livekit"
)

type stubLK struct {
	enabled bool
	url     string
}

func (s *stubLK) Enabled() bool     { return s.enabled }
func (s *stubLK) ClientURL() string { return s.url }
func (s *stubLK) CreateRoom(_ context.Context, _ string, _ uint32, _ uint32) (string, error) {
	return "RM_1", nil
}
func (s *stubLK) DeleteRoom(_ context.Context, _ string) error { return nil }
func (s *stubLK) ListRoomParticipants(_ context.Context, _ string) ([]string, bool, error) {
	return nil, true, nil
}
func (s *stubLK) RemoveParticipant(_ context.Context, _, _ string) error { return nil }
func (s *stubLK) MintToken(room, identity, _ string, _ bool, _ time.Duration) (string, error) {
	return "tok_" + room + "_" + identity, nil
}
func (s *stubLK) ReceiveWebhook(_ *http.Request) (*livekit.WebhookEvent, error) {
	return &livekit.WebhookEvent{Id: "ev_1", Event: "room_started", Room: &livekit.Room{Name: "missing"}}, nil
}

type stubStore struct {
	toks  []calling.DevicePushToken
	calls map[string]*calling.CallSession
}

func newStubStore() *stubStore {
	return &stubStore{calls: make(map[string]*calling.CallSession)}
}

func (s *stubStore) UpsertDevicePushToken(_ context.Context, tok calling.DevicePushToken) error {
	s.toks = append(s.toks, tok)
	return nil
}
func (s *stubStore) ListActivePushTokens(_ context.Context, role, accountID string) ([]calling.DevicePushToken, error) {
	var out []calling.DevicePushToken
	for _, tok := range s.toks {
		if tok.AccountRole == role && tok.AccountID == accountID && tok.IsActive {
			out = append(out, tok)
		}
	}
	return out, nil
}
func (s *stubStore) DisableVoIPToken(_ context.Context, _ string) error                   { return nil }
func (s *stubStore) DeactivateOtherDeviceTokens(_ context.Context, _, _, _ string) error { return nil }
func (s *stubStore) DeactivatePushTokensByAccount(_ context.Context, _, _ string) error   { return nil }
func (s *stubStore) HasActiveCall(_ context.Context, _, _ string) (bool, error)           { return false, nil }
func (s *stubStore) CreateCallSession(_ context.Context, sess *calling.CallSession, _ []calling.CallParticipant) error {
	sess.ID = uuid.NewString()
	sess.InitiatedAt = time.Now()
	cp := *sess
	s.calls[sess.ID] = &cp
	return nil
}
func (s *stubStore) GetCallByID(_ context.Context, id string) (*calling.CallSession, error) {
	c := s.calls[id]
	if c == nil {
		return nil, nil
	}
	cp := *c
	return &cp, nil
}
func (s *stubStore) GetCallByRoomName(_ context.Context, _ string) (*calling.CallSession, error) {
	return nil, nil
}
func (s *stubStore) TransitionCallStatus(_ context.Context, id string, _ []calling.CallStatus, to calling.CallStatus, reason *string, _ bool) (*calling.CallSession, error) {
	c := s.calls[id]
	if c == nil {
		return nil, calling.ErrNotFound
	}
	c.Status = to
	c.EndReason = reason
	cp := *c
	return &cp, nil
}
func (s *stubStore) UpdateCallRoomSID(_ context.Context, _, _ string) error       { return nil }
func (s *stubStore) UpdateParticipantState(_ context.Context, _, _, _ string) error { return nil }
func (s *stubStore) UpsertParticipantState(_ context.Context, _, _, _, _, _, _ string, _ bool) error {
	return nil
}
func (s *stubStore) CountJoinedParticipants(_ context.Context, _ string) (int, error) {
	return 0, nil
}
func (s *stubStore) GetActiveCallsForEntity(_ context.Context, _, _, _ string) ([]calling.CallSession, error) {
	return nil, nil
}
func (s *stubStore) ListCallsByRide(_ context.Context, _ string) ([]calling.CallSession, error) {
	return nil, nil
}
func (s *stubStore) ListExpiredRingingCalls(_ context.Context, _ time.Duration) ([]calling.CallSession, error) {
	return nil, nil
}
func (s *stubStore) ListActiveRideCalls(_ context.Context, rideID string) ([]calling.CallSession, error) {
	var out []calling.CallSession
	for _, c := range s.calls {
		if c.RideID != nil && *c.RideID == rideID && !c.Status.IsTerminal() {
			out = append(out, *c)
		}
	}
	return out, nil
}
func (s *stubStore) RecordWebhookEvent(_ context.Context, _, _, _ string) (bool, error) {
	return true, nil
}

type stubRides struct {
	r *ride.Ride
}

func (s *stubRides) GetRideByID(_ context.Context, id string) (*ride.Ride, error) {
	if s.r != nil && s.r.ID == id {
		return s.r, nil
	}
	return nil, nil
}

type stubAccounts struct{}

func (s *stubAccounts) FindUserByID(_ context.Context, _ string) (*auth.User, error)     { return nil, nil }
func (s *stubAccounts) FindDriverByID(_ context.Context, _ string) (*auth.Driver, error) { return nil, nil }
func (s *stubAccounts) FindAmbulanceAttendantByID(_ context.Context, _ string) (*auth.AmbulanceAttendant, error) {
	return nil, nil
}
func (s *stubAccounts) FindHospitalMDByID(_ context.Context, _ string) (*auth.HospitalMD, error) {
	return nil, nil
}
func (s *stubAccounts) FindHospitalMDByHospitalID(_ context.Context, _ string) (*auth.HospitalMD, error) {
	return nil, nil
}
func (s *stubAccounts) FindHospitalReceptionistByID(_ context.Context, _ string) (*auth.HospitalReceptionist, error) {
	return nil, nil
}
func (s *stubAccounts) GetUserFCMToken(_ context.Context, _ string) (*string, error)   { return nil, nil }
func (s *stubAccounts) GetDriverFCMToken(_ context.Context, _ string) (*string, error) { return nil, nil }

var _ = admin.Hospital{}

func withActorCtx(req *http.Request, id, role string) *http.Request {
	ctx := context.WithValue(req.Context(), middleware.UserIDKey, id)
	ctx = context.WithValue(ctx, middleware.UserRoleKey, role)
	return req.WithContext(ctx)
}

func TestCallingHandlerTokenRegistrationAndCallLifecycle(t *testing.T) {
	userID := uuid.NewString()
	driverID := uuid.NewString()
	rideID := uuid.NewString()
	store := newStubStore()
	svc := calling.NewService(
		store,
		&stubLK{enabled: true, url: "wss://lk.ambigo.test"},
		nil, nil, nil,
		&stubRides{r: &ride.Ride{ID: rideID, UserID: userID, DriverID: &driverID, Status: ride.StatusAssigned}},
		&stubAccounts{},
		nil, nil,
		calling.ServiceConfig{},
	)
	h := NewCallingHandler(svc)

	// 1. Register iOS PushKit + FCM dual tokens
	tokReq := httptest.NewRequest(http.MethodPost, "/api/v2/devices/push-tokens", bytes.NewBufferString(`{
		"device_id":"dev-ios-1",
		"platform":"ios",
		"fcm_token":"fcm-1",
		"apns_voip_token":"voip-hex-1",
		"apns_env":"sandbox"
	}`))
	tokReq = withActorCtx(tokReq, userID, "user")
	rec := httptest.NewRecorder()
	h.HandleRegisterPushTokens(rec, tokReq)
	if rec.Code != http.StatusOK || len(store.toks) != 1 || store.toks[0].APNsVoIPToken != "voip-hex-1" {
		t.Fatalf("unexpected token registration: code=%d len=%d", rec.Code, len(store.toks))
	}

	// 2. Initiate ride call
	initReq := httptest.NewRequest(http.MethodPost, "/api/v2/calls/initiate", bytes.NewBufferString(`{
		"call_type":"RIDE_VOICE",
		"ride_id":"`+rideID+`"
	}`))
	initReq = withActorCtx(initReq, userID, "user")
	rec2 := httptest.NewRecorder()
	h.HandleInitiateCall(rec2, initReq)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on initiate, got %d (%s)", rec2.Code, rec2.Body.String())
	}
	var initBody calling.InitiateResult
	if err := json.Unmarshal(rec2.Body.Bytes(), &initBody); err != nil || initBody.CallID == "" {
		t.Fatalf("invalid initiate response: %v body=%s", err, rec2.Body.String())
	}

	// 3. Centrifuge RPC call_ringing updates call status
	if err := h.HandleCallRingingRPC(context.Background(), initBody.CallID, "driver", driverID, ""); err != nil {
		t.Fatalf("HandleCallRingingRPC failed: %v", err)
	}
}

type stubPushSender struct {
	tokens []string
}

func (p *stubPushSender) SendDataMessage(_ context.Context, token string, _ map[string]string) error {
	p.tokens = append(p.tokens, token)
	return nil
}

type stubHospitalStaffAccounts struct {
	stubAccounts
	staffByHospital map[string][]auth.HospitalReceptionist
}

func (s *stubHospitalStaffAccounts) ListReceptionistsByHospital(_ context.Context, hospitalID string) ([]auth.HospitalReceptionist, error) {
	return s.staffByHospital[hospitalID], nil
}

func TestCallingTriageVideoWakesHospitalStaff(t *testing.T) {
	hospID := uuid.NewString()
	driverID := uuid.NewString()
	rideID := uuid.NewString()
	staff1ID := uuid.NewString()
	staff2ID := uuid.NewString()
	billingID := uuid.NewString()

	store := newStubStore()
	store.toks = []calling.DevicePushToken{
		{ID: "t1", AccountRole: "hospital_receptionist", AccountID: staff1ID, Platform: "android", FCMToken: "fcm-er-doc", IsActive: true},
		{ID: "t2", AccountRole: "hospital_receptionist", AccountID: staff2ID, Platform: "android", FCMToken: "fcm-nurse", IsActive: true},
		{ID: "t3", AccountRole: "hospital_receptionist", AccountID: billingID, Platform: "android", FCMToken: "fcm-billing", IsActive: true},
	}
	pusher := &stubPushSender{}
	accounts := &stubHospitalStaffAccounts{
		staffByHospital: map[string][]auth.HospitalReceptionist{
			hospID: {
				{ID: staff1ID, HospitalID: hospID, Active: true, Status: "active", Role: "ER Doctor", CanManageRides: true},
				{ID: staff2ID, HospitalID: hospID, Active: true, Status: "active", Role: "Triage Nurse", CanManageRides: true},
				{ID: billingID, HospitalID: hospID, Active: true, Status: "active", Role: "Billing", CanManageRides: false},
			},
		},
	}

	svc := calling.NewService(
		store,
		&stubLK{enabled: true, url: "wss://lk.ambigo.test"},
		nil, pusher, nil,
		&stubRides{r: &ride.Ride{ID: rideID, UserID: uuid.NewString(), DriverID: &driverID, HospitalID: &hospID, Status: ride.StatusInProgress}},
		accounts,
		nil, nil,
		calling.ServiceConfig{},
	)
	h := NewCallingHandler(svc)

	initReq := httptest.NewRequest(http.MethodPost, "/api/v2/calls/initiate", bytes.NewBufferString(`{
		"call_type":"TRIAGE_VIDEO",
		"ride_id":"`+rideID+`"
	}`))
	initReq = withActorCtx(initReq, driverID, "driver")
	rec := httptest.NewRecorder()
	h.HandleInitiateCall(rec, initReq)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on TRIAGE_VIDEO initiate, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Give async push wake goroutine a brief moment to deliver.
	deadline := time.Now().Add(500 * time.Millisecond)
	for len(pusher.tokens) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(pusher.tokens) != 2 {
		t.Fatalf("expected 2 hospital staff push wakes, got %v", pusher.tokens)
	}
}

func TestCallingSimultaneousTriageVideoResolvesGlare(t *testing.T) {
	hospID := uuid.NewString()
	driverID := uuid.NewString()
	staffID := uuid.NewString()
	rideID := uuid.NewString()

	store := newStubStore()
	svc := calling.NewService(
		store,
		&stubLK{enabled: true, url: "wss://lk.ambigo.test"},
		nil, nil, nil,
		&stubRides{r: &ride.Ride{ID: rideID, UserID: uuid.NewString(), DriverID: &driverID, HospitalID: &hospID, Status: ride.StatusInProgress}},
		&stubHospitalStaffAccounts{},
		nil, nil,
		calling.ServiceConfig{},
	)
	h := NewCallingHandler(svc)

	// Driver initiates TRIAGE_VIDEO first
	r1 := httptest.NewRequest(http.MethodPost, "/api/v2/calls/initiate", bytes.NewBufferString(`{"call_type":"TRIAGE_VIDEO","ride_id":"`+rideID+`"}`))
	r1 = withActorCtx(r1, driverID, "driver")
	rec1 := httptest.NewRecorder()
	h.HandleInitiateCall(rec1, r1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected 200 for first initiate, got %d (%s)", rec1.Code, rec1.Body.String())
	}
	var res1 calling.InitiateResult
	_ = json.Unmarshal(rec1.Body.Bytes(), &res1)

	// Hospital staff initiates TRIAGE_VIDEO simultaneously on same ride
	r2 := httptest.NewRequest(http.MethodPost, "/api/v2/calls/initiate", bytes.NewBufferString(`{"call_type":"TRIAGE_VIDEO","ride_id":"`+rideID+`"}`))
	r2 = withActorCtx(r2, staffID, "hospital_receptionist")
	r2 = r2.WithContext(context.WithValue(r2.Context(), middleware.HospitalIDKey, hospID))
	rec2 := httptest.NewRecorder()
	h.HandleInitiateCall(rec2, r2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on simultaneous glare initiate, got %d (%s)", rec2.Code, rec2.Body.String())
	}
	var res2 calling.InitiateResult
	_ = json.Unmarshal(rec2.Body.Bytes(), &res2)

	if len(store.calls) != 1 {
		t.Fatalf("expected exactly 1 shared call session after glare, got %d", len(store.calls))
	}
	if res2.CallID != res1.CallID || res2.RoomName != res1.RoomName {
		t.Fatalf("expected peer to join same call/room (%s/%s), got (%s/%s)", res1.CallID, res1.RoomName, res2.CallID, res2.RoomName)
	}
	if res2.Status != calling.StatusActive {
		t.Fatalf("expected joined call to transition to ACTIVE, got %s", res2.Status)
	}
}
