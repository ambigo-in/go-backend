package handlers

import (
	"testing"

	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/ride"
	"ambigo-backend/internal/websocket"
)

type recordedRidePublish struct {
	rideID  string
	msgType string
	payload map[string]float64
}

type fakeRideRealtime struct {
	published    []recordedRidePublish
	hospitalPubs []string
}

func (f *fakeRideRealtime) PublishToDriver(_, _ string, _ any) {}
func (f *fakeRideRealtime) PublishToUser(_, _ string, _ any)   {}
func (f *fakeRideRealtime) PublishToHospital(hospitalID, _ string, _ any) {
	f.hospitalPubs = append(f.hospitalPubs, hospitalID)
}
func (f *fakeRideRealtime) PublishToAdmin(_, _ string, _ any) {}
func (f *fakeRideRealtime) PublishToRide(rideID, msgType string, payload any) {
	p, _ := payload.(map[string]float64)
	f.published = append(f.published, recordedRidePublish{
		rideID:  rideID,
		msgType: msgType,
		payload: p,
	})
}

func TestPublishOngoingDriverLocation(t *testing.T) {
	validLoc := &auth.GeoJSONPoint{Type: "Point", Coordinates: []float64{77.5946, 12.9716}}
	zeroLoc := &auth.GeoJSONPoint{Type: "Point", Coordinates: []float64{0, 0}}

	tests := []struct {
		name     string
		ride     *ride.Ride
		driver   *auth.Driver
		callerID string
		wantPub  bool
	}{
		{
			name:     "in_progress ride owner with valid location emits LOCATION_UPDATE",
			ride:     &ride.Ride{ID: "ride-1", UserID: "user-1", Status: ride.StatusInProgress},
			driver:   &auth.Driver{ID: "drv-1", Location: validLoc},
			callerID: "user-1",
			wantPub:  true,
		},
		{
			name:     "assigned ride does not emit",
			ride:     &ride.Ride{ID: "ride-1", UserID: "user-1", Status: ride.StatusAssigned},
			driver:   &auth.Driver{ID: "drv-1", Location: validLoc},
			callerID: "user-1",
			wantPub:  false,
		},
		{
			name:     "completed ride does not emit",
			ride:     &ride.Ride{ID: "ride-1", UserID: "user-1", Status: ride.StatusCompleted},
			driver:   &auth.Driver{ID: "drv-1", Location: validLoc},
			callerID: "user-1",
			wantPub:  false,
		},
		{
			name:     "non-passenger caller does not emit",
			ride:     &ride.Ride{ID: "ride-1", UserID: "user-1", Status: ride.StatusInProgress},
			driver:   &auth.Driver{ID: "drv-1", Location: validLoc},
			callerID: "drv-1",
			wantPub:  false,
		},
		{
			name:     "nil driver location does not emit",
			ride:     &ride.Ride{ID: "ride-1", UserID: "user-1", Status: ride.StatusInProgress},
			driver:   &auth.Driver{ID: "drv-1", Location: nil},
			callerID: "user-1",
			wantPub:  false,
		},
		{
			name:     "zero coordinates do not emit",
			ride:     &ride.Ride{ID: "ride-1", UserID: "user-1", Status: ride.StatusInProgress},
			driver:   &auth.Driver{ID: "drv-1", Location: zeroLoc},
			callerID: "user-1",
			wantPub:  false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRideRealtime{}
			h := &RideHandler{Realtime: rt}
			h.publishOngoingDriverLocation(tc.ride, tc.driver, tc.callerID)

			if tc.wantPub {
				if len(rt.published) != 1 {
					t.Fatalf("expected 1 publish, got %d", len(rt.published))
				}
				got := rt.published[0]
				if got.rideID != "ride-1" || got.msgType != websocket.EventLocationUpdate {
					t.Fatalf("unexpected publish target/type: %+v", got)
				}
				if got.payload["lat"] != 12.9716 || got.payload["lng"] != 77.5946 {
					t.Fatalf("expected lat=12.9716 lng=77.5946, got %+v", got.payload)
				}
			} else if len(rt.published) != 0 {
				t.Fatalf("expected no publish, got %+v", rt.published)
			}
		})
	}

	t.Run("nil Realtime does not panic", func(t *testing.T) {
		h := &RideHandler{}
		h.publishOngoingDriverLocation(
			&ride.Ride{ID: "ride-1", UserID: "user-1", Status: ride.StatusInProgress},
			&auth.Driver{ID: "drv-1", Location: validLoc},
			"user-1",
		)
	})
}
