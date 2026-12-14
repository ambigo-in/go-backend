-- +goose Up
ALTER TABLE hospital_receptionists
    ADD COLUMN IF NOT EXISTS can_manage_rides BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE hospital_receptionists
    DROP COLUMN IF EXISTS can_manage_rides;
