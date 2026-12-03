package handlers

import (
	"context"
	"testing"
	"time"

	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/pricing"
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

func TestComputeFareForTypeUsesBookingTime(t *testing.T) {
	h := &RideHandler{PricingEngine: pricing.NewEngine()}
	ambType := &admin.AmbulanceType{
		ID:          "type-bls",
		Name:        "BLS Ambulance",
		BaseFare:    500,
		DriverShare: 80,
		PricingTier: []admin.PricingTier{
			{ThresholdDistance: 0, CostPerKm: 20},
		},
	}

	dayTime := time.Date(2026, 12, 3, 14, 0, 0, 0, time.FixedZone("IST", 5*3600+1800))
	nightTime := time.Date(2026, 12, 3, 23, 30, 0, 0, time.FixedZone("IST", 5*3600+1800))

	_, dayFare := h.computeFareForType(context.Background(), 17.385, 78.486, 5.0, false, dayTime, 1.5, 1.2, ambType)
	_, nightFare := h.computeFareForType(context.Background(), 17.385, 78.486, 5.0, false, nightTime, 1.5, 1.2, ambType)

	if dayFare.NightSurcharge != 0 {
		t.Fatalf("expected 0 day night surcharge, got %v", dayFare.NightSurcharge)
	}
	if nightFare.NightSurcharge <= 0 {
		t.Fatalf("expected positive night surcharge at %v, got %v", nightTime, nightFare.NightSurcharge)
	}
	if nightFare.Total <= dayFare.Total || nightFare.DriverShare <= dayFare.DriverShare {
		t.Fatalf("expected night fare/share > day fare/share, day=%+v night=%+v", dayFare, nightFare)
	}
}
