package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"ambigo-backend/api/middleware"
	"ambigo-backend/api/response"
	"ambigo-backend/internal/calling"
	"ambigo-backend/internal/ids"
	"ambigo-backend/internal/requestid"
)

// CallingHandler exposes REST endpoints, LiveKit webhooks, and Centrifuge RPC
// bridges for Ambigo voice/video calls.
type CallingHandler struct {
	Service *calling.Service
}

func NewCallingHandler(svc *calling.Service) *CallingHandler {
	return &CallingHandler{Service: svc}
}

func callerActorFromContext(r *http.Request) (id, role, hospitalID string) {
	id, _ = r.Context().Value(middleware.UserIDKey).(string)
	role, _ = r.Context().Value(middleware.UserRoleKey).(string)
	hospitalID, _ = r.Context().Value(middleware.HospitalIDKey).(string)
	return id, role, hospitalID
}

func writeCallServiceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, calling.ErrUnsupportedRequest):
		response.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, calling.ErrForbidden):
		response.Error(w, "Forbidden for this call", http.StatusForbidden)
	case errors.Is(err, calling.ErrNotFound):
		response.Error(w, "Call not found", http.StatusNotFound)
	case errors.Is(err, calling.ErrCalleeBusy), errors.Is(err, calling.ErrCallerBusy):
		response.ErrorWithReason(w, err.Error(), "call_busy", http.StatusConflict)
	case errors.Is(err, calling.ErrInvalidTransition), errors.Is(err, calling.ErrRideNotCallable):
		response.ErrorWithReason(w, err.Error(), "invalid_call_state", http.StatusConflict)
	case errors.Is(err, calling.ErrLiveKitDisabled):
		response.Error(w, err.Error(), http.StatusServiceUnavailable)
	default:
		response.Error(w, "Call request failed", http.StatusInternalServerError)
	}
}

// HandleRegisterPushTokens upserts FCM + Apple PushKit VoIP device credentials.
func (h *CallingHandler) HandleRegisterPushTokens(w http.ResponseWriter, r *http.Request) {
	id, role, _ := callerActorFromContext(r)
	if !ids.IsValid(id) || role == "" {
		response.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	var req struct {
		DeviceID      string `json:"device_id"`
		SessionID     string `json:"session_id"`
		Platform      string `json:"platform"`
		FCMToken      string `json:"fcm_token"`
		APNsVoIPToken string `json:"apns_voip_token"`
		APNsEnv       string `json:"apns_env"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	platform := strings.ToLower(strings.TrimSpace(req.Platform))
	if req.DeviceID == "" || (platform != "ios" && platform != "android" && platform != "web") {
		response.Error(w, "device_id and valid platform (ios/android/web) are required", http.StatusBadRequest)
		return
	}
	apnsEnv := strings.ToLower(strings.TrimSpace(req.APNsEnv))
	if apnsEnv != "sandbox" {
		apnsEnv = "production"
	}
	err := h.Service.RegisterDeviceTokens(r.Context(), calling.DevicePushToken{
		AccountRole:   role,
		AccountID:     id,
		DeviceID:      strings.TrimSpace(req.DeviceID),
		SessionID:     strings.TrimSpace(req.SessionID),
		Platform:      platform,
		FCMToken:      strings.TrimSpace(req.FCMToken),
		APNsVoIPToken: strings.TrimSpace(req.APNsVoIPToken),
		APNsEnv:       apnsEnv,
	})
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *CallingHandler) HandleInitiateCall(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	var req struct {
		CallType      string `json:"call_type"`
		RideID        string `json:"ride_id"`
		SafetyAlertID string `json:"safety_alert_id"`
		HospitalID    string `json:"hospital_id"`
		CalleeRole    string `json:"callee_role"`
		CalleeID      string `json:"callee_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	res, err := h.Service.InitiateCall(r.Context(), calling.InitiateInput{
		CallType:      calling.CallType(strings.TrimSpace(req.CallType)),
		RideID:        strings.TrimSpace(req.RideID),
		SafetyAlertID: strings.TrimSpace(req.SafetyAlertID),
		HospitalID:    strings.TrimSpace(req.HospitalID),
		CalleeRole:    strings.TrimSpace(req.CalleeRole),
		CalleeID:      strings.TrimSpace(req.CalleeID),
		InitiatorRole: role,
		InitiatorID:   id,
		HospitalCtxID: hospitalID,
		RequestID:     requestid.FromContext(r.Context()),
	})
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, res)
}

