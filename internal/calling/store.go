package calling

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ambigo-backend/internal/ids"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store persists device VoIP/FCM tokens, call sessions, participants, and webhook idempotency.
type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) UpsertDevicePushToken(ctx context.Context, tok DevicePushToken) error {
	if !ids.IsValid(tok.AccountID) || tok.AccountRole == "" || tok.DeviceID == "" || tok.Platform == "" {
		return ErrUnsupportedRequest
	}
	if tok.APNsEnv == "" {
		tok.APNsEnv = "production"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO device_push_tokens (
			account_role, account_id, device_id, session_id, platform,
			fcm_token, apns_voip_token, apns_env, voip_enabled, is_active, updated_at
		) VALUES (
			$1, $2::uuid, $3, NULLIF($4, ''), $5,
			NULLIF($6, ''), NULLIF($7, ''), $8, TRUE, TRUE, now()
		)
		ON CONFLICT (account_role, account_id, device_id)
		DO UPDATE SET
			session_id      = COALESCE(NULLIF(EXCLUDED.session_id, ''), device_push_tokens.session_id),
			platform        = EXCLUDED.platform,
			fcm_token       = COALESCE(EXCLUDED.fcm_token, device_push_tokens.fcm_token),
			apns_voip_token = COALESCE(EXCLUDED.apns_voip_token, device_push_tokens.apns_voip_token),
			apns_env        = EXCLUDED.apns_env,
			voip_enabled    = TRUE,
			is_active       = TRUE,
			updated_at      = now()
	`, tok.AccountRole, tok.AccountID, tok.DeviceID, tok.SessionID, tok.Platform, tok.FCMToken, tok.APNsVoIPToken, tok.APNsEnv)
	return err
}

func (s *Store) ListActivePushTokens(ctx context.Context, role, accountID string) ([]DevicePushToken, error) {
	if !ids.IsValid(accountID) || role == "" {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, account_role, account_id::text, device_id,
		       COALESCE(session_id, ''), platform, COALESCE(fcm_token, ''),
		       COALESCE(apns_voip_token, ''), apns_env, voip_enabled, is_active, updated_at
		FROM device_push_tokens
		WHERE account_role = $1 AND account_id = $2::uuid AND is_active = TRUE
		ORDER BY updated_at DESC
	`, role, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []DevicePushToken
	for rows.Next() {
		var d DevicePushToken
		if err := rows.Scan(
			&d.ID, &d.AccountRole, &d.AccountID, &d.DeviceID,
			&d.SessionID, &d.Platform, &d.FCMToken,
			&d.APNsVoIPToken, &d.APNsEnv, &d.VoIPEnabled, &d.IsActive, &d.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) DisableVoIPToken(ctx context.Context, id string) error {
	if !ids.IsValid(id) {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE device_push_tokens SET voip_enabled = FALSE, updated_at = now() WHERE id = $1::uuid`, id)
	return err
}

func (s *Store) DeactivatePushTokensBySession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE device_push_tokens SET is_active = FALSE, updated_at = now() WHERE session_id = $1 AND is_active = TRUE`, sessionID)
	return err
}

func (s *Store) DeactivateOtherDeviceTokens(ctx context.Context, role, accountID, keepSessionID string) error {
	if !ids.IsValid(accountID) || role == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE device_push_tokens
		SET is_active = FALSE, updated_at = now()
		WHERE account_role = $1 AND account_id = $2::uuid AND is_active = TRUE
		  AND ($3 = '' OR session_id IS DISTINCT FROM $3)
	`, role, accountID, keepSessionID)
	return err
}

func (s *Store) DeactivatePushTokensByAccount(ctx context.Context, role, accountID string) error {
	if !ids.IsValid(accountID) {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE device_push_tokens SET is_active = FALSE, fcm_token = NULL, apns_voip_token = NULL, updated_at = now() WHERE account_role = $1 AND account_id = $2::uuid`, role, accountID)
	return err
}

func (s *Store) HasActiveCall(ctx context.Context, role, accountID string) (bool, error) {
	if !ids.IsValid(accountID) || role == "" {
		return false, nil
	}
	var exists bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM call_sessions
			WHERE status IN ('INITIATED', 'RINGING', 'ACTIVE')
			  AND ((initiator_role = $1 AND initiator_id = $2::uuid) OR (callee_role = $1 AND callee_id = $2::uuid))
		)
	`, role, accountID).Scan(&exists)
	return exists, err
}

func (s *Store) CreateCallSession(ctx context.Context, sess *CallSession, participants []CallParticipant) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	meta := sess.Metadata
	if len(meta) == 0 {
		meta = json.RawMessage(`{}`)
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO call_sessions (
			ride_id, safety_alert_id, hospital_id, room_name, livekit_room_sid,
			call_type, initiator_role, initiator_id, callee_role, callee_id, status, metadata
		) VALUES (
			$1::uuid, $2::uuid, $3::uuid, $4, $5,
			$6, $7, $8::uuid, $9, $10::uuid, $11, $12
		)
		RETURNING id::text, initiated_at
	`, sess.RideID, sess.SafetyAlertID, sess.HospitalID, sess.RoomName, sess.LiveKitRoomSID,
		string(sess.CallType), sess.InitiatorRole, sess.InitiatorID, sess.CalleeRole, sess.CalleeID, string(sess.Status), meta,
	).Scan(&sess.ID, &sess.InitiatedAt)
	if err != nil {
		return err
	}

	for i := range participants {
		p := &participants[i]
		p.CallID = sess.ID
		err = tx.QueryRow(ctx, `
			INSERT INTO call_participants (
				call_id, participant_role, participant_id, livekit_identity, display_name, state, can_publish_video
			) VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6, $7)
			RETURNING id::text
		`, p.CallID, p.ParticipantRole, p.ParticipantID, p.LiveKitIdentity, p.DisplayName, p.State, p.CanPublishVideo).Scan(&p.ID)
		if err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

func scanCallRow(row pgx.Row) (*CallSession, error) {
	var c CallSession
	var callType, status string
	err := row.Scan(
		&c.ID, &c.RideID, &c.SafetyAlertID, &c.HospitalID, &c.RoomName, &c.LiveKitRoomSID,
		&callType, &c.InitiatorRole, &c.InitiatorID, &c.CalleeRole, &c.CalleeID,
		&status, &c.EndReason, &c.EgressID, &c.RecordingURL, &c.PSTNFallbackUsed,
		&c.InitiatedAt, &c.RingingAt, &c.AnsweredAt, &c.EndedAt, &c.DurationSeconds, &c.Metadata,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	c.CallType = CallType(callType)
	c.Status = CallStatus(status)
	return &c, nil
}

const callSelectCols = `
	SELECT id::text, ride_id::text, safety_alert_id::text, hospital_id::text, room_name, livekit_room_sid,
	       call_type, initiator_role, initiator_id::text, callee_role, callee_id::text,
	       status, end_reason, egress_id, recording_url, pstn_fallback_used,
	       initiated_at, ringing_at, answered_at, ended_at, duration_seconds, metadata
	FROM call_sessions
`

func (s *Store) GetCallByID(ctx context.Context, callID string) (*CallSession, error) {
	if !ids.IsValid(callID) {
		return nil, nil
	}
	return scanCallRow(s.pool.QueryRow(ctx, callSelectCols+` WHERE id = $1::uuid`, callID))
}

func (s *Store) GetCallByRoomName(ctx context.Context, roomName string) (*CallSession, error) {
	if roomName == "" {
		return nil, nil
	}
	return scanCallRow(s.pool.QueryRow(ctx, callSelectCols+` WHERE room_name = $1`, roomName))
}

// TransitionCallStatus performs an atomic Compare-And-Swap status transition and computes duration when ending.
func (s *Store) TransitionCallStatus(ctx context.Context, callID string, fromStatuses []CallStatus, toStatus CallStatus, endReason *string, pstnFallback bool) (*CallSession, error) {
	if !ids.IsValid(callID) {
		return nil, ErrNotFound
	}
	fromStrs := make([]string, len(fromStatuses))
	for i, st := range fromStatuses {
		fromStrs[i] = string(st)
	}
	row := s.pool.QueryRow(ctx, `
		UPDATE call_sessions
		SET status = $3,
		    end_reason = COALESCE($4, end_reason),
		    pstn_fallback_used = pstn_fallback_used OR $5,
		    ringing_at = CASE WHEN $3 = 'RINGING' AND ringing_at IS NULL THEN now() ELSE ringing_at END,
		    answered_at = CASE WHEN $3 = 'ACTIVE' AND answered_at IS NULL THEN now() ELSE answered_at END,
		    ended_at = CASE WHEN $3 IN ('DECLINED','MISSED','ENDED','FALLBACK_PSTN','FAILED') AND ended_at IS NULL THEN now() ELSE ended_at END,
		    duration_seconds = CASE
		        WHEN $3 IN ('DECLINED','MISSED','ENDED','FALLBACK_PSTN','FAILED') AND answered_at IS NOT NULL
		        THEN GREATEST(0, EXTRACT(EPOCH FROM (now() - answered_at))::int)
		        ELSE duration_seconds
		    END
		WHERE id = $1::uuid AND status = ANY($2::text[])
		RETURNING id::text, ride_id::text, safety_alert_id::text, hospital_id::text, room_name, livekit_room_sid,
		          call_type, initiator_role, initiator_id::text, callee_role, callee_id::text,
		          status, end_reason, egress_id, recording_url, pstn_fallback_used,
		          initiated_at, ringing_at, answered_at, ended_at, duration_seconds, metadata
	`, callID, fromStrs, string(toStatus), endReason, pstnFallback)
	c, err := scanCallRow(row)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, ErrInvalidTransition
	}
	return c, nil
}

func (s *Store) UpdateCallRoomSID(ctx context.Context, callID, roomSID string) error {
	if !ids.IsValid(callID) || roomSID == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `UPDATE call_sessions SET livekit_room_sid = COALESCE(livekit_room_sid, $2) WHERE id = $1::uuid`, callID, roomSID)
	return err
}

func (s *Store) UpdateParticipantState(ctx context.Context, callID, identity, state string) error {
	if !ids.IsValid(callID) || identity == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE call_participants
		SET state = $3,
		    joined_at = CASE WHEN $3 = 'JOINED' AND joined_at IS NULL THEN now() ELSE joined_at END,
		    left_at = CASE WHEN $3 IN ('LEFT','KICKED','DECLINED') AND left_at IS NULL THEN now() ELSE left_at END
		WHERE call_id = $1::uuid AND livekit_identity = $2
	`, callID, identity, state)
	return err
}

func (s *Store) UpsertParticipantState(ctx context.Context, callID, role, participantID, identity, displayName, state string, canVideo bool) error {
	if !ids.IsValid(callID) || identity == "" {
		return nil
	}
	var pid *string
	if ids.IsValid(participantID) {
		pid = &participantID
	}
	if strings.TrimSpace(displayName) == "" {
		displayName = "Ambigo"
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO call_participants (
			call_id, participant_role, participant_id, livekit_identity, display_name, state, can_publish_video, joined_at
		) VALUES (
			$1::uuid, $2, $3::uuid, $4, $5, $6, $7,
			CASE WHEN $6 = 'JOINED' THEN now() ELSE NULL END
		)
		ON CONFLICT (call_id, livekit_identity) DO UPDATE SET
			state = EXCLUDED.state,
			display_name = COALESCE(NULLIF(EXCLUDED.display_name, ''), call_participants.display_name),
			joined_at = CASE WHEN EXCLUDED.state = 'JOINED' AND call_participants.joined_at IS NULL THEN now() ELSE call_participants.joined_at END,
			left_at = CASE
				WHEN EXCLUDED.state IN ('LEFT','KICKED','DECLINED') THEN COALESCE(call_participants.left_at, now())
				WHEN EXCLUDED.state = 'JOINED' THEN NULL
				ELSE call_participants.left_at
			END
	`, callID, role, pid, identity, displayName, state, canVideo)
	return err
}

