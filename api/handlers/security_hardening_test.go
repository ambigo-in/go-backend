package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ambigo-backend/api/middleware"
	"ambigo-backend/config"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/ids"
	"ambigo-backend/internal/ride"
	"ambigo-backend/internal/storage"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestRideDetailsDTOs_StripSensitiveFields(t *testing.T) {
	secretJWT := "eyJhbGciOiJIUzI1NiJ9.secret.sig"
	secretFCM := "fcm-device-token"

	drvJSON, err := json.Marshal(rideDriverDetails{
		ID:          "drv-1",
		Name:        "Driver Name",
		Mobile:      "9876543210",
		Photo:       "drivers/drv-1/portrait.jpg",
		VehicleType: "BLS",
		VehicleReg:  "TS09AB1234",
	})
	if err != nil {
		t.Fatalf("marshal rideDriverDetails: %v", err)
	}
	for _, forbidden := range []string{"jwt_token", "fcm_token", "wallet_details", "wallet_balance", "wallet_verified", "account_no", "ifsc_code", "dl_number", "rc_number"} {
		if strings.Contains(string(drvJSON), forbidden) {
			t.Fatalf("rideDriverDetails leaked %q: %s", forbidden, string(drvJSON))
		}
	}

	usrJSON, err := json.Marshal(rideUserDetails{
		ID:     "usr-1",
		Name:   "Patient Name",
		Mobile: "9123456789",
	})
	if err != nil {
		t.Fatalf("marshal rideUserDetails: %v", err)
	}
	for _, forbidden := range []string{"jwt_token", "fcm_token", "referral_code"} {
		if strings.Contains(string(usrJSON), forbidden) {
			t.Fatalf("rideUserDetails leaked %q: %s", forbidden, string(usrJSON))
		}
	}

	// Auth models themselves must also never serialize jwt_token or fcm_token.
	rawUser, err := json.Marshal(&auth.User{
		ID:       "usr-1",
		Name:     "User",
		Mobile:   "9123456789",
		JWTToken: &secretJWT,
		FCMToken: &secretFCM,
	})
	if err != nil {
		t.Fatalf("marshal auth.User: %v", err)
	}
	if strings.Contains(string(rawUser), secretJWT) || strings.Contains(string(rawUser), secretFCM) {
		t.Fatalf("auth.User serialized token secrets: %s", string(rawUser))
	}

	rawDriver, err := json.Marshal(&auth.Driver{
		ID:       "drv-1",
		Name:     "Driver",
		Mobile:   "9876543210",
		JWTToken: &secretJWT,
		FCMToken: &secretFCM,
	})
	if err != nil {
		t.Fatalf("marshal auth.Driver: %v", err)
	}
	if strings.Contains(string(rawDriver), secretJWT) || strings.Contains(string(rawDriver), secretFCM) {
		t.Fatalf("auth.Driver serialized token secrets: %s", string(rawDriver))
	}
}

func TestRevokedUserRejectedOnMediaAndWS(t *testing.T) {
	secret := "test-jwt-secret-key"
	userID := "user-deleted-1"
	tok, err := auth.GenerateAccessToken(userID, "user", secret)
	if err != nil {
		t.Fatalf("GenerateAccessToken: %v", err)
	}
	middleware.RevokeUserTokens(userID)
	// Allow RevokeUserTokens timestamp (now) >= IssuedAt (truncated to second by JWT NumericDate).
	time.Sleep(10 * time.Millisecond)

	// Media endpoint must reject revoked account with 401 before streaming GCS.
	mediaHandler := NewMediaHandler(&storage.StorageService{}, secret)
	mReq := httptest.NewRequest(http.MethodGet, "/api/v2/media/view?path=public/banner.jpg", nil)
	mReq.Header.Set("Authorization", "Bearer "+tok)
	mRR := httptest.NewRecorder()
	mediaHandler.HandleViewMedia(mRR, mReq)
	if mRR.Code != http.StatusUnauthorized {
		t.Fatalf("HandleViewMedia status = %d, want 401; body: %s", mRR.Code, mRR.Body.String())
	}

	// Legacy WS endpoint must reject revoked account with 401 before upgrading.
	wReq := httptest.NewRequest(http.MethodGet, "/ws?api_key=k1&token="+tok, nil)
	wRR := httptest.NewRecorder()
	ServeWS(nil, &config.AppConfig{APIKey: "k1", JWTSecret: secret}, wRR, wReq)
	if wRR.Code != http.StatusUnauthorized {
		t.Fatalf("ServeWS status = %d, want 401; body: %s", wRR.Code, wRR.Body.String())
	}
}

