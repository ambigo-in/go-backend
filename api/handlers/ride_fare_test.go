package handlers

import (
	"testing"

	"ambigo-backend/internal/ride"
)

func TestIsBookingEmergency(t *testing.T) {
	stopped := "stopped_vehicle"
	sosType := "cardiac"

	tests := []struct {
		name string
		ride *ride.Ride
		want bool
	}{
		{name: "nil ride", ride: nil, want: false},
		{name: "normal ride", ride: &ride.Ride{EmergencyPriority: 0}, want: false},
		{name: "sos booking without type", ride: &ride.Ride{EmergencyPriority: 10}, want: true},
		{name: "sos booking with clinical type", ride: &ride.Ride{EmergencyPriority: 10, EmergencyType: &sosType}, want: true},
		{name: "stopped vehicle safety escalation", ride: &ride.Ride{EmergencyPriority: 10, EmergencyType: &stopped}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isBookingEmergency(tc.ride); got != tc.want {
				t.Fatalf("isBookingEmergency() = %v, want %v", got, tc.want)
			}
		})
	}
}