func (h *CallingHandler) HandleMarkRinging(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	callID := r.PathValue("id")
	sess, err := h.Service.MarkRinging(r.Context(), callID, role, id, hospitalID)
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, sess)
}

func (h *CallingHandler) HandleAcceptCall(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	callID := r.PathValue("id")
	res, err := h.Service.AcceptCall(r.Context(), callID, role, id, hospitalID)
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, res)
}

func (h *CallingHandler) HandleFreshToken(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	callID := r.PathValue("id")
	token, url, err := h.Service.IssueFreshToken(r.Context(), callID, role, id, hospitalID)
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, map[string]string{
		"call_id":     callID,
		"token":       token,
		"livekit_url": url,
	})
}

func (h *CallingHandler) HandleDeclineCall(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	callID := r.PathValue("id")
	var req struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	sess, err := h.Service.DeclineCall(r.Context(), callID, role, id, hospitalID, strings.TrimSpace(req.Reason))
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, sess)
}

func (h *CallingHandler) HandleCancelCall(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	callID := r.PathValue("id")
	sess, err := h.Service.CancelCall(r.Context(), callID, role, id, hospitalID)
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, sess)
}

func (h *CallingHandler) HandleEndCall(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	callID := r.PathValue("id")
	sess, err := h.Service.EndCall(r.Context(), callID, role, id, hospitalID)
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	response.Success(w, http.StatusOK, sess)
}

func (h *CallingHandler) HandleGetActiveCalls(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	calls, err := h.Service.GetActiveCalls(r.Context(), role, id, hospitalID)
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	if calls == nil {
		calls = []calling.CallSession{}
	}
	response.Success(w, http.StatusOK, map[string]any{"calls": calls})
}

func (h *CallingHandler) HandleListRideCalls(w http.ResponseWriter, r *http.Request) {
	id, role, hospitalID := callerActorFromContext(r)
	rideID := r.PathValue("id")
	calls, err := h.Service.ListRideCalls(r.Context(), rideID, role, id, hospitalID)
	if err != nil {
		writeCallServiceError(w, err)
		return
	}
	if calls == nil {
		calls = []calling.CallSession{}
	}
	response.Success(w, http.StatusOK, map[string]any{"calls": calls})
}

func (h *CallingHandler) HandleLiveKitWebhook(w http.ResponseWriter, r *http.Request) {
	if err := h.Service.HandleWebhook(r); err != nil {
		response.Error(w, "Invalid LiveKit webhook", http.StatusUnauthorized)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("OK"))
}

// Centrifuge CallRPCHandler interface implementation
func (h *CallingHandler) HandleCallRingingRPC(ctx context.Context, callID, actorRole, actorID, hospitalID string) error {
	_, err := h.Service.MarkRinging(ctx, callID, actorRole, actorID, hospitalID)
	return err
}

func (h *CallingHandler) HandleCallDeclineRPC(ctx context.Context, callID, actorRole, actorID, hospitalID, reason string) error {
	_, err := h.Service.DeclineCall(ctx, callID, actorRole, actorID, hospitalID, reason)
	return err
}

func (h *CallingHandler) HandleCallEndRPC(ctx context.Context, callID, actorRole, actorID, hospitalID string) error {
	_, err := h.Service.EndCall(ctx, callID, actorRole, actorID, hospitalID)
	return err
}
