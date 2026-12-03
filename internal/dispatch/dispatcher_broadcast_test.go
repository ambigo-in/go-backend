package dispatch

// Offline tests for broadcast ride offering: no DB, no network, no drivers.
// Location is a real in-memory store, ETAs use the local haversine fallback
// (empty API key), events flow through the real in-memory bus, and rides live
// in a fake RideStoreAPI. Run: go test ./internal/dispatch/ -run Broadcast -v

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/ride"
	"ambigo-backend/internal/websocket"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeRideStore is an in-memory RideStoreAPI mirroring real store semantics:
// CAS assign (only SEARCHING wins), status transitions, cancel reasons.
type fakeRideStore struct {
	mu                     sync.Mutex
	rides                  map[string]*ride.Ride
	seq                    int
	cancelReasons          map[string]string
	cancelAvailableTypes   map[string][]string
	metaUpdates            int
}

func newFakeRideStore() *fakeRideStore {
	return &fakeRideStore{
		rides:                map[string]*ride.Ride{},
		cancelReasons:        map[string]string{},
		cancelAvailableTypes: map[string][]string{},
	}
}

func (f *fakeRideStore) CreateRide(_ context.Context, r *ride.Ride) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	if r.ID == "" {
		r.ID = fmt.Sprintf("ride-test-%d", f.seq)
	}
	r.Status = ride.StatusSearching
	f.rides[r.ID] = r
	return nil
}

func (f *fakeRideStore) GetRideByID(_ context.Context, rideID string) (*ride.Ride, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rides[rideID]; ok {
		return r, nil
	}
	return nil, nil
}

func (f *fakeRideStore) AtomicAssignDriver(_ context.Context, rideID, driverID string, assign *ride.OfferAssignment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rides[rideID]
	if !ok || r.Status != ride.StatusSearching {
		return errors.New("ride is no longer available")
	}
	if r.AmbTypeID == nil && (assign == nil || assign.AmbTypeID == "") {
		return errors.New("ride is no longer available")
	}
	r.Status = ride.StatusAssigned
	r.DriverID = &driverID
	if assign != nil {
		if r.AmbTypeID == nil && assign.AmbTypeID != "" {
			v := assign.AmbTypeID
			r.AmbTypeID = &v
		}
		if r.RegionID == nil && assign.RegionID != nil {
			reg := *assign.RegionID
			r.RegionID = &reg
		}
		if r.Fare == nil && assign.Fare != nil {
			fc := *assign.Fare
			r.Fare = &fc
		}
	}
	return nil
}

func (f *fakeRideStore) CancelRide(_ context.Context, rideID string, _ ride.RideStatus, reason string, availableTypes ...[]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rides[rideID]; ok {
		r.Status = ride.StatusCancelled
	}
	f.cancelReasons[rideID] = reason
	if len(availableTypes) > 0 {
		f.cancelAvailableTypes[rideID] = availableTypes[0]
	}
	return nil
}

func (f *fakeRideStore) UpdateDispatchMetadata(_ context.Context, _ string, _ *ride.DispatchMetadata) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.metaUpdates++
	return nil
}

func (f *fakeRideStore) CancelStaleSearchingRides(_ context.Context, _ time.Duration) (int64, error) {
	return 0, nil
}

func (f *fakeRideStore) GetRideRegionID(_ context.Context, _ string) (*string, error) {
	return nil, nil
}

func (f *fakeRideStore) GetCurrentRide(_ context.Context, _, _ string) (*ride.Ride, error) {
	return nil, nil
}

func (f *fakeRideStore) UpdateRideStatus(_ context.Context, rideID string, _, next ride.RideStatus) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.rides[rideID]; ok {
		r.Status = next
	}
	return nil
}

func (f *fakeRideStore) ListTrail(_ context.Context, _ string) ([]ride.TrailPoint, error) {
	return nil, nil
}

func (f *fakeRideStore) GetRideHistory(_ context.Context, _, _ string, _, _ int64) ([]*ride.Ride, error) {
	return nil, nil
}

func (f *fakeRideStore) GetLatestCompletedRide(_ context.Context, _, _ string, _ *time.Time) (*ride.Ride, error) {
	return nil, nil
}

