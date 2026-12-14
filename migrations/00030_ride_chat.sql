-- +goose Up
-- Migration 00030: Hybrid Ride Chat Messages (Text & Private Photos) with Role Attribution
CREATE TABLE IF NOT EXISTS ride_chat_messages (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    ride_id      UUID NOT NULL REFERENCES rides(id) ON DELETE CASCADE,
    message_type TEXT NOT NULL CHECK (message_type IN ('text', 'image')),
    body         TEXT NOT NULL DEFAULT '',
    media_path   TEXT NOT NULL DEFAULT '',
    sender_id    TEXT NOT NULL,
    source       TEXT NOT NULL CHECK (source IN ('attendant', 'user', 'driver', 'hospital')),
    sender_role  TEXT NOT NULL DEFAULT '',
    sender_name  TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS ride_chat_messages_ride_id_idx
    ON ride_chat_messages (ride_id, created_at);

-- +goose Down
DROP TABLE IF EXISTS ride_chat_messages;
