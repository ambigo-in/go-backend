package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/ride"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
)

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe:0" }

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dialContext(_ context.Context, _, _ string) (net.Conn, error) {
	clientConn, serverConn := net.Pipe()
	select {
	case l.conns <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = clientConn.Close()
		_ = serverConn.Close()
		return nil, net.ErrClosed
	}
}

const testSecret = "super-secret-jwt-key-for-testing-only"
const testAPIKey = "test-api-key"

type mockRideChecker struct {
	rides map[string]*ride.Ride
}

func (m *mockRideChecker) GetRideByID(_ context.Context, rideID string) (*ride.Ride, error) {
	return m.rides[rideID], nil
}

type mockAttendantLookup struct {
	attendants map[string]*auth.AmbulanceAttendant
}

func (m *mockAttendantLookup) FindAmbulanceAttendantByID(_ context.Context, id string) (*auth.AmbulanceAttendant, error) {
	return m.attendants[id], nil
}

func mintTestJWT(t *testing.T, id, role string, exp time.Time) string {
	t.Helper()
	claims := auth.Claims{
		ID:   id,
		Role: role,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(exp),
			IssuedAt:  jwt.NewNumericDate(time.Now().Add(-1 * time.Minute)),
		},
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	s, err := tok.SignedString([]byte(testSecret))
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return s
}

func TestAuthorizeChannel(t *testing.T) {
	drvID := "drv-1"
	otherDrv := "drv-2"
	usrID := "usr-1"
	attID := "att-1"
	rideID := "ride-1"
	hospID := "hosp-1"

	rides := &mockRideChecker{
		rides: map[string]*ride.Ride{
			rideID: {
				ID:         rideID,
				UserID:     usrID,
				DriverID:   &drvID,
				HospitalID: &hospID,
			},
		},
	}
	atts := &mockAttendantLookup{
		attendants: map[string]*auth.AmbulanceAttendant{
			attID: {
				ID:               attID,
				AssignedDriverID: &drvID,
				Active:           true,
			},
		},
	}

	cases := []struct {
		name    string
		info    clientInfo
		channel string
		wantErr bool
	}{
		{"driver owns channel", clientInfo{ID: drvID, Role: "driver"}, "driver:" + drvID, false},
		{"unvrf driver owns channel", clientInfo{ID: drvID, Role: "unvrf_driver"}, "driver:" + drvID, false},
		{"driver cannot read other driver", clientInfo{ID: drvID, Role: "driver"}, "driver:" + otherDrv, true},
		{"user owns channel", clientInfo{ID: usrID, Role: "user"}, "user:" + usrID, false},
		{"driver cannot read user channel", clientInfo{ID: drvID, Role: "driver"}, "user:" + usrID, true},
		{"user watches own ride", clientInfo{ID: usrID, Role: "user"}, "ride:" + rideID, false},
		{"driver watches assigned ride", clientInfo{ID: drvID, Role: "driver"}, "ride:" + rideID, false},
		{"attendant watches driver ride", clientInfo{ID: attID, Role: "attendant"}, "ride:" + rideID, false},
		{"other driver denied ride", clientInfo{ID: otherDrv, Role: "driver"}, "ride:" + rideID, true},
		{"admin watches safety", clientInfo{ID: "adm-1", Role: "admin"}, "admin:safety", false},
		{"driver denied admin safety", clientInfo{ID: drvID, Role: "driver"}, "admin:safety", true},
		{"hospital staff watches own hospital ride", clientInfo{ID: "hosp-user-1", Role: "hospital_staff", HospitalID: hospID}, "ride:" + rideID, false},
		{"hospital md watches own hospital ride", clientInfo{ID: "md-1", Role: "hospital_md", HospitalID: hospID}, "ride:" + rideID, false},
		{"hospital receptionist watches own hospital ride", clientInfo{ID: "rec-1", Role: "hospital_receptionist", HospitalID: hospID}, "ride:" + rideID, false},
		{"hospital md denied other hospital ride", clientInfo{ID: "md-2", Role: "hospital_md", HospitalID: "hosp-other"}, "ride:" + rideID, true},
		{"hospital staff denied without hospital_id", clientInfo{ID: "hosp-user-2", Role: "hospital_staff", HospitalID: ""}, "ride:" + rideID, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := authorizeChannel(context.Background(), tc.info, tc.channel, rides, atts)
			if (err != nil) != tc.wantErr {
				t.Fatalf("authorizeChannel(%s, %s) err=%v wantErr=%v", tc.info.Role, tc.channel, err, tc.wantErr)
			}
		})
	}
}