func (f *fakeRideStore) Pool() *pgxpool.Pool { return nil }

func (f *fakeRideStore) WithTx(_ pgx.Tx) *ride.Store { return nil }

func testBroadcastWorld(t *testing.T, driverIDs []string) (*Dispatcher, *fakeRideStore, *eventbus.InMemoryBus) {
	t.Helper()
	bus := eventbus.NewInMemoryBus()
	ls := location.NewMemoryStore()
	for i, id := range driverIDs {
		// Slight spread so ETAs differ; all well inside ring 1 (~0.5km).
		if err := ls.UpdateLocation(id, 17.3850+float64(i)*0.0005, 78.4867); err != nil {
			t.Fatal(err)
		}
		if err := ls.SetDriverVehicleType(id, "type-a"); err != nil {
			t.Fatal(err)
		}
	}
	m := NewMatcher(ls, NewRouteClient("", ""), map[string]string{"type-a": "Test Ambulance"})
	store := newFakeRideStore()
	d := NewDispatcher(m, store, bus, &websocket.Manager{})
	return d, store, bus
}

func newBroadcastTestRide() *ride.Ride {
	ambType := "type-a"
	return &ride.Ride{
		UserID:        "user-1",
		AmbTypeID:     &ambType,
		Pickup:        ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4867, 17.3850}},
		PickupAddress: "Pickup",
		Drop:          ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4900, 17.3900}},
		DropAddress:   "Drop",
		Route:         &ride.Route{DistanceKm: 1.4, DurationSeconds: 300},
		Fare:          &ride.Fare{Total: 900, DriverShare: 855, Currency: "INR"},
		PaymentMode:   "cash",
	}
}

