-- +goose Up
-- Migration 00031: Ensure sender_role and sender_name exist on ride_chat_messages
-- when migration 00030 was already applied prior to column additions.
ALTER TABLE ride_chat_messages
    ADD COLUMN IF NOT EXISTS sender_role TEXT NOT NULL DEFAULT '';

ALTER TABLE ride_chat_messages
    ADD COLUMN IF NOT EXISTS sender_name TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE ride_chat_messages
    DROP COLUMN IF EXISTS sender_name;

ALTER TABLE ride_chat_messages
    DROP COLUMN IF EXISTS sender_role;
