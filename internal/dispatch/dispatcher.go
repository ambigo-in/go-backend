package dispatch

import (
	"context"
	"errors"
	"sync"
	"time"

	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/metrics"
	"ambigo-backend/internal/requestid"
	"ambigo-backend/internal/ride"
	"ambigo-backend/internal/websocket"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OfferStoreAPI persists active 30s ride offers so foreground/FCM wakeups can
// recover pending offers reliably after reconnects or cold starts.
type OfferStoreAPI interface {
	UpsertOffer(ctx context.Context, rideID, driverID string, payload interface{}, offeredAt, expiresAt time.Time) error
	MarkOfferStatus(ctx context.Context, rideID, driverID, status string) error
	WithdrawOtherOffers(ctx context.Context, rideID, winnerDriverID string) error
	CloseRideOffers(ctx context.Context, rideID, status string) error
}

type Dispatcher struct {
	Matcher         *Matcher
	RideStore       RideStoreAPI
	OfferStore      OfferStoreAPI
	EventBus        *eventbus.InMemoryBus
	WSManager       *websocket.Manager
	MaxCandidates   int
	RadiusKm        float64
	OfferTimeoutSec int

	acceptChannels  map[string]chan string
	declineChannels map[string]chan string
	mu              sync.RWMutex
}

// RideStoreAPI is the subset of ride.Store used through the dispatcher.
// *ride.Store satisfies it implicitly; tests inject in-memory fakes.
type RideStoreAPI interface {
	CreateRide(ctx context.Context, r *ride.Ride) error
	GetRideByID(ctx context.Context, rideID string) (*ride.Ride, error)
	AtomicAssignDriver(ctx context.Context, rideID, driverID string) error
	CancelRide(ctx context.Context, rideID string, currentStatus ride.RideStatus, reason string, availableTypes ...[]string) error
	UpdateDispatchMetadata(ctx context.Context, rideID string, meta *ride.DispatchMetadata) error
	CancelStaleSearchingRides(ctx context.Context, maxAge time.Duration) (int64, error)
	GetRideRegionID(ctx context.Context, rideID string) (*string, error)
	GetCurrentRide(ctx context.Context, entityID, role string) (*ride.Ride, error)
	UpdateRideStatus(ctx context.Context, rideID string, currentStatus, nextStatus ride.RideStatus) error
	ListTrail(ctx context.Context, rideID string) ([]ride.TrailPoint, error)
	GetRideHistory(ctx context.Context, entityID, role string, limit, skip int64) ([]*ride.Ride, error)
	GetLatestCompletedRide(ctx context.Context, userID, rideID string, completedAfter *time.Time) (*ride.Ride, error)
	Pool() *pgxpool.Pool
	WithTx(tx pgx.Tx) *ride.Store
}

func NewDispatcher(matcher *Matcher, rideStore RideStoreAPI, eventBus *eventbus.InMemoryBus, wsManager *websocket.Manager) *Dispatcher {
	d := &Dispatcher{
		Matcher:         matcher,
		RideStore:       rideStore,
		EventBus:        eventBus,
		WSManager:       wsManager,
		MaxCandidates:   10,
		RadiusKm:        10.0,
		OfferTimeoutSec: 30,
		acceptChannels:  make(map[string]chan string),
		declineChannels: make(map[string]chan string),
	}
	wsManager.DeclineHandler = d
	return d
}

// StartStaleRideCleanup runs every 60s and cancels SEARCHING rides older than 5 minutes.
func (d *Dispatcher) StartStaleRideCleanup() {
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			count, err := d.RideStore.CancelStaleSearchingRides(ctx, 5*time.Minute)
			cancel()
			if err != nil {
				logger.Log.Error().Err(err).Msg("Stale ride cleanup error")
			} else if count > 0 {
				logger.Log.Info().Int64("count", count).Msg("Cancelled stale searching rides")
			}
		}
	}()
}