func nextEvent(t *testing.T, ch chan []byte, what string) []byte {
	t.Helper()
	select {
	case raw := <-ch:
		return raw
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

func collectOffered(t *testing.T, ch chan []byte, n int) []eventbus.RideDriverOfferedPayload {
	t.Helper()
	out := make([]eventbus.RideDriverOfferedPayload, 0, n)
	for len(out) < n {
		var p eventbus.RideDriverOfferedPayload
		if err := json.Unmarshal(nextEvent(t, ch, "offer"), &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func offeredDriverSet(offers []eventbus.RideDriverOfferedPayload) map[string]bool {
	set := map[string]bool{}
	for _, o := range offers {
		set[o.DriverID] = true
	}
	return set
}

func TestBroadcastAllFiveGetOffer(t *testing.T) {
	drivers := []string{"d1", "d2", "d3", "d4", "d5"}
	d, _, bus := testBroadcastWorld(t, drivers)
	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)

	r := newBroadcastTestRide()
	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}

	offers := collectOffered(t, offeredCh, 5)
	got := offeredDriverSet(offers)
	for _, id := range drivers {
		if !got[id] {
			t.Fatalf("driver %s got no offer; got %v", id, got)
		}
	}
	if r.DispatchMetadata.OffersSent != 5 {
		t.Fatalf("expected OffersSent=5, got %d", r.DispatchMetadata.OffersSent)
	}
	// Same fare for everyone.
	for _, o := range offers {
		if o.Fare != 900 || o.DriverShare != 855 || o.OfferExpiresIn != 30 {
			t.Fatalf("bad offer payload: %+v", o)
		}
	}
}

func TestBroadcastFirstAcceptWins(t *testing.T) {
	drivers := []string{"d1", "d2", "d3", "d4", "d5"}
	d, store, bus := testBroadcastWorld(t, drivers)
	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)
	withdrawnCh := bus.SubscribeWithChan(eventbus.ChannelRideWithdrawn)

	r := newBroadcastTestRide()
	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	collectOffered(t, offeredCh, 5)

	// Two drivers tap Accept at the same time — exactly one must win.
	type acceptRes struct {
		id  string
		err error
	}
	resCh := make(chan acceptRes, 2)
	for _, id := range []string{"d1", "d2"} {
		go func(id string) {
			resCh <- acceptRes{id, d.HandleDriverAccept(context.Background(), r.ID, id)}
		}(id)
	}
	winner := ""
	for i := 0; i < 2; i++ {
		res := <-resCh
		if res.err == nil {
			if winner != "" {
				t.Fatalf("two winners: %s and %s", winner, res.id)
			}
			winner = res.id
		}
	}
	if winner == "" {
		t.Fatal("expected exactly one winner, got none")
	}

	// The other four must be withdrawn, never the winner.
	losers := map[string]bool{}
	for len(losers) < 4 {
		var p eventbus.RideWithdrawnPayload
		if err := json.Unmarshal(nextEvent(t, withdrawnCh, "withdraw"), &p); err != nil {
			t.Fatal(err)
		}
		if p.RideID != r.ID {
			t.Fatalf("withdraw for wrong ride: %s", p.RideID)
		}
		if p.DriverID == winner {
			t.Fatalf("winner %s was withdrawn", winner)
		}
		losers[p.DriverID] = true
	}

	stored, _ := store.GetRideByID(context.Background(), r.ID)
	if stored.Status != ride.StatusAssigned {
		t.Fatalf("expected ASSIGNED, got %s", stored.Status)
	}
	if stored.DriverID == nil || *stored.DriverID != winner {
		t.Fatalf("expected driver %s, got %+v", winner, stored.DriverID)
	}
	if r.DispatchMetadata.OffersTimedOut != 0 {
		t.Fatalf("expected no timeouts, got %d", r.DispatchMetadata.OffersTimedOut)
	}
}

func TestBroadcastAllDeclineCancels(t *testing.T) {
	drivers := []string{"d1", "d2", "d3"}
	d, store, bus := testBroadcastWorld(t, drivers)
	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)
	withdrawnCh := bus.SubscribeWithChan(eventbus.ChannelRideWithdrawn)
	cancelledCh := bus.SubscribeWithChan(eventbus.ChannelRideCancelled)

	r := newBroadcastTestRide()
	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	collectOffered(t, offeredCh, 3)

	for _, id := range drivers {
		d.HandleDriverDecline(context.Background(), r.ID, id)
	}

	var cancelled eventbus.RideCancelledPayload
	if err := json.Unmarshal(nextEvent(t, cancelledCh, "cancel"), &cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled.Reason != "all_drivers_exhausted" {
		t.Fatalf("expected all_drivers_exhausted, got %s", cancelled.Reason)
	}
	if r.DispatchMetadata.OffersDeclined != 3 {
		t.Fatalf("expected OffersDeclined=3, got %d", r.DispatchMetadata.OffersDeclined)
	}
	stored, _ := store.GetRideByID(context.Background(), r.ID)
	if stored.Status != ride.StatusCancelled {
		t.Fatalf("expected CANCELLED, got %s", stored.Status)
	}
	// Nobody won, so nobody is withdrawn.
	select {
	case raw := <-withdrawnCh:
		t.Fatalf("unexpected withdraw: %s", string(raw))
	case <-time.After(300 * time.Millisecond):
	}
}

func TestWithdrawOthersSkipsWinner(t *testing.T) {
	bus := eventbus.NewInMemoryBus()
	d := NewDispatcher(nil, newFakeRideStore(), bus, &websocket.Manager{})
	ch := bus.SubscribeWithChan(eventbus.ChannelRideWithdrawn)

	d.withdrawOthers("ride-x", []Candidate{{DriverID: "d1"}, {DriverID: "d2"}, {DriverID: "d3"}}, "d2", "req-1")

	got := map[string]bool{}
	for len(got) < 2 {
		var p eventbus.RideWithdrawnPayload
		if err := json.Unmarshal(nextEvent(t, ch, "withdraw"), &p); err != nil {
			t.Fatal(err)
		}
		if p.DriverID == "d2" {
			t.Fatal("winner withdrawn")
		}
		got[p.DriverID] = true
	}
	if !got["d1"] || !got["d3"] {
		t.Fatalf("expected d1+d3 withdrawn, got %v", got)
	}
}

func TestBroadcastMultiRing10KmRadius(t *testing.T) {
	bus := eventbus.NewInMemoryBus()
	ls := location.NewMemoryStore()

	// Drivers at ~1km, ~3km, ~5km, ~7km, and ~15km
	drivers := map[string][2]float64{
		"d-1km":  {17.3850 + 0.009*1.0, 78.4867},
		"d-3km":  {17.3850 + 0.009*3.0, 78.4867},
		"d-5km":  {17.3850 + 0.009*5.0, 78.4867},
		"d-7km":  {17.3850 + 0.009*7.0, 78.4867},
		"d-15km": {17.3850 + 0.009*15.0, 78.4867},
	}
	for id, ll := range drivers {
		if err := ls.UpdateLocation(id, ll[0], ll[1]); err != nil {
			t.Fatal(err)
		}
		if err := ls.SetDriverVehicleType(id, "type-a"); err != nil {
			t.Fatal(err)
		}
	}

	m := NewMatcher(ls, NewRouteClient("", ""), map[string]string{"type-a": "Test Ambulance"})
	m.RadiusKm = 10.0
	store := newFakeRideStore()
	d := NewDispatcher(m, store, bus, &websocket.Manager{})
	d.MaxCandidates = 10
	d.RadiusKm = 10.0

	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)

	r := newBroadcastTestRide()
	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}

	// Expect exactly 4 offers (1km, 3km, 5km, 7km), d-15km should be excluded
	offers := collectOffered(t, offeredCh, 4)
	got := offeredDriverSet(offers)

	expected := []string{"d-1km", "d-3km", "d-5km", "d-7km"}
	for _, id := range expected {
		if !got[id] {
			t.Fatalf("expected driver %s to receive offer; got %v", id, got)
		}
	}
	if got["d-15km"] {
		t.Fatal("driver d-15km outside 10km radius should NOT receive offer")
	}
}

