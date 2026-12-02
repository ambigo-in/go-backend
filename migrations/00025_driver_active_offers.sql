-- +goose Up
CREATE TABLE IF NOT EXISTS ride_offers (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    ride_id     UUID NOT NULL REFERENCES rides(id) ON DELETE CASCADE,
    driver_id   UUID NOT NULL REFERENCES drivers(id) ON DELETE CASCADE,
    payload     JSONB NOT NULL,
    status      TEXT NOT NULL DEFAULT 'PENDING',
    offered_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at  TIMESTAMPTZ NOT NULL,
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT ride_offers_ride_driver_unique UNIQUE (ride_id, driver_id)
);

CREATE INDEX IF NOT EXISTS idx_ride_offers_driver_pending
    ON ride_offers (driver_id, expires_at)
    WHERE status = 'PENDING';

CREATE INDEX IF NOT EXISTS idx_ride_offers_expires_at
    ON ride_offers (expires_at);

-- +goose Down
DROP INDEX IF EXISTS idx_ride_offers_expires_at;
DROP INDEX IF EXISTS idx_ride_offers_driver_pending;
DROP TABLE IF EXISTS ride_offers;
