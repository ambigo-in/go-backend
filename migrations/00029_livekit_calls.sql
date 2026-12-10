-- +goose Up
-- Migration 00029: LiveKit + Centrifuge Voice/Video Calling & Dual Push Token Store

-- Dual push token registry supporting per-device FCM (Android/iOS data wake)
-- and Apple PushKit VoIP tokens (.voip topic) cleanly separated from account
-- rows so logout/session replacement/device revocation stay atomic.
CREATE TABLE IF NOT EXISTS device_push_tokens (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    account_role    TEXT NOT NULL,
    account_id      UUID NOT NULL,
    device_id       TEXT NOT NULL,
    session_id      TEXT,
    platform        TEXT NOT NULL, -- 'ios' | 'android' | 'web'
    fcm_token       TEXT,
    apns_voip_token TEXT,
    apns_env        TEXT NOT NULL DEFAULT 'production', -- 'production' | 'sandbox'
    voip_enabled    BOOLEAN NOT NULL DEFAULT TRUE,
    is_active       BOOLEAN NOT NULL DEFAULT TRUE,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_device_push_tokens_entity UNIQUE (account_role, account_id, device_id)
);

CREATE INDEX IF NOT EXISTS idx_device_push_tokens_active_lookup
    ON device_push_tokens (account_role, account_id)
    WHERE is_active = TRUE;

CREATE INDEX IF NOT EXISTS idx_device_push_tokens_session
    ON device_push_tokens (session_id)
    WHERE session_id IS NOT NULL AND is_active = TRUE;

-- Canonical call sessions (System of Record for Ride Voice, Hospital Triage Video,
-- SOS Calls, and Support). Centrifuge keeps only ephemeral catch-up history.
CREATE TABLE IF NOT EXISTS call_sessions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    ride_id            UUID REFERENCES rides(id) ON DELETE SET NULL,
    safety_alert_id    UUID REFERENCES safety_alerts(id) ON DELETE SET NULL,
    hospital_id        UUID REFERENCES hospitals(id) ON DELETE SET NULL,
    room_name          TEXT NOT NULL UNIQUE,
    livekit_room_sid   TEXT,
    call_type          TEXT NOT NULL, -- 'RIDE_VOICE' | 'TRIAGE_VIDEO' | 'SOS_CALL' | 'SUPPORT'
    initiator_role     TEXT NOT NULL,
    initiator_id       UUID,
    callee_role        TEXT NOT NULL,
    callee_id          UUID,
    status             TEXT NOT NULL DEFAULT 'INITIATED', -- 'INITIATED' | 'RINGING' | 'ACTIVE' | 'DECLINED' | 'MISSED' | 'ENDED' | 'FALLBACK_PSTN' | 'FAILED'
    end_reason         TEXT,
    egress_id          TEXT,
    recording_url      TEXT,
    pstn_fallback_used BOOLEAN NOT NULL DEFAULT FALSE,
    initiated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    ringing_at         TIMESTAMPTZ,
    answered_at        TIMESTAMPTZ,
    ended_at           TIMESTAMPTZ,
    duration_seconds   INT NOT NULL DEFAULT 0,
    metadata           JSONB NOT NULL DEFAULT '{}'::jsonb
);

CREATE INDEX IF NOT EXISTS idx_call_sessions_ride
    ON call_sessions (ride_id, initiated_at DESC)
    WHERE ride_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_call_sessions_active_initiator
    ON call_sessions (initiator_role, initiator_id)
    WHERE status IN ('INITIATED', 'RINGING', 'ACTIVE');

CREATE INDEX IF NOT EXISTS idx_call_sessions_active_callee
    ON call_sessions (callee_role, callee_id)
    WHERE status IN ('INITIATED', 'RINGING', 'ACTIVE');

CREATE INDEX IF NOT EXISTS idx_call_sessions_hospital_active
    ON call_sessions (hospital_id, initiated_at DESC)
    WHERE hospital_id IS NOT NULL AND status IN ('INITIATED', 'RINGING', 'ACTIVE');

-- Participants within each call session (with masked UI labels and LiveKit identity)
CREATE TABLE IF NOT EXISTS call_participants (
    id                UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    call_id           UUID NOT NULL REFERENCES call_sessions(id) ON DELETE CASCADE,
    participant_role  TEXT NOT NULL,
    participant_id    UUID,
    livekit_identity  TEXT NOT NULL,
    display_name      TEXT NOT NULL,
    state             TEXT NOT NULL DEFAULT 'INVITED', -- 'INVITED' | 'RINGING' | 'JOINED' | 'LEFT' | 'DECLINED' | 'KICKED'
    can_publish_video BOOLEAN NOT NULL DEFAULT FALSE,
    joined_at         TIMESTAMPTZ,
    left_at           TIMESTAMPTZ,
    CONSTRAINT uq_call_participants_identity UNIQUE (call_id, livekit_identity)
);

CREATE INDEX IF NOT EXISTS idx_call_participants_call
    ON call_participants (call_id);

-- Idempotency table for LiveKit at-least-once webhooks
CREATE TABLE IF NOT EXISTS call_webhook_events (
    event_id    TEXT PRIMARY KEY,
    event_type  TEXT NOT NULL,
    room_name   TEXT NOT NULL,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE IF EXISTS call_webhook_events;
DROP TABLE IF EXISTS call_participants;
DROP TABLE IF EXISTS call_sessions;
DROP TABLE IF EXISTS device_push_tokens;