func TestBroadcastConfigurableOfferTimeout(t *testing.T) {
	drivers := []string{"d1", "d2"}
	d, _, bus := testBroadcastWorld(t, drivers)
	d.OfferTimeoutSec = 120 // 2 minutes
	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)

	r := newBroadcastTestRide()
	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}

	offers := collectOffered(t, offeredCh, 2)
	for _, o := range offers {
		if o.OfferExpiresIn != 120 {
			t.Fatalf("expected OfferExpiresIn=120, got %d", o.OfferExpiresIn)
		}
	}
}

type fakeOfferStore struct {
	mu     sync.Mutex
	offers map[string]map[string]*ride.OfferAssignment
}

func newFakeOfferStore() *fakeOfferStore {
	return &fakeOfferStore{offers: map[string]map[string]*ride.OfferAssignment{}}
}

func (f *fakeOfferStore) UpsertOffer(_ context.Context, rideID, driverID string, payload interface{}, _, _ time.Time) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var a ride.OfferAssignment
	if err := json.Unmarshal(raw, &a); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.offers[rideID] == nil {
		f.offers[rideID] = map[string]*ride.OfferAssignment{}
	}
	f.offers[rideID][driverID] = &a
	return nil
}

func (f *fakeOfferStore) GetOfferAssignment(_ context.Context, rideID, driverID string) (*ride.OfferAssignment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if byDriver, ok := f.offers[rideID]; ok {
		return byDriver[driverID], nil
	}
	return nil, nil
}

func (f *fakeOfferStore) MarkOfferStatus(_ context.Context, _, _, _ string) error   { return nil }
func (f *fakeOfferStore) WithdrawOtherOffers(_ context.Context, _, _ string) error { return nil }
func (f *fakeOfferStore) CloseRideOffers(_ context.Context, _, _ string) error     { return nil }