// RequestRide starts the matching loop for a new ride
func (d *Dispatcher) RequestRide(ctx context.Context, r *ride.Ride) error {
	reqID := requestid.FromContext(ctx)

	if err := d.RideStore.CreateRide(ctx, r); err != nil {
		return err
	}

	rideID := r.ID

	chanBuf := d.MaxCandidates * 2
	if chanBuf < 16 {
		chanBuf = 16
	}

	d.mu.Lock()
	d.acceptChannels[rideID] = make(chan string, chanBuf)
	d.declineChannels[rideID] = make(chan string, chanBuf)
	d.mu.Unlock()

	pickupLng, pickupLat := r.Pickup.Coordinates[0], r.Pickup.Coordinates[1]
	dropoffLng, dropoffLat := r.Drop.Coordinates[0], r.Drop.Coordinates[1]
	ambTypeID := ""
	if r.AmbTypeID != nil {
		ambTypeID = *r.AmbTypeID
	}
	hospitalID := ""
	if r.HospitalID != nil {
		hospitalID = *r.HospitalID
	}
	fare := 0.0
	driverShare := 0.0
	distance := 0.0
	if r.Fare != nil {
		fare = r.Fare.Total
		driverShare = r.Fare.DriverShare
	}
	if r.Route != nil {
		distance = r.Route.DistanceKm
	}
	d.EventBus.PublishEvent(eventbus.ChannelRideRequested, eventbus.RideRequestedPayload{
		RideID:        rideID,
		UserID:        r.UserID,
		PickupLat:     pickupLat,
		PickupLng:     pickupLng,
		PickupAddress: r.PickupAddress,
		DropoffLat:    dropoffLat,
		DropoffLng:    dropoffLng,
		DropAddress:   r.DropAddress,
		AmbTypeID:     ambTypeID,
		HospitalID:    hospitalID,
		PaymentMode:   r.PaymentMode,
		IsSOS:         r.EmergencyPriority > 0,
		Fare:          fare,
		DriverShare:   driverShare,
		DistanceKm:    distance,
		RequestID:     reqID,
	})

	go d.startMatchingLoop(r, reqID)

	return nil
}

// HandleDriverAccept is called by the REST API when a driver clicks "Accept"
func (d *Dispatcher) HandleDriverAccept(ctx context.Context, rideID string, driverID string) error {
	reqID := requestid.FromContext(ctx)

	err := d.RideStore.AtomicAssignDriver(ctx, rideID, driverID)
	if err != nil {
		return err
	}

	// Immediately mark driver as BUSY in location store to prevent double-booking
	if d.WSManager != nil && d.WSManager.LocStore != nil {
		d.WSManager.LocStore.SetDriverStatus(driverID, "BUSY")
	}

	d.markOfferStatus(rideID, driverID, "ACCEPTED")
	d.withdrawOtherOffersInDB(rideID, driverID)

	d.mu.RLock()
	ch, exists := d.acceptChannels[rideID]
	d.mu.RUnlock()
	if exists {
		select {
		case ch <- driverID:
		case <-time.After(2 * time.Second):
			logger.Log.Warn().Str("ride_id", rideID).Str("driver_id", driverID).Msg("dispatcher too slow")
			return errors.New("dispatcher busy")
		}
	}

	rideData, _ := d.RideStore.GetRideByID(ctx, rideID)
	if rideData != nil {
		d.EventBus.PublishEvent(eventbus.ChannelRideAccepted, eventbus.RideAcceptedPayload{
			RideID:    rideID,
			DriverID:  driverID,
			UserID:    rideData.UserID,
			Status:    string(ride.StatusAssigned),
			RequestID: reqID,
		})
	}

	return nil
}

// HandleDriverDecline implements websocket.DeclineHandler.
func (d *Dispatcher) HandleDriverDecline(ctx context.Context, rideID, driverID string) {
	d.markOfferStatus(rideID, driverID, "DECLINED")

	d.mu.RLock()
	ch, exists := d.declineChannels[rideID]
	d.mu.RUnlock()
	if exists {
		select {
		case ch <- driverID:
		case <-time.After(2 * time.Second):
			logger.Log.Warn().Str("ride_id", rideID).Str("driver_id", driverID).Msg("dispatcher too slow")
			return
		}
	}
}

func (d *Dispatcher) persistDispatchMetadata(rideID string, meta *ride.DispatchMetadata) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d.RideStore.UpdateDispatchMetadata(ctx, rideID, meta)
}