type fakeRideRow struct {
	r   *ride.Ride
	err error
}

func (f fakeRideRow) Scan(dest ...any) error {
	if f.err != nil {
		return f.err
	}
	if f.r == nil {
		return pgx.ErrNoRows
	}
	*(dest[0].(*string)) = f.r.ID
	*(dest[1].(*sql.NullString)) = sql.NullString{String: f.r.UserID, Valid: f.r.UserID != ""}
	if f.r.DriverID != nil {
		*(dest[2].(*sql.NullString)) = sql.NullString{String: *f.r.DriverID, Valid: true}
	}
	if f.r.HospitalID != nil {
		*(dest[4].(*sql.NullString)) = sql.NullString{String: *f.r.HospitalID, Valid: true}
	}
	*(dest[6].(*string)) = string(f.r.Status)
	*(dest[7].(*[]byte)) = []byte(`{"type":"Point","coordinates":[77.59,12.97]}`)
	*(dest[8].(*string)) = f.r.PickupAddress
	*(dest[9].(*string)) = f.r.PickupH3Cell
	*(dest[10].(*[]byte)) = []byte(`{"type":"Point","coordinates":[77.60,12.98]}`)
	*(dest[11].(*string)) = f.r.DropAddress
	*(dest[28].(*time.Time)) = time.Now()
	return nil
}

type fakeEmptyRows struct{}