func TestBookAnyBroadcastPerTypeFareAndAtomicStamp(t *testing.T) {
	bus := eventbus.NewInMemoryBus()
	ls := location.NewMemoryStore()

	driverTypes := map[string]string{
		"d-als":  "type-als",
		"d-bls":  "type-bls",
		"d-auto": "type-auto",
		"d-cab":  "type-cab",
	}
	for i, id := range []string{"d-als", "d-bls", "d-auto", "d-cab"} {
		if err := ls.UpdateLocation(id, 17.3850+float64(i)*0.0005, 78.4867); err != nil {
			t.Fatal(err)
		}
		if err := ls.SetDriverVehicleType(id, driverTypes[id]); err != nil {
			t.Fatal(err)
		}
	}

	ambNames := map[string]string{
		"type-als":  "ALS Ambulance",
		"type-bls":  "BLS Ambulance",
		"type-auto": "Auto Riksha",
		"type-cab":  "Car Cab",
	}
	m := NewMatcher(ls, NewRouteClient("", ""), ambNames)
	store := newFakeRideStore()
	offerStore := newFakeOfferStore()
	d := NewDispatcher(m, store, bus, &websocket.Manager{})
	d.OfferStore = offerStore

	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)
	withdrawnCh := bus.SubscribeWithChan(eventbus.ChannelRideWithdrawn)

	regBLS := "reg-1"
	r := &ride.Ride{
		UserID:        "user-1",
		AmbTypeID:     nil, // Book Any / SOS
		Pickup:        ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4867, 17.3850}},
		PickupAddress: "Pickup",
		Drop:          ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4900, 17.3900}},
		DropAddress:   "Drop",
		Route:         &ride.Route{DistanceKm: 2.0, DurationSeconds: 300},
		PaymentMode:   "cash",
		TypeQuotes: map[string]ride.TypeQuote{
			"type-als": {
				AmbTypeID: "type-als",
				Fare:      &ride.Fare{BaseFare: 1000, Total: 1500, DriverShare: 1200, Currency: "INR"},
			},
			"type-bls": {
				AmbTypeID: "type-bls",
				RegionID:  &regBLS,
				Fare:      &ride.Fare{BaseFare: 600, Total: 900, DriverShare: 765, Currency: "INR"},
			},
		},
	}

	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}

	// Exactly the 2 eligible drivers (ALS + BLS) must receive offers, never Auto Riksha / Car Cab.
	offers := collectOffered(t, offeredCh, 2)
	byDriver := map[string]eventbus.RideDriverOfferedPayload{}
	for _, o := range offers {
		byDriver[o.DriverID] = o
	}
	if byDriver["d-auto"].DriverID != "" || byDriver["d-cab"].DriverID != "" {
		t.Fatalf("excluded vehicle types received offers: %+v", byDriver)
	}
	if got := byDriver["d-als"]; got.AmbTypeID != "type-als" || got.Fare != 1500 || got.DriverShare != 1200 {
		t.Fatalf("unexpected ALS offer: %+v", got)
	}
	if got := byDriver["d-bls"]; got.AmbTypeID != "type-bls" || got.Fare != 900 || got.DriverShare != 765 {
		t.Fatalf("unexpected BLS offer: %+v", got)
	}

	// Simulate driver dropping from in-memory LocStore and accepting on another
	// instance (only persisted OfferStore has the offer).
	_ = ls.RemoveDriver("d-bls")
	d.mu.Lock()
	delete(d.sentOffers, r.ID)
	d.mu.Unlock()

	if err := d.HandleDriverAccept(context.Background(), r.ID, "d-bls"); err != nil {
		t.Fatalf("HandleDriverAccept failed: %v", err)
	}

	stored, _ := store.GetRideByID(context.Background(), r.ID)
	if stored.Status != ride.StatusAssigned || stored.DriverID == nil || *stored.DriverID != "d-bls" {
		t.Fatalf("expected assigned to d-bls, got status=%s driver=%v", stored.Status, stored.DriverID)
	}
	if stored.AmbTypeID == nil || *stored.AmbTypeID != "type-bls" {
		t.Fatalf("expected stamped amb_type_id=type-bls, got %v", stored.AmbTypeID)
	}
	if stored.RegionID == nil || *stored.RegionID != "reg-1" {
		t.Fatalf("expected stamped region_id=reg-1, got %v", stored.RegionID)
	}
	if stored.Fare == nil || stored.Fare.Total != 900 || stored.Fare.DriverShare != 765 {
		t.Fatalf("expected stamped BLS fare, got %+v", stored.Fare)
	}

	// ALS loser must be withdrawn.
	var withdrawn eventbus.RideWithdrawnPayload
	if err := json.Unmarshal(nextEvent(t, withdrawnCh, "withdraw"), &withdrawn); err != nil {
		t.Fatal(err)
	}
	if withdrawn.DriverID != "d-als" {
		t.Fatalf("expected d-als withdrawn, got %s", withdrawn.DriverID)
	}
}