func (d *Dispatcher) publishOffer(p eventbus.RideDriverOfferedPayload) {
	if d.OfferStore != nil {
		now := time.Now().UTC()
		expiresAt := now.Add(time.Duration(p.OfferExpiresIn) * time.Second)
		offerDoc := map[string]interface{}{
			"ride_id":               p.RideID,
			"user_id":               p.UserID,
			"pickup_lat":            p.PickupLat,
			"pickup_lng":            p.PickupLng,
			"pickup_address":        p.PickupAddress,
			"dropoff_lat":           p.DropoffLat,
			"dropoff_lng":           p.DropoffLng,
			"drop_address":          p.DropAddress,
			"eta_seconds":           p.ETASeconds,
			"distance_km":           p.TripDistanceKm,
			"pickup_distance_km":    p.PickupDistanceKm,
			"trip_duration_seconds": p.TripDurationSeconds,
			"fare":                  p.Fare,
			"cost":                  p.DriverShare,
			"payment_mode":          p.PaymentMode,
			"is_sos":                p.IsSOS,
			"amb_type_id":           p.AmbTypeID,
			"offered_at":            p.OfferedAt,
			"offer_expires_in":      p.OfferExpiresIn,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := d.OfferStore.UpsertOffer(ctx, p.RideID, p.DriverID, offerDoc, now, expiresAt); err != nil {
			logger.Log.Warn().Err(err).Str("ride_id", p.RideID).Str("driver_id", p.DriverID).Msg("Failed to persist ride offer")
		}
		cancel()
	}
	d.EventBus.PublishEvent(eventbus.ChannelRideDriverOffered, p)
}

func (d *Dispatcher) markOfferStatus(rideID, driverID, status string) {
	if d.OfferStore == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := d.OfferStore.MarkOfferStatus(ctx, rideID, driverID, status); err != nil {
		logger.Log.Warn().Err(err).Str("ride_id", rideID).Str("driver_id", driverID).Str("status", status).Msg("Failed to update offer status")
	}
}

func (d *Dispatcher) withdrawOtherOffersInDB(rideID, winnerID string) {
	if d.OfferStore == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := d.OfferStore.WithdrawOtherOffers(ctx, rideID, winnerID); err != nil {
		logger.Log.Warn().Err(err).Str("ride_id", rideID).Msg("Failed to withdraw other offers")
	}
}

func (d *Dispatcher) closeRideOffers(rideID, status string) {
	if d.OfferStore == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := d.OfferStore.CloseRideOffers(ctx, rideID, status); err != nil {
		logger.Log.Warn().Err(err).Str("ride_id", rideID).Str("status", status).Msg("Failed to close ride offers")
	}
}

// withdrawOthers notifies broadcast losers that the ride was won by someone
// else, so their offer cards disappear instead of lingering to expiry.
func (d *Dispatcher) withdrawOthers(rideID string, candidates []Candidate, winnerID, reqID string) {
	d.withdrawOtherOffersInDB(rideID, winnerID)
	for _, c := range candidates {
		if c.DriverID == winnerID {
			continue
		}
		d.EventBus.PublishEvent(eventbus.ChannelRideWithdrawn, eventbus.RideWithdrawnPayload{
			RideID:    rideID,
			DriverID:  c.DriverID,
			RequestID: reqID,
		})
	}
}

func (d *Dispatcher) startMatchingLoop(r *ride.Ride, reqID string) {
	rideIDStr := r.ID
	logger.Log.Info().Str("ride_id", rideIDStr).Str("request_id", reqID).Msg("Starting matching loop")

	defer func() {
		d.mu.Lock()
		delete(d.acceptChannels, rideIDStr)
		delete(d.declineChannels, rideIDStr)
		d.mu.Unlock()
	}()

	pickupLng, pickupLat := r.Pickup.Coordinates[0], r.Pickup.Coordinates[1]

	ambTypeID := ""
	if r.AmbTypeID != nil {
		ambTypeID = *r.AmbTypeID
	}
	hospitalID := ""
	if r.HospitalID != nil {
		hospitalID = *r.HospitalID
	}

	startTime := time.Now()

	offerTimeoutSec := d.OfferTimeoutSec
	if offerTimeoutSec <= 0 {
		offerTimeoutSec = 30
	}
	offerTimeout := time.Duration(offerTimeoutSec) * time.Second

	checkTicker := time.NewTicker(5 * time.Second)
	defer checkTicker.Stop()
	candidateTimer := time.NewTimer(offerTimeout)
	defer candidateTimer.Stop()

	pickupLat2, pickupLng2 := 0.0, 0.0
	if len(r.Pickup.Coordinates) == 2 {
		pickupLng2 = r.Pickup.Coordinates[0]
		pickupLat2 = r.Pickup.Coordinates[1]
	}
	dropoffLat, dropoffLng := 0.0, 0.0
	if len(r.Drop.Coordinates) == 2 {
		dropoffLng = r.Drop.Coordinates[0]
		dropoffLat = r.Drop.Coordinates[1]
	}
	fareVal := 0.0
	driverShareVal := 0.0
	if r.Fare != nil {
		fareVal = r.Fare.Total
		driverShareVal = r.Fare.DriverShare
	}
	tripDistanceKm := 0.0
	tripDurationSeconds := 0
	if r.Route != nil {
		tripDistanceKm = r.Route.DistanceKm
		tripDurationSeconds = r.Route.DurationSeconds
	}
	isSOS := r.EmergencyPriority > 0

	// offerOne publishes a single offer and waits for accept/decline/timeout.
	// Returns (accepted, aborted): accepted → caller assigns and returns;
	// aborted → ride left SEARCHING, caller must stop the loop.
	offerOne := func(candidate Candidate, idx, total int) (bool, bool) {
		logger.Log.Info().Str("ride_id", rideIDStr).Str("driver_id", candidate.DriverID).Int("eta", candidate.ETASeconds).Int("candidate", idx).Int("total", total).Str("request_id", reqID).Msg("Offering to driver")

		r.DispatchMetadata.OffersSent++

		d.publishOffer(eventbus.RideDriverOfferedPayload{
			RideID:              rideIDStr,
			DriverID:            candidate.DriverID,
			UserID:              r.UserID,
			PickupLat:           pickupLat2,
			PickupLng:           pickupLng2,
			PickupAddress:       r.PickupAddress,
			DropoffLat:          dropoffLat,
			DropoffLng:          dropoffLng,
			DropAddress:         r.DropAddress,
			ETASeconds:          candidate.ETASeconds,
			PickupDistanceKm:    candidate.DistanceKm,
			TripDistanceKm:      tripDistanceKm,
			TripDurationSeconds: tripDurationSeconds,
			Fare:                fareVal,
			DriverShare:         driverShareVal,
			PaymentMode:         r.PaymentMode,
			IsSOS:               isSOS,
			AmbTypeID:           ambTypeID,
			OfferedAt:           time.Now().UTC().Format(time.RFC3339),
			OfferExpiresIn:      offerTimeoutSec,
			RequestID:           reqID,
		})

		d.mu.RLock()
		acceptCh := d.acceptChannels[rideIDStr]
		declineCh := d.declineChannels[rideIDStr]
		d.mu.RUnlock()

		if !candidateTimer.Stop() {
			<-candidateTimer.C
		}
		candidateTimer.Reset(offerTimeout)

		for {
			select {
			case acceptedDriverID := <-acceptCh:
				if acceptedDriverID == candidate.DriverID {
					r.DispatchMetadata.AssignmentLatencyMs = int(time.Since(startTime).Milliseconds())
					logger.Log.Info().Str("ride_id", rideIDStr).Str("driver_id", candidate.DriverID).Str("request_id", reqID).Msg("Driver accepted the ride")
					metrics.ObserveDispatchLatency(time.Since(startTime))
					d.persistDispatchMetadata(rideIDStr, &r.DispatchMetadata)
					return true, false
				}
				return false, false
			case declinedDriverID := <-declineCh:
				if declinedDriverID == candidate.DriverID {
					r.DispatchMetadata.OffersDeclined++
					logger.Log.Info().Str("ride_id", rideIDStr).Str("driver_id", candidate.DriverID).Str("request_id", reqID).Msg("Driver declined. Moving to next.")
				}
				return false, false
			case <-candidateTimer.C:
				r.DispatchMetadata.OffersTimedOut++
				d.markOfferStatus(rideIDStr, candidate.DriverID, "EXPIRED")
				logger.Log.Info().Str("ride_id", rideIDStr).Str("driver_id", candidate.DriverID).Str("request_id", reqID).Msg("Driver timed out. Moving to next.")
				return false, false
			case <-checkTicker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				currentRide, err := d.RideStore.GetRideByID(ctx, rideIDStr)
				cancel()
				if err != nil || currentRide == nil || currentRide.Status != ride.StatusSearching {
					d.closeRideOffers(rideIDStr, "WITHDRAWN")
					logger.Log.Warn().Str("ride_id", rideIDStr).Msg("Ride was cancelled externally, stopping matching loop")
					return false, true
				}
			}
		}
	}

	offered := make(map[string]bool)
	hospitalOffered := 0

	// offerBroadcast publishes the ride to all candidates at once and waits
	// for the first accept inside a single 30s window. Returns (accepted,
	// aborted): accepted → a driver won and losers were withdrawn; aborted →
	// ride left SEARCHING, caller must stop the loop. All-declined or window
	// expiry returns (false, false) so the caller falls through to exhaustion.
	offerBroadcast := func(candidates []Candidate) (bool, bool) {
		total := len(candidates) + hospitalOffered
		for i, c := range candidates {
			logger.Log.Info().Str("ride_id", rideIDStr).Str("driver_id", c.DriverID).Int("eta", c.ETASeconds).Int("candidate", i+1).Int("total", total).Str("request_id", reqID).Msg("Broadcasting to driver")

			r.DispatchMetadata.OffersSent++

			d.publishOffer(eventbus.RideDriverOfferedPayload{
				RideID:              rideIDStr,
				DriverID:            c.DriverID,
				UserID:              r.UserID,
				PickupLat:           pickupLat2,
				PickupLng:           pickupLng2,
				PickupAddress:       r.PickupAddress,
				DropoffLat:          dropoffLat,
				DropoffLng:          dropoffLng,
				DropAddress:         r.DropAddress,
				ETASeconds:          c.ETASeconds,
				PickupDistanceKm:    c.DistanceKm,
				TripDistanceKm:      tripDistanceKm,
				TripDurationSeconds: tripDurationSeconds,
				Fare:                fareVal,
				DriverShare:         driverShareVal,
				PaymentMode:         r.PaymentMode,
				IsSOS:               isSOS,
				AmbTypeID:           ambTypeID,
				OfferedAt:           time.Now().UTC().Format(time.RFC3339),
				OfferExpiresIn:      offerTimeoutSec,
				RequestID:           reqID,
			})
		}

		d.mu.RLock()
		acceptCh := d.acceptChannels[rideIDStr]
		declineCh := d.declineChannels[rideIDStr]
		d.mu.RUnlock()

		if !candidateTimer.Stop() {
			select {
			case <-candidateTimer.C:
			default:
			}
		}
		candidateTimer.Reset(offerTimeout)

		declined := 0
		for {
			select {
			case acceptedDriverID := <-acceptCh:
				// The DB CAS in AtomicAssignDriver already picked the winner;
				// the first message here is that winner.
				r.DispatchMetadata.AssignmentLatencyMs = int(time.Since(startTime).Milliseconds())
				logger.Log.Info().Str("ride_id", rideIDStr).Str("driver_id", acceptedDriverID).Str("request_id", reqID).Msg("Driver won broadcast")
				metrics.ObserveDispatchLatency(time.Since(startTime))
				d.persistDispatchMetadata(rideIDStr, &r.DispatchMetadata)
				d.withdrawOthers(rideIDStr, candidates, acceptedDriverID, reqID)
				return true, false
			case <-declineCh:
				r.DispatchMetadata.OffersDeclined++
				declined++
				logger.Log.Info().Str("ride_id", rideIDStr).Int("declined", declined).Int("total", len(candidates)).Str("request_id", reqID).Msg("Broadcast decline")
				if declined >= len(candidates) {
					return false, false
				}
			case <-candidateTimer.C:
				r.DispatchMetadata.OffersTimedOut += len(candidates) - declined
				d.closeRideOffers(rideIDStr, "EXPIRED")
				logger.Log.Info().Str("ride_id", rideIDStr).Int("declined", declined).Int("total", len(candidates)).Str("request_id", reqID).Msg("Broadcast window expired")
				return false, false
			case <-checkTicker.C:
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				currentRide, err := d.RideStore.GetRideByID(ctx, rideIDStr)
				cancel()
				if err != nil || currentRide == nil || currentRide.Status != ride.StatusSearching {
					d.closeRideOffers(rideIDStr, "WITHDRAWN")
					logger.Log.Warn().Str("ride_id", rideIDStr).Msg("Ride was cancelled externally, stopping matching loop")
					return false, true
				}
			}
		}
	}

	// Phase 0 — hospital-first: single nearest MD-registered driver of the
	// destination hospital within 10 km. Miss falls through to normal flow.
	if hospitalID != "" {
		if hospCandidate, ok := d.Matcher.FindBestHospitalDriver(context.Background(), hospitalID, pickupLat, pickupLng, ambTypeID); ok {
			offered[hospCandidate.DriverID] = true
			hospitalOffered = 1
			logger.Log.Info().Str("ride_id", rideIDStr).Str("driver_id", hospCandidate.DriverID).Str("hospital_id", hospitalID).Str("request_id", reqID).Msg("Hospital-first offer")
			accepted, aborted := offerOne(hospCandidate, 1, 1)
			if aborted {
				return
			}
			if accepted {
				return
			}
		}
	}

	// Phase 1 — normal flow: nearest drivers, excluding the hospital-first
	// driver if already offered (never offer the same driver twice).
	maxCand := d.MaxCandidates
	if maxCand <= 0 {
		maxCand = 10
	}
	candidates, err := d.Matcher.FindBestDrivers(context.Background(), pickupLat, pickupLng, maxCand, ambTypeID)
	if err == nil && len(candidates) > 0 && len(offered) > 0 {
		kept := candidates[:0]
		for _, c := range candidates {
			if !offered[c.DriverID] {
				kept = append(kept, c)
			}
		}
		candidates = kept
	}
	if err != nil || len(candidates) == 0 {
		if hospitalOffered == 0 {
			d.closeRideOffers(rideIDStr, "EXPIRED")
			availableTypes := d.Matcher.FindAvailableOtherTypes(pickupLat, pickupLng, ambTypeID)
			logger.Log.Warn().Str("ride_id", rideIDStr).Str("request_id", reqID).Msg("No drivers found. Cancelling.")
			d.RideStore.CancelRide(context.Background(), rideIDStr, ride.StatusSearching, "no_drivers", availableTypes)
			d.EventBus.PublishEvent(eventbus.ChannelRideCancelled, eventbus.RideCancelledPayload{
				RideID:         rideIDStr,
				Reason:         "no_drivers",
				UserID:         r.UserID,
				RequestID:      reqID,
				AvailableTypes: availableTypes,
			})
			return
		}
		// Hospital driver was offered but normal pool is empty/exhausted:
		// fall through to all_drivers_exhausted below.
		candidates = nil
	}

	r.DispatchMetadata.CandidatesSearched = len(candidates) + hospitalOffered

	// Broadcast phase: all candidates get the offer at once, first accept
	// wins. All-declined/expired falls through to exhaustion below.
	if len(candidates) > 0 {
		accepted, aborted := offerBroadcast(candidates)
		if aborted || accepted {
			return
		}
	}

	d.closeRideOffers(rideIDStr, "EXPIRED")
	r.DispatchMetadata.AssignmentLatencyMs = int(time.Since(startTime).Milliseconds())
	d.persistDispatchMetadata(rideIDStr, &r.DispatchMetadata)

	availableTypes := d.Matcher.FindAvailableOtherTypes(pickupLat, pickupLng, ambTypeID)
	logger.Log.Warn().Str("ride_id", rideIDStr).Str("request_id", reqID).Msg("All candidates exhausted. Cancelling.")
	d.RideStore.CancelRide(context.Background(), rideIDStr, ride.StatusSearching, "all_drivers_exhausted", availableTypes)

	d.EventBus.PublishEvent(eventbus.ChannelRideCancelled, eventbus.RideCancelledPayload{
		RideID:         rideIDStr,
		Reason:         "all_drivers_exhausted",
		UserID:         r.UserID,
		RequestID:      reqID,
		AvailableTypes: availableTypes,
	})
}