type centrifugeWireReply struct {
	ID         uint32          `json:"id"`
	Connect    json.RawMessage `json:"connect,omitempty"`
	Subscribe  json.RawMessage `json:"subscribe,omitempty"`
	RPC        *struct {
		Data json.RawMessage `json:"data,omitempty"`
	} `json:"rpc,omitempty"`
	Push       *struct {
		Channel string `json:"channel,omitempty"`
		Pub     *struct {
			Data json.RawMessage `json:"data"`
		} `json:"pub,omitempty"`
	} `json:"push,omitempty"`
	Disconnect *struct {
		Code   uint32 `json:"code"`
		Reason string `json:"reason"`
	} `json:"disconnect,omitempty"`
	Error *struct {
		Code    uint32 `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func expectDisconnectClose(t *testing.T, conn *websocket.Conn, wantCode int) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			var ce *websocket.CloseError
			if errors.As(err, &ce) && ce.Code == wantCode {
				return
			}
			t.Fatalf("expected close code %d, got err=%v", wantCode, err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var r centrifugeWireReply
			if err := json.Unmarshal([]byte(line), &r); err == nil && r.Disconnect != nil && int(r.Disconnect.Code) == wantCode {
				return
			}
		}
	}
}

func readCentrifugeReply(t *testing.T, conn *websocket.Conn, wantID uint32) centrifugeWireReply {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("read ws message: %v", err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			var r centrifugeWireReply
			if err := json.Unmarshal([]byte(line), &r); err != nil {
				t.Fatalf("unmarshal reply %q: %v", line, err)
			}
			if wantID == 0 || r.ID == wantID || r.Disconnect != nil || r.Push != nil {
				return r
			}
		}
	}
}

func TestHub_AuthSessionEvictionRPCAndNotifier(t *testing.T) {
	locStore := location.NewMemoryStore()
	drvID := "drv-live-1"
	_ = locStore.UpdateLocation(drvID, 12.9716, 77.5946)

	var locMu sync.Mutex
	var lastLat, lastLng float64
	var declinedRide string

	hub, err := NewHub(HubConfig{
		JWTSecret:      testSecret,
		ExpectedAPIKey: testAPIKey,
		LocStore:       locStore,
		ProcessLocationFn: func(driverID, role, sessionID string, lat, lng float64) {
			locMu.Lock()
			defer locMu.Unlock()
			lastLat, lastLng = lat, lng
		},
		DeclineFn: func(_ context.Context, rideID, driverID string) {
			locMu.Lock()
			defer locMu.Unlock()
			declinedRide = rideID + ":" + driverID
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Shutdown(context.Background()) }()

	bus := eventbus.NewInMemoryBus()
	NewCentrifugeNotifier(hub, locStore).SubscribeTo(bus)

	ln := newPipeListener()
	srv := &http.Server{Handler: hub.WebsocketHandler()}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close(); _ = ln.Close() }()

	wsURL := "ws://pipe.local/connection/websocket"
	dialer := websocket.Dialer{NetDialContext: ln.dialContext}

	// 1. Invalid API key rejected before WebSocket upgrade
	_, resp, err := dialer.Dial(wsURL+"?api_key=wrong", nil)
	if err == nil || (resp != nil && resp.StatusCode != 401) {
		t.Fatalf("expected 401 on wrong api_key, got err=%v resp=%v", err, resp)
	}

	dial := func() *websocket.Conn {
		c, _, dErr := dialer.Dial(wsURL+"?api_key="+testAPIKey, nil)
		if dErr != nil {
			t.Fatalf("dial ws: %v", dErr)
		}
		return c
	}

	// 2. Expired JWT rejected cleanly
	cExp := dial()
	expiredTok := mintTestJWT(t, drvID, "driver", time.Now().Add(-5*time.Minute))
	_ = cExp.WriteJSON(map[string]any{
		"id":      1,
		"connect": map[string]any{"token": expiredTok, "data": map[string]any{"session_id": "s1"}},
	})
	expectDisconnectClose(t, cExp, 3005)
	_ = cExp.Close()

	// 3. Valid connect + subscribe + location/heartbeat/decline RPCs + EventBus notification
	tok := mintTestJWT(t, drvID, "driver", time.Now().Add(10*time.Minute))
	c1 := dial()
	defer func() { _ = c1.Close() }()
	_ = c1.WriteJSON(map[string]any{
		"id":      1,
		"connect": map[string]any{"token": tok, "data": map[string]any{"session_id": "s1"}},
	})
	rep := readCentrifugeReply(t, c1, 1)
	if len(rep.Connect) == 0 || rep.Error != nil {
		t.Fatalf("expected successful connect, got %+v", rep)
	}

	_ = c1.WriteJSON(map[string]any{
		"id":        2,
		"subscribe": map[string]any{"channel": "driver:" + drvID},
	})
	subRep := readCentrifugeReply(t, c1, 2)
	if subRep.Error != nil {
		t.Fatalf("subscribe error: %+v", subRep.Error)
	}

	// Location RPC
	_ = c1.WriteJSON(map[string]any{
		"id":  3,
		"rpc": map[string]any{"method": "location_update", "data": map[string]any{"lat": 12.98, "lng": 77.60}},
	})
	rpc1 := readCentrifugeReply(t, c1, 3)
	if rpc1.Error != nil {
		t.Fatalf("location_update rpc error: %+v", rpc1.Error)
	}
	locMu.Lock()
	if lastLat != 12.98 || lastLng != 77.60 {
		locMu.Unlock()
		t.Fatalf("expected location callback (12.98, 77.60), got (%v, %v)", lastLat, lastLng)
	}
	locMu.Unlock()

	// Heartbeat RPC
	_ = c1.WriteJSON(map[string]any{
		"id":  4,
		"rpc": map[string]any{"method": "driver_heartbeat", "data": map[string]any{}},
	})
	rpc2 := readCentrifugeReply(t, c1, 4)
	if rpc2.Error != nil || rpc2.RPC == nil || !strings.Contains(string(rpc2.RPC.Data), `"present":true`) {
		t.Fatalf("expected present:true heartbeat reply, got %+v", rpc2)
	}

	// Decline RPC
	_ = c1.WriteJSON(map[string]any{
		"id":  5,
		"rpc": map[string]any{"method": "ride_decline", "data": map[string]any{"ride_id": "r-99"}},
	})
	rpc3 := readCentrifugeReply(t, c1, 5)
	if rpc3.Error != nil {
		t.Fatalf("ride_decline rpc error: %+v", rpc3.Error)
	}
	locMu.Lock()
	if declinedRide != "r-99:"+drvID {
		locMu.Unlock()
		t.Fatalf("expected declined callback r-99:%s, got %s", drvID, declinedRide)
	}
	locMu.Unlock()

	// Offer via EventBus arrives on driver channel with BaseMessage envelope
	bus.PublishEvent(eventbus.ChannelRideDriverOffered, eventbus.RideDriverOfferedPayload{
		RideID:         "r-offer-1",
		DriverID:       drvID,
		UserID:         "u-1",
		TripDistanceKm: 4.5,
		DriverShare:    350,
		OfferExpiresIn: 30,
	})
	push := readCentrifugeReply(t, c1, 0)
	if push.Push == nil || push.Push.Pub == nil || !strings.Contains(string(push.Push.Pub.Data), `"RIDE_REQUESTED"`) {
		t.Fatalf("expected RIDE_REQUESTED push, got %+v", push)
	}

	// 4. Same-session second connection evicts c1
	c2 := dial()
	defer func() { _ = c2.Close() }()
	_ = c2.WriteJSON(map[string]any{
		"id":      1,
		"connect": map[string]any{"token": tok, "data": map[string]any{"session_id": "s1"}},
	})
	rep2 := readCentrifugeReply(t, c2, 1)
	if len(rep2.Connect) == 0 {
		t.Fatalf("expected c2 connect success, got %+v", rep2)
	}

	// c1 should receive disconnect (code 3503 force no reconnect)
	expectDisconnectClose(t, c1, 3503)

	// 5. Session replaced (s2 supersedes s1) kicks c2 with terminal 4503 and blocks s1 reconnect
	bus.PublishEvent(eventbus.ChannelAuthSessionReplaced, eventbus.AuthSessionReplacedPayload{
		UserID:    drvID,
		Role:      "driver",
		SessionID: "s2",
	})
	expectDisconnectClose(t, c2, int(DisconnectCodeSessionReplaced))

	cStale := dial()
	defer func() { _ = cStale.Close() }()
	_ = cStale.WriteJSON(map[string]any{
		"id":      1,
		"connect": map[string]any{"token": tok, "data": map[string]any{"session_id": "s1"}},
	})
	expectDisconnectClose(t, cStale, int(DisconnectCodeSessionReplaced))
}

func TestHub_AdminMultiTabAndEventBusChannels(t *testing.T) {
	locStore := location.NewMemoryStore()
	hub, err := NewHub(HubConfig{
		JWTSecret:      testSecret,
		ExpectedAPIKey: testAPIKey,
		LocStore:       locStore,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Shutdown(context.Background()) }()

	bus := eventbus.NewInMemoryBus()
	NewCentrifugeNotifier(hub, locStore).SubscribeTo(bus)

	ln := newPipeListener()
	srv := &http.Server{Handler: hub.WebsocketHandler()}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close(); _ = ln.Close() }()

	wsURL := "ws://pipe.local/connection/websocket?api_key=" + testAPIKey
	dialer := websocket.Dialer{NetDialContext: ln.dialContext}
	dial := func() *websocket.Conn {
		c, _, dErr := dialer.Dial(wsURL, nil)
		if dErr != nil {
			t.Fatalf("dial ws: %v", dErr)
		}
		return c
	}

	adminTok := mintTestJWT(t, "admin-1", "admin", time.Now().Add(time.Hour))

	// Connect Tab 1
	tab1 := dial()
	defer func() { _ = tab1.Close() }()
	_ = tab1.WriteJSON(map[string]any{
		"id":      1,
		"connect": map[string]any{"token": adminTok, "data": map[string]any{"session_id": "tab-1"}},
	})
	if rep := readCentrifugeReply(t, tab1, 1); len(rep.Connect) == 0 {
		t.Fatalf("expected tab1 connect ok, got %+v", rep)
	}

	// Connect Tab 2 with different session_id; tab1 MUST remain connected (no eviction)
	tab2 := dial()
	defer func() { _ = tab2.Close() }()
	_ = tab2.WriteJSON(map[string]any{
		"id":      1,
		"connect": map[string]any{"token": adminTok, "data": map[string]any{"session_id": "tab-2"}},
	})
	if rep := readCentrifugeReply(t, tab2, 1); len(rep.Connect) == 0 {
		t.Fatalf("expected tab2 connect ok, got %+v", rep)
	}

	// Subscribe tab1 to admin:activity, admin:approvals, admin:fleet, admin:safety, and ride:r-123
	for idx, ch := range []string{"admin:activity", "admin:approvals", "admin:fleet", "admin:safety", "ride:r-123"} {
		id := uint32(idx + 2)
		_ = tab1.WriteJSON(map[string]any{
			"id":        id,
			"subscribe": map[string]any{"channel": ch},
		})
		if sub := readCentrifugeReply(t, tab1, id); sub.Error != nil {
			t.Fatalf("subscribe %s failed: %+v", ch, sub.Error)
		}
	}

	// Verify admin:fleet uses zero-history policy
	if sz, ttl := historyPolicy("admin:fleet"); sz != 0 || ttl != 0 {
		t.Fatalf("expected zero history policy for admin:fleet, got (%d, %v)", sz, ttl)
	}

	// Publish ride requested -> arrives on admin:activity as ADMIN_ACTIVITY
	_ = bus.PublishEvent(eventbus.ChannelRideRequested, eventbus.RideRequestedPayload{
		RideID: "r-123",
		UserID: "u-1",
	})
	push := readCentrifugeReply(t, tab1, 0)
	if push.Push == nil || push.Push.Channel != "admin:activity" || !strings.Contains(string(push.Push.Pub.Data), `"ADMIN_ACTIVITY"`) {
		t.Fatalf("expected ADMIN_ACTIVITY on admin:activity, got %+v", push)
	}

	// Publish driver approval -> arrives on admin:approvals as APPROVAL_QUEUE_UPDATED
	_ = bus.PublishEvent(eventbus.ChannelAuthDriverApproved, map[string]string{"driver_id": "d-1"})
	push2 := readCentrifugeReply(t, tab1, 0)
	if push2.Push == nil || push2.Push.Channel != "admin:approvals" || !strings.Contains(string(push2.Push.Pub.Data), `"APPROVAL_QUEUE_UPDATED"`) {
		t.Fatalf("expected APPROVAL_QUEUE_UPDATED on admin:approvals, got %+v", push2)
	}
}

func TestHub_RevokedTokenRejected(t *testing.T) {
	hub, err := NewHub(HubConfig{
		JWTSecret:      testSecret,
		ExpectedAPIKey: testAPIKey,
		IsTokenRevoked: func(userID string, _ time.Time) bool {
			return userID == "revoked-user"
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Shutdown(context.Background()) }()

	pl := newPipeListener()
	defer func() { _ = pl.Close() }()
	srv := &http.Server{Handler: hub.WebsocketHandler()}
	go func() { _ = srv.Serve(pl) }()
	defer func() { _ = srv.Close() }()

	tok := mintTestJWT(t, "revoked-user", "user", time.Now().Add(10*time.Minute))
	d := websocket.Dialer{NetDialContext: pl.dialContext}
	hdr := http.Header{"X-API-Key": []string{testAPIKey}}
	conn, _, err := d.Dial("ws://pipe/connection/websocket", hdr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	_ = conn.WriteJSON(map[string]any{
		"id":      1,
		"connect": map[string]any{"token": tok},
	})
	expectDisconnectClose(t, conn, 3500)
}