func TestBookAnyCancelReturnsEmptyAvailableTypes(t *testing.T) {
	bus := eventbus.NewInMemoryBus()
	ls := location.NewMemoryStore()

	// Both ALS and Auto Riksha nearby; only ALS receives Book Any offer.
	_ = ls.UpdateLocation("d-als", 17.3850, 78.4867)
	_ = ls.SetDriverVehicleType("d-als", "type-als")
	_ = ls.UpdateLocation("d-auto", 17.3855, 78.4867)
	_ = ls.SetDriverVehicleType("d-auto", "type-auto")

	ambNames := map[string]string{
		"type-als":  "ALS Ambulance",
		"type-auto": "Auto Riksha",
	}
	m := NewMatcher(ls, NewRouteClient("", ""), ambNames)
	store := newFakeRideStore()
	d := NewDispatcher(m, store, bus, &websocket.Manager{})
	d.HospitalFirstEnabled = true

	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)
	cancelledCh := bus.SubscribeWithChan(eventbus.ChannelRideCancelled)

	r := &ride.Ride{
		UserID:        "user-1",
		AmbTypeID:     nil,
		Pickup:        ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4867, 17.3850}},
		PickupAddress: "Pickup",
		Drop:          ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4900, 17.3900}},
		DropAddress:   "Drop",
		PaymentMode:   "cash",
		TypeQuotes: map[string]ride.TypeQuote{
			"type-als": {
				AmbTypeID: "type-als",
				Fare:      &ride.Fare{Total: 1500, DriverShare: 1200, Currency: "INR"},
			},
		},
	}

	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	collectOffered(t, offeredCh, 1)
	d.HandleDriverDecline(context.Background(), r.ID, "d-als")

	var cancelled eventbus.RideCancelledPayload
	if err := json.Unmarshal(nextEvent(t, cancelledCh, "cancel"), &cancelled); err != nil {
		t.Fatal(err)
	}
	if len(cancelled.AvailableTypes) != 0 {
		t.Fatalf("expected empty available_types on typeless Book Any cancel, got %v", cancelled.AvailableTypes)
	}
	if got := store.cancelAvailableTypes[r.ID]; len(got) != 0 {
		t.Fatalf("expected empty stored available_types, got %v", got)
	}
}

func TestBookAnyHospitalFirstUsesDriversOwnType(t *testing.T) {
	bus := eventbus.NewInMemoryBus()
	ls := location.NewMemoryStore()

	_ = ls.UpdateLocation("d-hosp", 17.3850, 78.4867)
	_ = ls.SetDriverVehicleType("d-hosp", "type-bls")

	m := NewMatcher(ls, NewRouteClient("", ""), map[string]string{"type-bls": "BLS Ambulance"})
	m.SetHospitalDeps(
		stubHospitals{mobiles: []string{"m-hosp"}},
		stubDrivers{ids: map[string]string{"m-hosp": "d-hosp"}},
	)
	store := newFakeRideStore()
	d := NewDispatcher(m, store, bus, &websocket.Manager{})
	d.HospitalFirstEnabled = true

	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)
	hospID := "hosp-1"
	r := &ride.Ride{
		UserID:            "user-sos",
		AmbTypeID:         nil,
		HospitalID:        &hospID,
		EmergencyPriority: 10,
		Pickup:            ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4867, 17.3850}},
		PickupAddress:     "Pickup",
		Drop:              ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4900, 17.3900}},
		DropAddress:       "Drop",
		PaymentMode:       "cash",
		TypeQuotes: map[string]ride.TypeQuote{
			"type-bls": {
				AmbTypeID: "type-bls",
				Fare:      &ride.Fare{Total: 1100, DriverShare: 935, Currency: "INR"},
			},
		},
	}

	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	offers := collectOffered(t, offeredCh, 1)
	if offers[0].DriverID != "d-hosp" || offers[0].AmbTypeID != "type-bls" || offers[0].Fare != 1100 {
		t.Fatalf("unexpected hospital-first offer: %+v", offers[0])
	}
	if err := d.HandleDriverAccept(context.Background(), r.ID, "d-hosp"); err != nil {
		t.Fatalf("accept failed: %v", err)
	}
	stored, _ := store.GetRideByID(context.Background(), r.ID)
	if stored.AmbTypeID == nil || *stored.AmbTypeID != "type-bls" || stored.Fare == nil || stored.Fare.Total != 1100 {
		t.Fatalf("expected stamped hospital driver type and fare, got amb=%v fare=%+v", stored.AmbTypeID, stored.Fare)
	}
}

