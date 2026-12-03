package ride

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ActiveOffer represents a persisted pending ride offer for a driver.
type ActiveOffer struct {
	RideID    string          `json:"ride_id"`
	DriverID  string          `json:"driver_id"`
	Payload   json.RawMessage `json:"payload"`
	Status    string          `json:"status"`
	OfferedAt time.Time       `json:"offered_at"`
	ExpiresAt time.Time       `json:"expires_at"`
}

// UpsertOffer persists or refreshes a pending ride offer for a driver.
func (s *Store) UpsertOffer(ctx context.Context, rideID, driverID string, payload interface{}, offeredAt, expiresAt time.Time) error {
	if s.db == nil || rideID == "" || driverID == "" {
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO ride_offers (ride_id, driver_id, payload, status, offered_at, expires_at, updated_at)
		VALUES ($1::uuid, $2::uuid, $3::jsonb, 'PENDING', $4, $5, now())
		ON CONFLICT (ride_id, driver_id) DO UPDATE
		SET payload = EXCLUDED.payload,
		    status = 'PENDING',
		    offered_at = EXCLUDED.offered_at,
		    expires_at = EXCLUDED.expires_at,
		    updated_at = now()
	`, rideID, driverID, raw, offeredAt, expiresAt)
	return err
}

// MarkOfferStatus updates a single driver's offer status (ACCEPTED, DECLINED, WITHDRAWN, EXPIRED).
func (s *Store) MarkOfferStatus(ctx context.Context, rideID, driverID, status string) error {
	if s.db == nil || rideID == "" || driverID == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, `
		UPDATE ride_offers
		SET status = $3, updated_at = now()
		WHERE ride_id = $1::uuid AND driver_id = $2::uuid
	`, rideID, driverID, status)
	return err
}

// WithdrawOtherOffers marks all other pending offers for rideID as WITHDRAWN.
func (s *Store) WithdrawOtherOffers(ctx context.Context, rideID, winnerDriverID string) error {
	if s.db == nil || rideID == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, `
		UPDATE ride_offers
		SET status = 'WITHDRAWN', updated_at = now()
		WHERE ride_id = $1::uuid AND driver_id <> $2::uuid AND status = 'PENDING'
	`, rideID, winnerDriverID)
	return err
}

// CloseRideOffers marks any remaining pending offers for rideID with the given terminal status.
func (s *Store) CloseRideOffers(ctx context.Context, rideID, status string) error {
	if s.db == nil || rideID == "" {
		return nil
	}
	_, err := s.db.Exec(ctx, `
		UPDATE ride_offers
		SET status = $2, updated_at = now()
		WHERE ride_id = $1::uuid AND status = 'PENDING'
	`, rideID, status)
	return err
}

// ListActiveOffersForDriver returns all unexpired PENDING offers whose rides are still SEARCHING.
// Returns the raw offer payload JSON objects with updated `offer_expires_in` remaining seconds.
func (s *Store) ListActiveOffersForDriver(ctx context.Context, driverID string) ([]json.RawMessage, error) {
	if s.db == nil || driverID == "" {
		return []json.RawMessage{}, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT ro.payload, ro.expires_at
		FROM ride_offers ro
		JOIN rides r ON r.id = ro.ride_id
		WHERE ro.driver_id = $1::uuid
		  AND ro.status = 'PENDING'
		  AND ro.expires_at > now()
		  AND r.status = 'SEARCHING'
		ORDER BY ro.offered_at DESC
	`, driverID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	now := time.Now()
	out := make([]json.RawMessage, 0)
	for rows.Next() {
		var raw []byte
		var expiresAt time.Time
		if err := rows.Scan(&raw, &expiresAt); err != nil {
			return nil, err
		}
		var obj map[string]interface{}
		if err := json.Unmarshal(raw, &obj); err != nil {
			continue
		}
		rem := int(expiresAt.Sub(now).Seconds())
		if rem <= 0 {
			continue
		}
		obj["offer_expires_in"] = rem
		patched, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		out = append(out, patched)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// GetOfferAssignment extracts the vehicle type, pricing region, and locked fare
// breakdown stored in a driver's ride offer payload.
func (s *Store) GetOfferAssignment(ctx context.Context, rideID, driverID string) (*OfferAssignment, error) {
	if s.db == nil || rideID == "" || driverID == "" {
		return nil, nil
	}
	var raw []byte
	err := s.db.QueryRow(ctx, `
		SELECT payload
		FROM ride_offers
		WHERE ride_id = $1::uuid AND driver_id = $2::uuid
	`, rideID, driverID).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	var a OfferAssignment
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	if a.AmbTypeID == "" && a.RegionID == nil && a.Fare == nil {
		return nil, nil
	}
	return &a, nil
}

// CleanupExpiredOffers removes old offer rows (>1 hour past expiry).
func (s *Store) CleanupExpiredOffers(ctx context.Context) (int64, error) {
	if s.db == nil {
		return 0, nil
	}
	tag, err := s.db.Exec(ctx, `DELETE FROM ride_offers WHERE expires_at < now() - interval '1 hour'`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}