func (fakeEmptyRows) Close()                                       {}
func (fakeEmptyRows) Err() error                                   { return nil }
func (fakeEmptyRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (fakeEmptyRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (fakeEmptyRows) Next() bool                                   { return false }
func (fakeEmptyRows) Scan(...any) error                            { return nil }
func (fakeEmptyRows) Values() ([]any, error)                       { return nil, nil }
func (fakeEmptyRows) RawValues() [][]byte                          { return nil }
func (fakeEmptyRows) Conn() *pgx.Conn                              { return nil }

type fakeRideDBTX struct {
	t                 *testing.T
	ridesByID         map[string]*ride.Ride
	activeByDriverID  map[string]*ride.Ride
	globalActiveRides []*ride.Ride
}

func (db *fakeRideDBTX) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func (db *fakeRideDBTX) Query(_ context.Context, sqlStr string, _ ...any) (pgx.Rows, error) {
	if strings.Contains(sqlStr, "FROM rides WHERE status = ANY") {
		db.t.Fatalf("unexpected global ListRidesByStatus fallback query: %s", sqlStr)
	}
	return fakeEmptyRows{}, nil
}

func (db *fakeRideDBTX) QueryRow(_ context.Context, sqlStr string, args ...any) pgx.Row {
	if strings.Contains(sqlStr, "WHERE id=$1::uuid") && len(args) > 0 {
		id, _ := args[0].(string)
		return fakeRideRow{r: db.ridesByID[id]}
	}
	if strings.Contains(sqlStr, "user_id=$1::uuid OR driver_id=$1::uuid") && len(args) > 0 {
		driverID, _ := args[0].(string)
		return fakeRideRow{r: db.activeByDriverID[driverID]}
	}
	return fakeRideRow{err: pgx.ErrNoRows}
}

func withRoleCtx(r *http.Request, userID, role string) *http.Request {
	ctx := context.WithValue(r.Context(), middleware.UserIDKey, userID)
	ctx = context.WithValue(ctx, middleware.UserRoleKey, role)
	return r.WithContext(ctx)
}

func TestAttendantSecurity_CurrentRideContactAndCondition(t *testing.T) {
	driver1 := ids.New()
	driver2 := ids.New()
	user1 := ids.New()
	user2 := ids.New()
	attAssigned := ids.New()
	attOtherDriver := ids.New()
	attUnassigned := ids.New()
	attInactive := ids.New()
	ride1ID := ids.New()
	ride2ID := ids.New()
	rideSearchingID := ids.New()

	attendants := map[string]*auth.AmbulanceAttendant{
		attAssigned:    {ID: attAssigned, Active: true, AssignedDriverID: &driver1},
		attOtherDriver: {ID: attOtherDriver, Active: true, AssignedDriverID: &driver2},
		attUnassigned:  {ID: attUnassigned, Active: true, AssignedDriverID: nil},
		attInactive:    {ID: attInactive, Active: false, AssignedDriverID: &driver1},
	}

	ride1 := &ride.Ride{ID: ride1ID, UserID: user1, DriverID: &driver1, Status: ride.StatusInProgress}
	ride2 := &ride.Ride{ID: ride2ID, UserID: user2, DriverID: &driver2, Status: ride.StatusInProgress}
	rideSearching := &ride.Ride{ID: rideSearchingID, UserID: user1, DriverID: nil, Status: ride.StatusSearching}

	db := &fakeRideDBTX{
		t: t,
		ridesByID: map[string]*ride.Ride{
			ride1ID:         ride1,
			ride2ID:         ride2,
			rideSearchingID: rideSearching,
		},
		activeByDriverID: map[string]*ride.Ride{
			driver1: ride1,
		},
		globalActiveRides: []*ride.Ride{ride1},
	}

	rtSpy := &fakeRideRealtime{}
	h := &HospitalDashboardHandler{
		RideStore: ride.NewStoreWithDB(db),
		Realtime:  rtSpy,
		findAttendant: func(_ context.Context, id string) (*auth.AmbulanceAttendant, error) {
			return attendants[id], nil
		},
	}

	t.Run("current_ride_assigned_driver_has_ride", func(t *testing.T) {
		req := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/attendant/rides/current", nil), attAssigned, "attendant")
		rr := httptest.NewRecorder()
		h.HandleAttendantCurrentRide(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if out["found"] != true {
			t.Fatalf("expected found=true, got %v", out)
		}
	})

	t.Run("current_ride_assigned_driver_idle_no_global_leak", func(t *testing.T) {
		req := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/attendant/rides/current", nil), attOtherDriver, "attendant")
		rr := httptest.NewRecorder()
		h.HandleAttendantCurrentRide(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if out["found"] != false {
			t.Fatalf("expected found=false when assigned driver has no active ride, got %v", out)
		}
	})

	t.Run("current_ride_unassigned_attendant_no_global_leak", func(t *testing.T) {
		req := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/attendant/rides/current", nil), attUnassigned, "attendant")
		rr := httptest.NewRecorder()
		h.HandleAttendantCurrentRide(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		if out["found"] != false {
			t.Fatalf("expected found=false for unassigned attendant, got %v", out)
		}
	})

	t.Run("current_ride_inactive_attendant_forbidden", func(t *testing.T) {
		req := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/attendant/rides/current", nil), attInactive, "attendant")
		rr := httptest.NewRecorder()
		h.HandleAttendantCurrentRide(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403; body=%s", rr.Code, rr.Body.String())
		}
	})

	t.Run("hospital_contact_blocks_other_driver_unassigned_and_inactive", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			attID  string
			rideID string
			want   int
		}{
			{"other driver attendant", attOtherDriver, ride1ID, http.StatusForbidden},
			{"unassigned attendant", attUnassigned, ride1ID, http.StatusForbidden},
			{"inactive attendant", attInactive, ride1ID, http.StatusForbidden},
			{"unassigned ride", attAssigned, rideSearchingID, http.StatusForbidden},
			{"assigned attendant passes auth", attAssigned, ride1ID, http.StatusBadRequest},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/attendant/hospital/contact", bytes.NewBufferString(`{"ride_id":"`+tc.rideID+`"}`)), tc.attID, "attendant")
				rr := httptest.NewRecorder()
				h.HandleAttendantHospitalContact(rr, req)
				if rr.Code != tc.want {
					t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
				}
			})
		}
	})

	t.Run("condition_update_authorization", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			userID string
			role   string
			rideID string
			want   int
		}{
			{"attendant wrong driver", attOtherDriver, "attendant", ride1ID, http.StatusForbidden},
			{"attendant unassigned", attUnassigned, "attendant", ride1ID, http.StatusForbidden},
			{"attendant inactive", attInactive, "attendant", ride1ID, http.StatusForbidden},
			{"attendant ride has no driver", attAssigned, "attendant", rideSearchingID, http.StatusForbidden},
			{"wrong patient user", user2, "user", ride1ID, http.StatusForbidden},
			{"attendant assigned driver allowed", attAssigned, "attendant", ride1ID, http.StatusOK},
			{"ride owner user allowed", user1, "user", ride1ID, http.StatusOK},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := `{"ride_id":"` + tc.rideID + `","level":"serious","note":"check"}`
				req := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/rides/condition", bytes.NewBufferString(body)), tc.userID, tc.role)
				rr := httptest.NewRecorder()
				h.HandleUpdateRideCondition(rr, req)
				if rr.Code != tc.want {
					t.Fatalf("status = %d, want %d; body=%s", rr.Code, tc.want, rr.Body.String())
				}
				if tc.want == http.StatusOK {
					var resp map[string]any
					if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
						t.Fatalf("unmarshal response: %v", err)
					}
					cu, _ := resp["condition_update"].(map[string]any)
					if cu == nil || cu["id"] == "" || cu["source"] == "" {
						t.Fatalf("expected condition_update metadata (id, source), got %v", resp)
					}
				}
			})
		}
	})

	t.Run("ride_chat_text_and_image_security", func(t *testing.T) {
		hosp1 := ids.New()
		hosp2 := ids.New()
		ride1.HospitalID = &hosp1

		// Assigned attendant can send text message (and PublishToHospital + sender_role emitted)
		rtSpy.hospitalPubs = nil
		req := withRoleCtx(
			httptest.NewRequest(http.MethodPost, "/api/v2/rides/chat", bytes.NewBufferString(`{"ride_id":"`+ride1ID+`","body":"SpO2 96%, stable"}`)),
			attAssigned,
			"attendant",
		)
		rr := httptest.NewRecorder()
		h.HandleSendRideChat(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("attendant send text status = %d, want 200; body=%s", rr.Code, rr.Body.String())
		}
		var sentChat ride.ChatMessage
		if err := json.Unmarshal(rr.Body.Bytes(), &sentChat); err != nil || sentChat.SenderRole != "Paramedic" {
			t.Fatalf("expected sender_role=Paramedic, got %+v (err=%v)", sentChat, err)
		}
		if len(rtSpy.hospitalPubs) != 1 || rtSpy.hospitalPubs[0] != hosp1 {
			t.Fatalf("expected PublishToHospital(%s), got %v", hosp1, rtSpy.hospitalPubs)
		}

		// Blank message rejected
		reqBlank := withRoleCtx(
			httptest.NewRequest(http.MethodPost, "/api/v2/rides/chat", bytes.NewBufferString(`{"ride_id":"`+ride1ID+`","body":"   "}`)),
			attAssigned,
			"attendant",
		)
		rrBlank := httptest.NewRecorder()
		h.HandleSendRideChat(rrBlank, reqBlank)
		if rrBlank.Code != http.StatusBadRequest {
			t.Fatalf("blank text status = %d, want 400", rrBlank.Code)
		}

		// Wrong attendant rejected
		reqOther := withRoleCtx(
			httptest.NewRequest(http.MethodPost, "/api/v2/rides/chat", bytes.NewBufferString(`{"ride_id":"`+ride1ID+`","body":"hi"}`)),
			attOtherDriver,
			"attendant",
		)
		rrOther := httptest.NewRecorder()
		h.HandleSendRideChat(rrOther, reqOther)
		if rrOther.Code != http.StatusForbidden {
			t.Fatalf("other attendant text status = %d, want 403", rrOther.Code)
		}

		// Non-image upload rejected
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("ride_id", ride1ID)
		fw, _ := mw.CreateFormFile("image", "bad.txt")
		_, _ = fw.Write([]byte("plain text not an image"))
		_ = mw.Close()
		reqBadImg := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/rides/chat/image", &buf), attAssigned, "attendant")
		reqBadImg.Header.Set("Content-Type", mw.FormDataContentType())
		rrBadImg := httptest.NewRecorder()
		h.HandleSendRideChatImage(rrBadImg, reqBadImg)
		if rrBadImg.Code != http.StatusBadRequest {
			t.Fatalf("non-image upload status = %d, want 400; body=%s", rrBadImg.Code, rrBadImg.Body.String())
		}

		// Hospital reply enforces hospital ownership
		reqHosp2 := withRoleCtx(
			httptest.NewRequest(http.MethodPost, "/api/v2/hospital/rides/chat", bytes.NewBufferString(`{"ride_id":"`+ride1ID+`","body":"Bay 2 ready"}`)),
			ids.New(),
			"hospital_receptionist",
		)
		reqHosp2 = reqHosp2.WithContext(context.WithValue(reqHosp2.Context(), middleware.HospitalIDKey, hosp2))
		rrHosp2 := httptest.NewRecorder()
		h.HandleHospitalSendRideChat(rrHosp2, reqHosp2)
		if rrHosp2.Code != http.StatusForbidden {
			t.Fatalf("wrong hospital reply status = %d, want 403", rrHosp2.Code)
		}

		reqHosp1 := withRoleCtx(
			httptest.NewRequest(http.MethodPost, "/api/v2/hospital/rides/chat", bytes.NewBufferString(`{"ride_id":"`+ride1ID+`","body":"Bay 2 ready"}`)),
			ids.New(),
			"hospital_receptionist",
		)
		reqHosp1 = reqHosp1.WithContext(context.WithValue(reqHosp1.Context(), middleware.HospitalIDKey, hosp1))
		rrHosp1 := httptest.NewRecorder()
		h.HandleHospitalSendRideChat(rrHosp1, reqHosp1)
		if rrHosp1.Code != http.StatusOK {
			t.Fatalf("assigned hospital reply status = %d, want 200; body=%s", rrHosp1.Code, rrHosp1.Body.String())
		}
		var hospChat ride.ChatMessage
		if err := json.Unmarshal(rrHosp1.Body.Bytes(), &hospChat); err != nil || hospChat.SenderRole == "" {
			t.Fatalf("expected non-empty sender_role on hospital reply, got %+v", hospChat)
		}

		// Hospital image upload rejects non-image payloads and cross-hospital callers
		var hBuf bytes.Buffer
		hmw := multipart.NewWriter(&hBuf)
		_ = hmw.WriteField("ride_id", ride1ID)
		hfw, _ := hmw.CreateFormFile("image", "bad.txt")
		_, _ = hfw.Write([]byte("not-an-image"))
		_ = hmw.Close()
		reqHospImg := withRoleCtx(httptest.NewRequest(http.MethodPost, "/api/v2/hospital/rides/chat/image", &hBuf), ids.New(), "hospital_receptionist")
		reqHospImg = reqHospImg.WithContext(context.WithValue(reqHospImg.Context(), middleware.HospitalIDKey, hosp1))
		reqHospImg.Header.Set("Content-Type", hmw.FormDataContentType())
		rrHospImg := httptest.NewRecorder()
		h.HandleHospitalSendRideChatImage(rrHospImg, reqHospImg)
		if rrHospImg.Code != http.StatusBadRequest {
			t.Fatalf("hospital non-image upload status = %d, want 400", rrHospImg.Code)
		}

		// Ride chat media ACL allows ambulance/hospital/admin, denies patient (user) & strangers
		mh := &MediaHandler{
			RideStore:      ride.NewStoreWithDB(db),
			AttendantStore: fakeAttendantMap(attendants),
		}
		mediaPath := "rides/" + ride1ID + "/chat/" + ids.New() + ".jpg"
		if mh.authorizeRideMediaAccess(context.Background(), &auth.Claims{ID: user1, Role: "user"}, mediaPath) {
			t.Fatalf("expected patient user1 denied from clinical chat media")
		}
		if !mh.authorizeRideMediaAccess(context.Background(), &auth.Claims{ID: driver1, Role: "driver"}, mediaPath) {
			t.Fatalf("expected driver1 allowed to view ride media")
		}
		if !mh.authorizeRideMediaAccess(context.Background(), &auth.Claims{ID: attAssigned, Role: "attendant"}, mediaPath) {
			t.Fatalf("expected assigned attendant allowed to view ride media")
		}
		if !mh.authorizeRideMediaAccess(context.Background(), &auth.Claims{ID: ids.New(), Role: "hospital_receptionist", HospitalID: hosp1}, mediaPath) {
			t.Fatalf("expected assigned hospital staff allowed to view ride media")
		}
		if mh.authorizeRideMediaAccess(context.Background(), &auth.Claims{ID: user2, Role: "user"}, mediaPath) {
			t.Fatalf("expected unrelated user2 denied")
		}
		if mh.authorizeRideMediaAccess(context.Background(), &auth.Claims{ID: attOtherDriver, Role: "attendant"}, mediaPath) {
			t.Fatalf("expected other driver's attendant denied")
		}
		if mh.authorizeRideMediaAccess(context.Background(), &auth.Claims{ID: ids.New(), Role: "hospital_receptionist", HospitalID: hosp2}, mediaPath) {
			t.Fatalf("expected unrelated hospital staff denied")
		}
	})
}

type fakeAttendantMap map[string]*auth.AmbulanceAttendant

func (m fakeAttendantMap) FindAmbulanceAttendantByID(_ context.Context, id string) (*auth.AmbulanceAttendant, error) {
	return m[id], nil
}