func TestHospitalFirstSkippedWhenDisabled(t *testing.T) {
	bus := eventbus.NewInMemoryBus()
	ls := location.NewMemoryStore()

	_ = ls.UpdateLocation("d-hosp", 17.3850, 78.4867)
	_ = ls.SetDriverVehicleType("d-hosp", "type-bls")
	_ = ls.UpdateLocation("d-other", 17.3855, 78.4867)
	_ = ls.SetDriverVehicleType("d-other", "type-als")

	m := NewMatcher(ls, NewRouteClient("", ""), map[string]string{
		"type-bls": "BLS Ambulance",
		"type-als": "ALS Ambulance",
	})
	m.SetHospitalDeps(
		stubHospitals{mobiles: []string{"m-hosp"}},
		stubDrivers{ids: map[string]string{"m-hosp": "d-hosp"}},
	)
	store := newFakeRideStore()
	d := NewDispatcher(m, store, bus, &websocket.Manager{})
	if d.HospitalFirstEnabled {
		t.Fatal("expected HospitalFirstEnabled=false by default")
	}

	offeredCh := bus.SubscribeWithChan(eventbus.ChannelRideDriverOffered)
	hospID := "hosp-1"
	r := &ride.Ride{
		UserID:        "user-sos",
		AmbTypeID:     nil,
		HospitalID:    &hospID,
		Pickup:        ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4867, 17.3850}},
		PickupAddress: "Pickup",
		Drop:          ride.GeoJSONPoint{Type: "Point", Coordinates: []float64{78.4900, 17.3900}},
		DropAddress:   "Drop",
		PaymentMode:   "cash",
		TypeQuotes: map[string]ride.TypeQuote{
			"type-bls": {AmbTypeID: "type-bls", Fare: &ride.Fare{Total: 1100, DriverShare: 935, Currency: "INR"}},
			"type-als": {AmbTypeID: "type-als", Fare: &ride.Fare{Total: 1500, DriverShare: 1200, Currency: "INR"}},
		},
	}

	if err := d.RequestRide(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	// Phase 0 is skipped, so Phase 1 immediately broadcasts to both drivers.
	offers := collectOffered(t, offeredCh, 2)
	got := offeredDriverSet(offers)
	if !got["d-hosp"] || !got["d-other"] {
		t.Fatalf("expected immediate Phase 1 broadcast to both drivers, got %v", got)
	}
}

func TestFindAvailableOtherTypesExcludesNonAmbulanceAndTypeless(t *testing.T) {
	ls := location.NewMemoryStore()
	_ = ls.UpdateLocation("d-als", 17.3850, 78.4867)
	_ = ls.SetDriverVehicleType("d-als", "type-als")
	_ = ls.UpdateLocation("d-bls", 17.3855, 78.4867)
	_ = ls.SetDriverVehicleType("d-bls", "type-bls")
	_ = ls.UpdateLocation("d-auto", 17.3860, 78.4867)
	_ = ls.SetDriverVehicleType("d-auto", "type-auto")
	_ = ls.UpdateLocation("d-cab", 17.3865, 78.4867)
	_ = ls.SetDriverVehicleType("d-cab", "type-cab")

	m := NewMatcher(ls, NewRouteClient("", ""), map[string]string{
		"type-als":  "ALS Ambulance",
		"type-bls":  "BLS Ambulance",
		"type-auto": "Auto Riksha",
		"type-cab":  "Car Cab",
	})

	if got := m.FindAvailableOtherTypes(17.3850, 78.4867, ""); len(got) != 0 {
		t.Fatalf("expected nil/empty other types for typeless Book Any, got %v", got)
	}

	got := m.FindAvailableOtherTypes(17.3850, 78.4867, "type-als")
	if len(got) != 1 || got[0] != "BLS Ambulance" {
		t.Fatalf("expected only [BLS Ambulance], got %v", got)
	}
}
