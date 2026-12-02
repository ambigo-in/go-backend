-- +goose Up
-- Migration 00028: Add updated_at tracking & index on rides for delta-sync queries

ALTER TABLE rides
    ADD COLUMN IF NOT EXISTS updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

UPDATE rides
SET updated_at = GREATEST(
    created_at,
    COALESCE(assigned_at, created_at),
    COALESCE(arrived_at, created_at),
    COALESCE(started_at, created_at),
    COALESCE(completed_at, created_at),
    COALESCE(cancelled_at, created_at)
);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION set_rides_updated_at()
RETURNS TRIGGER AS $$
BEGIN
    NEW.updated_at = now();
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

DROP TRIGGER IF EXISTS trg_rides_updated_at ON rides;
CREATE TRIGGER trg_rides_updated_at
    BEFORE UPDATE ON rides
    FOR EACH ROW
    EXECUTE FUNCTION set_rides_updated_at();

CREATE INDEX IF NOT EXISTS idx_rides_updated_at_desc
    ON rides (updated_at DESC);

-- +goose Down
DROP INDEX IF EXISTS idx_rides_updated_at_desc;
DROP TRIGGER IF EXISTS trg_rides_updated_at ON rides;
DROP FUNCTION IF EXISTS set_rides_updated_at();
ALTER TABLE rides DROP COLUMN IF EXISTS updated_at;