func (s *Store) CountJoinedParticipants(ctx context.Context, callID string) (int, error) {
	if !ids.IsValid(callID) {
		return 0, nil
	}
	var cnt int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM call_participants WHERE call_id = $1::uuid AND state = 'JOINED'`, callID).Scan(&cnt)
	return cnt, err
}

func scanCallRows(rows pgx.Rows) ([]CallSession, error) {
	defer rows.Close()
	var list []CallSession
	for rows.Next() {
		var c CallSession
		var callType, status string
		if err := rows.Scan(
			&c.ID, &c.RideID, &c.SafetyAlertID, &c.HospitalID, &c.RoomName, &c.LiveKitRoomSID,
			&callType, &c.InitiatorRole, &c.InitiatorID, &c.CalleeRole, &c.CalleeID,
			&status, &c.EndReason, &c.EgressID, &c.RecordingURL, &c.PSTNFallbackUsed,
			&c.InitiatedAt, &c.RingingAt, &c.AnsweredAt, &c.EndedAt, &c.DurationSeconds, &c.Metadata,
		); err != nil {
			return nil, err
		}
		c.CallType = CallType(callType)
		c.Status = CallStatus(status)
		list = append(list, c)
	}
	return list, rows.Err()
}

func (s *Store) GetActiveCallsForEntity(ctx context.Context, role, accountID, hospitalID string) ([]CallSession, error) {
	if !ids.IsValid(accountID) || role == "" {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, callSelectCols+`
		WHERE status IN ('INITIATED', 'RINGING', 'ACTIVE')
		  AND (
		    (initiator_role = $1 AND initiator_id = $2::uuid)
		    OR (callee_role = $1 AND callee_id = $2::uuid)
		    OR ($1 IN ('hospital_md', 'hospital_receptionist', 'hospital_staff') AND $3 <> '' AND hospital_id = $3::uuid AND call_type = 'TRIAGE_VIDEO')
		    OR ($1 = 'admin' AND call_type IN ('SOS_CALL', 'SUPPORT'))
		  )
		ORDER BY initiated_at DESC
		LIMIT 5
	`, role, accountID, hospitalID)
	if err != nil {
		return nil, err
	}
	return scanCallRows(rows)
}

func (s *Store) ListCallsByRide(ctx context.Context, rideID string) ([]CallSession, error) {
	if !ids.IsValid(rideID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, callSelectCols+` WHERE ride_id = $1::uuid ORDER BY initiated_at DESC LIMIT 50`, rideID)
	if err != nil {
		return nil, err
	}
	return scanCallRows(rows)
}

func (s *Store) ListExpiredRingingCalls(ctx context.Context, maxAge time.Duration) ([]CallSession, error) {
	cutoff := time.Now().Add(-maxAge)
	rows, err := s.pool.Query(ctx, callSelectCols+`
		WHERE status IN ('INITIATED', 'RINGING') AND initiated_at < $1
		LIMIT 100
	`, cutoff)
	if err != nil {
		return nil, err
	}
	return scanCallRows(rows)
}

func (s *Store) ListActiveRideCalls(ctx context.Context, rideID string) ([]CallSession, error) {
	if !ids.IsValid(rideID) {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, callSelectCols+`
		WHERE ride_id = $1::uuid AND status IN ('INITIATED', 'RINGING', 'ACTIVE')
	`, rideID)
	if err != nil {
		return nil, err
	}
	return scanCallRows(rows)
}

// AnonymizeAccount removes push tokens and nulls account UUID references when an account deletes permanently.
func (s *Store) AnonymizeAccount(ctx context.Context, role, accountID string) error {
	if !ids.IsValid(accountID) || role == "" {
		return nil
	}
	if err := s.DeactivatePushTokensByAccount(ctx, role, accountID); err != nil {
		return fmt.Errorf("deactivate push tokens: %w", err)
	}
	reason := EndReasonAccountDeleted
	_, _ = s.pool.Exec(ctx, `
		UPDATE call_sessions
		SET status = 'ENDED', end_reason = COALESCE(end_reason, $3), ended_at = COALESCE(ended_at, now())
		WHERE status IN ('INITIATED', 'RINGING', 'ACTIVE')
		  AND ((initiator_role = $1 AND initiator_id = $2::uuid) OR (callee_role = $1 AND callee_id = $2::uuid))
	`, role, accountID, reason)
	_, _ = s.pool.Exec(ctx, `UPDATE call_sessions SET initiator_id = NULL WHERE initiator_role = $1 AND initiator_id = $2::uuid`, role, accountID)
	_, _ = s.pool.Exec(ctx, `UPDATE call_sessions SET callee_id = NULL WHERE callee_role = $1 AND callee_id = $2::uuid`, role, accountID)
	_, _ = s.pool.Exec(ctx, `UPDATE call_participants SET participant_id = NULL WHERE participant_role = $1 AND participant_id = $2::uuid`, role, accountID)
	return nil
}

// RecordWebhookEvent inserts the webhook event ID atomically; returns false if already processed.
func (s *Store) RecordWebhookEvent(ctx context.Context, eventID, eventType, roomName string) (bool, error) {
	if eventID == "" {
		return true, nil
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO call_webhook_events (event_id, event_type, room_name)
		VALUES ($1, $2, $3)
		ON CONFLICT (event_id) DO NOTHING
	`, eventID, eventType, roomName)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
