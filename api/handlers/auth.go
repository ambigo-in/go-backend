package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"time"

	"ambigo-backend/api/middleware"
	"ambigo-backend/api/response"
	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/ids"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/referral"
	"ambigo-backend/internal/requestid"
)

var mobileRegex = regexp.MustCompile(`^[6-9]\d{9}$`)

type AuthHandler struct {
	AuthStore              *auth.Store
	EventBus               *eventbus.InMemoryBus
	JWTSecret              string
	SMSCfg                 auth.SMSCountryConfig
	AllowStaleRefreshChain bool
	ReferralService        *referral.Service
	MDStore                *admin.Store
	ReviewOTPNumbers       map[string]bool
	ReviewOTPCode          string
}

func NewAuthHandler(authStore *auth.Store, eventBus *eventbus.InMemoryBus, jwtSecret string, smsCfg auth.SMSCountryConfig, allowStaleRefreshChain bool, referralService *referral.Service) *AuthHandler {
	return &AuthHandler{
		AuthStore:              authStore,
		EventBus:               eventBus,
		JWTSecret:              jwtSecret,
		SMSCfg:                 smsCfg,
		AllowStaleRefreshChain: allowStaleRefreshChain,
		ReferralService:        referralService,
	}
}

// SetMDStore wires MD ambulance link checks (nil-safe when unset, e.g. tests).
func (h *AuthHandler) SetMDStore(store *admin.Store) {
	h.MDStore = store
}

// SetReviewOTP enables fixed-code login for App Store review test numbers.
func (h *AuthHandler) SetReviewOTP(numbers map[string]bool, code string) {
	h.ReviewOTPNumbers = numbers
	h.ReviewOTPCode = code
}

func (h *AuthHandler) isReviewNumber(mobile string) bool {
	return h.ReviewOTPNumbers[mobile]
}

// blockedByMD reports whether an MD-linked mobile has no active link.
// Public mobiles (zero links) or unset store are never blocked.
func (h *AuthHandler) blockedByMD(ctx context.Context, mobile string) bool {
	if h.MDStore == nil || mobile == "" {
		return false
	}
	blocked, err := h.MDStore.IsMobileBlockedByMD(ctx, mobile)
	if err != nil {
		return false
	}
	return blocked
}

type otpPayload struct {
	Mobile       string `json:"mobile"`
	AppSignature string `json:"app_signature,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	DeviceName   string `json:"device_name,omitempty"`
}

type verifyPayload struct {
	Name         string `json:"name,omitempty"`
	Mobile       string `json:"mobile"`
	OTP          string `json:"otp"`
	ReferralCode string `json:"referral_code,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	DeviceName   string `json:"device_name,omitempty"`
	FCMToken     string `json:"fcm_token,omitempty"`
}

func (h *AuthHandler) HandleUserRequestOTP(w http.ResponseWriter, r *http.Request) {
	var payload otpPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	// V11: Validate mobile number
	if !mobileRegex.MatchString(payload.Mobile) {
		response.Error(w, "Invalid mobile number", http.StatusBadRequest)
		return
	}

	// App Store review test number: fixed code accepted at verify, no SMS.
	if h.isReviewNumber(payload.Mobile) {
		var name string
		if existingUser, _ := h.AuthStore.FindUserByMobile(r.Context(), payload.Mobile); existingUser != nil {
			name = existingUser.Name
		}
		response.Success(w, http.StatusOK, map[string]string{"detail": "OTP sent", "name": name})
		return
	}

	// V13: Check account lockout
	locked, err := h.AuthStore.IsOTPLocked(r.Context(), payload.Mobile)
	if err != nil {
		response.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if locked {
		response.Error(w, "Too many attempts. Try again later.", http.StatusTooManyRequests)
		return
	}

	otp, err := h.AuthStore.GenerateAndStoreOTP(r.Context(), payload.Mobile)
	if err != nil {
		logger.Log.Error().Err(err).Str("mobile", payload.Mobile).Str("request_id", requestid.FromContext(r.Context())).Msg("Failed to generate OTP")
		response.Error(w, "Failed to send OTP", http.StatusInternalServerError)
		return
	}

	reqID := requestid.FromContext(r.Context())
	h.EventBus.PublishEvent(eventbus.ChannelAuthOTPRequested, eventbus.AuthOTPRequestedPayload{
		Mobile: payload.Mobile, Role: "user", RequestID: reqID,
	})

	// Async SMS: OTP already persisted, return 200 immediately and deliver
	// SMS on the background worker with retry. Avoids blocking the HTTP
	// handler for up to 10s on SMSCountry latency.
	auth.SendSMSAsync(h.SMSCfg, payload.Mobile, otp, payload.AppSignature)

	// Look up existing user to show name on OTP screen
	var name string
	existingUser, _ := h.AuthStore.FindUserByMobile(r.Context(), payload.Mobile)
	if existingUser != nil {
		name = existingUser.Name
	}
	response.Success(w, http.StatusOK, map[string]string{"detail": "OTP sent", "name": name})
}

func (h *AuthHandler) HandleUserVerifyOTP(w http.ResponseWriter, r *http.Request) {
	var payload verifyPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	if !mobileRegex.MatchString(payload.Mobile) {
		response.Error(w, "Invalid mobile number", http.StatusBadRequest)
		return
	}

	var valid bool
	if h.isReviewNumber(payload.Mobile) {
		valid = payload.OTP == h.ReviewOTPCode
	} else {
		// V13: Check lockout before OTP verify
		locked, err := h.AuthStore.IsOTPLocked(r.Context(), payload.Mobile)
		if err != nil {
			response.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if locked {
			response.Error(w, "Too many attempts. Try again later.", http.StatusTooManyRequests)
			return
		}

		// V2: VerifyOTP now checks expiry in application code
		valid, err = h.AuthStore.VerifyOTP(r.Context(), payload.Mobile, payload.OTP)
		if err != nil {
			response.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if !valid {
			// V13: Track failed attempt
			_ = h.AuthStore.IncrementFailedOTP(r.Context(), payload.Mobile)
		} else {
			// V13: Reset failed attempts on success
			_ = h.AuthStore.ResetFailedOTP(r.Context(), payload.Mobile)
		}
	}
	if !valid {
		response.Error(w, "Invalid OTP", http.StatusUnauthorized)
		return
	}

	user, err := h.AuthStore.FindUserByMobile(r.Context(), payload.Mobile)
	if err != nil {
		response.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}

	reqID := requestid.FromContext(r.Context())

	if user == nil {
		if payload.Name == "" {
			response.Error(w, "Name is required for new users", http.StatusBadRequest)
			return
		}
		// V17/V20: Validate referral code against users/drivers my_referral_code
		if payload.ReferralCode != "" && h.ReferralService != nil {
			// Check if the code exists (owned by any user or driver)
			codeOwnerUser, _ := h.AuthStore.FindUserByReferralCode(r.Context(), payload.ReferralCode)
			codeOwnerDriver, _ := h.AuthStore.FindDriverByReferralCode(r.Context(), payload.ReferralCode)
			if codeOwnerUser == nil && codeOwnerDriver == nil {
				response.Error(w, "Invalid referral code", http.StatusBadRequest)
				return
			}
		}
		user, err = h.AuthStore.CreateUser(r.Context(), payload.Name, payload.Mobile, payload.ReferralCode)
		if err != nil {
			logger.Log.Error().Err(err).Str("mobile", payload.Mobile).Str("request_id", reqID).Msg("Failed to create user")
			response.Error(w, "Registration failed", http.StatusInternalServerError)
			return
		}
		// Generate a personal referral code for this new user
		if h.ReferralService != nil {
			if _, err := h.ReferralService.GetOrCreateUserCode(r.Context(), user.ID); err != nil {
				logger.Log.Error().Err(err).Str("user_id", user.ID).Str("request_id", reqID).Msg("Failed to generate referral code for new user")
			}
		}
		h.EventBus.PublishEvent(eventbus.ChannelAuthUserRegistered, eventbus.AuthUserRegisteredPayload{
			UserID: user.ID, Mobile: payload.Mobile, Name: payload.Name, RequestID: reqID,
		})
		// V20: Process referral after user creation
		if payload.ReferralCode != "" && h.ReferralService != nil {
			if err := h.ReferralService.ProcessSignupReferral(r.Context(), user.ID, "user", payload.ReferralCode); err != nil {
				logger.Log.Error().Err(err).Str("user_id", user.ID).Str("code", payload.ReferralCode).Str("request_id", reqID).Msg("Failed to process signup referral")
			}
		}
	}

	// Single-device: revoke previous sessions like driver (user strict single-device)
	_, _ = h.AuthStore.RevokeAllUserRefreshTokens(r.Context(), user.ID, "session_replaced")

	// V8: Generate access token + refresh token
	accessToken, err := auth.GenerateAccessToken(user.ID, "user", h.JWTSecret)
	if err != nil {
		response.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}

	sessionID := auth.NewSessionID()
	refreshToken, _, err := h.AuthStore.CreateRefreshToken(r.Context(), user.ID, "user", sessionID, payload.DeviceID, payload.DeviceName)
	if err != nil {
		response.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}
	// Session-scoped push token for the single-session kill-switch.
	_ = h.AuthStore.SetSessionFCMToken(r.Context(), user.ID, sessionID, payload.FCMToken)
	if payload.FCMToken != "" {
		_ = h.AuthStore.UpdateUserFCM(r.Context(), user.ID, payload.FCMToken)
	}

	h.AuthStore.UpdateUserJWT(r.Context(), user.ID, accessToken)

	h.EventBus.PublishEvent(eventbus.ChannelAuthUserLoggedIn, eventbus.AuthUserLoggedInPayload{
		UserID: user.ID, Mobile: payload.Mobile, RequestID: reqID,
	})
	// Always publish session_replaced on new login so WS manager records the
	// authoritative session_id and kicks any old connections, even if refresh
	// tokens were already cleaned up by a prior logout.
	h.EventBus.PublishEvent(eventbus.ChannelAuthSessionReplaced, eventbus.AuthSessionReplacedPayload{
		UserID: user.ID, Role: "user", SessionID: sessionID, Mobile: payload.Mobile, RequestID: reqID,
	})

	response.Success(w, http.StatusOK, map[string]string{
		"access_token":  accessToken,
		"refresh_token": refreshToken,
		"session_id":    sessionID,
	})
}

func (h *AuthHandler) HandleDriverRequestOTP(w http.ResponseWriter, r *http.Request) {
	var payload otpPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	if !mobileRegex.MatchString(payload.Mobile) {
		response.Error(w, "Invalid mobile number", http.StatusBadRequest)
		return
	}

	// MD-linked mobiles need an active ambulance link; public mobiles bypass.
	if h.blockedByMD(r.Context(), payload.Mobile) {
		response.Error(w, "Ambulance deactivated by hospital", http.StatusForbidden)
		return
	}

	// App Store review test number: fixed code accepted at verify, no SMS.
	if h.isReviewNumber(payload.Mobile) {
		var name string
		if existingDriver, _ := h.AuthStore.FindDriverByMobile(r.Context(), payload.Mobile); existingDriver != nil {
			name = existingDriver.Name
		}
		response.Success(w, http.StatusOK, map[string]string{"detail": "OTP sent", "name": name})
		return
	}

	locked, err := h.AuthStore.IsOTPLocked(r.Context(), payload.Mobile)
	if err != nil {
		response.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	if locked {
		response.Error(w, "Too many attempts. Try again later.", http.StatusTooManyRequests)
		return
	}

	otp, err := h.AuthStore.GenerateAndStoreOTP(r.Context(), payload.Mobile)
	if err != nil {
		logger.Log.Error().Err(err).Str("mobile", payload.Mobile).Str("request_id", requestid.FromContext(r.Context())).Msg("Failed to generate OTP")
		response.Error(w, "Failed to send OTP", http.StatusInternalServerError)
		return
	}

	reqID := requestid.FromContext(r.Context())
	h.EventBus.PublishEvent(eventbus.ChannelAuthOTPRequested, eventbus.AuthOTPRequestedPayload{
		Mobile: payload.Mobile, Role: "driver", RequestID: reqID,
	})

	auth.SendSMSAsync(h.SMSCfg, payload.Mobile, otp, payload.AppSignature)

	// Look up existing driver to show name on OTP screen
	var name string
	existingDriver, _ := h.AuthStore.FindDriverByMobile(r.Context(), payload.Mobile)
	if existingDriver != nil {
		name = existingDriver.Name
	}
	response.Success(w, http.StatusOK, map[string]string{"detail": "OTP sent", "name": name})
}

func (h *AuthHandler) HandleDriverVerifyOTP(w http.ResponseWriter, r *http.Request) {
	var payload verifyPayload
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	if !mobileRegex.MatchString(payload.Mobile) {
		response.Error(w, "Invalid mobile number", http.StatusBadRequest)
		return
	}

	// MD-linked mobiles need an active ambulance link; public mobiles bypass.
	if h.blockedByMD(r.Context(), payload.Mobile) {
		response.Error(w, "Ambulance deactivated by hospital", http.StatusForbidden)
		return
	}

	var valid bool
	if h.isReviewNumber(payload.Mobile) {
		valid = payload.OTP == h.ReviewOTPCode
	} else {
		locked, err := h.AuthStore.IsOTPLocked(r.Context(), payload.Mobile)
		if err != nil {
			response.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if locked {
			response.Error(w, "Too many attempts. Try again later.", http.StatusTooManyRequests)
			return
		}

		valid, err = h.AuthStore.VerifyOTP(r.Context(), payload.Mobile, payload.OTP)
		if err != nil || !valid {
			_ = h.AuthStore.IncrementFailedOTP(r.Context(), payload.Mobile)
			response.Error(w, "Invalid OTP", http.StatusUnauthorized)
			return
		}
		_ = h.AuthStore.ResetFailedOTP(r.Context(), payload.Mobile)
	}
	if !valid {
		response.Error(w, "Invalid OTP", http.StatusUnauthorized)
		return
	}

	driver, err := h.AuthStore.FindDriverByMobile(r.Context(), payload.Mobile)
	if err != nil {
		response.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}

	role := "driver"
	driverID := ""
	reqID := requestid.FromContext(r.Context())

	if driver != nil {
		driverID = driver.ID
	} else {
		role = "unvrf_driver"
		unverifiedDriver, err := h.AuthStore.FindUnverifiedDriverByMobile(r.Context(), payload.Mobile)
		if err != nil {
			response.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if unverifiedDriver == nil {
			if payload.Name == "" {
				response.Error(w, "Name is required to register", http.StatusBadRequest)
				return
			}
			// V20: Validate referral code for new drivers
			if payload.ReferralCode != "" && h.ReferralService != nil {
				codeOwnerUser, _ := h.AuthStore.FindUserByReferralCode(r.Context(), payload.ReferralCode)
				codeOwnerDriver, _ := h.AuthStore.FindDriverByReferralCode(r.Context(), payload.ReferralCode)
				if codeOwnerUser == nil && codeOwnerDriver == nil {
					response.Error(w, "Invalid referral code", http.StatusBadRequest)
					return
				}
			}
			unverifiedDriver, err = h.AuthStore.CreateUnverifiedDriver(r.Context(), payload.Name, payload.Mobile)
			if err != nil {
				logger.Log.Error().Err(err).Str("mobile", payload.Mobile).Str("request_id", reqID).Msg("Failed to create driver")
				response.Error(w, "Registration failed", http.StatusInternalServerError)
				return
			}
			// Generate a personal referral code for this new driver
			if h.ReferralService != nil {
				// Note: For unverified drivers, we generate their code but referral processing
				// will use the unverified driver's ID. The code is stored in the drivers collection
				// only after approval, so we defer full referral processing.
			}
			h.EventBus.PublishEvent(eventbus.ChannelAuthDriverCreated, eventbus.AuthDriverCreatedPayload{
				DriverID: unverifiedDriver.ID, Mobile: payload.Mobile, Name: payload.Name, RequestID: reqID,
			})
			// V20: Process referral after driver creation
			if payload.ReferralCode != "" && h.ReferralService != nil {
				if err := h.ReferralService.ProcessSignupReferral(r.Context(), unverifiedDriver.ID, "driver", payload.ReferralCode); err != nil {
					logger.Log.Error().Err(err).Str("driver_id", unverifiedDriver.ID).Str("code", payload.ReferralCode).Str("request_id", reqID).Msg("Failed to process driver signup referral")
				}
			}
		}
		driverID = unverifiedDriver.ID
	}

	// Revoke all previous sessions so only this device stays logged in
	_, err = h.AuthStore.RevokeAllUserRefreshTokens(r.Context(), driverID, "session_replaced")
	if err != nil {
		logger.Log.Error().Err(err).Str("driver_id", driverID).Str("request_id", reqID).Msg("Failed to revoke old driver sessions")
	}

	accessToken, err := auth.GenerateAccessToken(driverID, role, h.JWTSecret)
	if err != nil {
		response.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}

	sessionID := auth.NewSessionID()
	refreshToken, _, err := h.AuthStore.CreateRefreshToken(r.Context(), driverID, role, sessionID, payload.DeviceID, payload.DeviceName)
	if err != nil {
		response.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}
	// Session-scoped push token for the single-session kill-switch.
	_ = h.AuthStore.SetSessionFCMToken(r.Context(), driverID, sessionID, payload.FCMToken)
	if payload.FCMToken != "" && role == "driver" {
		_ = h.AuthStore.UpdateDriverFCM(r.Context(), driverID, payload.FCMToken)
	}

	if role == "driver" {
		h.AuthStore.UpdateDriverJWT(r.Context(), driverID, accessToken)
	} else {
		h.AuthStore.UpdateUnverifiedDriverJWT(r.Context(), driverID, accessToken)
	}

	h.EventBus.PublishEvent(eventbus.ChannelAuthDriverLoggedIn, eventbus.AuthDriverLoggedInPayload{
		DriverID: driverID, Mobile: payload.Mobile, Role: role, RequestID: reqID,
	})

	// Always publish session_replaced on new login so WS manager records the
	// authoritative session_id and kicks any old connections, even if refresh
	// tokens were already cleaned up by a prior logout.
	h.EventBus.PublishEvent(eventbus.ChannelAuthSessionReplaced, eventbus.AuthSessionReplacedPayload{
		UserID: driverID, Role: role, SessionID: sessionID, Mobile: payload.Mobile, RequestID: reqID,
	})

	response.Success(w, http.StatusOK, map[string]string{
		"access_token":  accessToken,
		"refresh_token": refreshToken,
		"session_id":    sessionID,
	})
}

const refreshRaceMaxAttempts = 5

type refreshTokenStore interface {
	LookupRefreshTokenByHash(ctx context.Context, tokenStr string) (*auth.RefreshToken, error)
	RotateById(ctx context.Context, oldToken *auth.RefreshToken, deviceID, deviceName string) (*auth.RefreshToken, string, error)
	FindLiveInChain(ctx context.Context, startingFrom *auth.RefreshToken) (*auth.RefreshToken, error)
	SetSessionFCMToken(ctx context.Context, userID, sessionID, fcmToken string) error
	UpdateUserFCM(ctx context.Context, userID, fcmToken string) error
	UpdateDriverFCM(ctx context.Context, driverID, fcmToken string) error
}

// V8: Token refresh endpoint with chain lineage (handles cold-boot retry storms)
func (h *AuthHandler) HandleRefreshToken(w http.ResponseWriter, r *http.Request) {
	h.handleRefreshWithStore(w, r, h.AuthStore)
}

func (h *AuthHandler) handleRefreshWithStore(w http.ResponseWriter, r *http.Request, store refreshTokenStore) {
	reqID := requestid.FromContext(r.Context())
	var payload struct {
		RefreshToken string `json:"refresh_token"`
		DeviceID     string `json:"device_id,omitempty"`
		DeviceName   string `json:"device_name,omitempty"`
		FCMToken     string `json:"fcm_token,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.RefreshToken == "" {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	var lastDoc *auth.RefreshToken
	for attempt := 0; attempt < refreshRaceMaxAttempts; attempt++ {
		// Re-read on every iteration so concurrent race losers see updated
		// RevokedReason and SupersededBy instead of a stale pre-race snapshot.
		tokenDoc, err := store.LookupRefreshTokenByHash(r.Context(), payload.RefreshToken)
		if err != nil {
			response.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if tokenDoc == nil {
			response.Error(w, "Invalid or expired refresh token", http.StatusUnauthorized)
			return
		}
		lastDoc = tokenDoc

		// Attempt 1: If token is live, rotate it (fast path)
		if !tokenDoc.Revoked && time.Now().Before(tokenDoc.ExpiresAt) {
			newRT, newTokenStr, err := store.RotateById(r.Context(), tokenDoc, payload.DeviceID, payload.DeviceName)
			if err == nil {
				h.respondRefreshSuccess(w, r, store, newRT, newTokenStr, payload.FCMToken)
				return
			}
			if err != auth.ErrTokenAlreadyRevoked {
				// Transient DB error — don't mask as auth failure
				logger.Log.Error().Err(err).Str("request_id", reqID).Msg("Refresh token rotation failed")
				response.Error(w, "Internal error", http.StatusInternalServerError)
				return
			}
			if h.AllowStaleRefreshChain {
				continue
			}
			// Refresh lastDoc once so a concurrent session_replaced still reports the right reason.
			if refreshed, lerr := store.LookupRefreshTokenByHash(r.Context(), payload.RefreshToken); lerr == nil && refreshed != nil {
				lastDoc = refreshed
			}
			break
		}

		// Attempt 2: Token is revoked — follow the superseded_by chain (only when gated)
		if h.AllowStaleRefreshChain && tokenDoc.SupersededBy != nil && !ids.IsZero(*tokenDoc.SupersededBy) {
			liveToken, err := store.FindLiveInChain(r.Context(), tokenDoc)
			if err != nil {
				if err == auth.ErrBrokenChain || err == auth.ErrCycleDetected {
					logger.Log.Error().Err(err).Str("token_id", tokenDoc.ID).Str("request_id", reqID).Msg("Token chain corrupted")
					response.Error(w, "Internal error", http.StatusInternalServerError)
					return
				}
				if err != auth.ErrNoLiveToken {
					logger.Log.Error().Err(err).Str("token_id", tokenDoc.ID).Str("request_id", reqID).Msg("FindLiveInChain failed")
					response.Error(w, "Internal error", http.StatusInternalServerError)
					return
				}
				// ErrNoLiveToken — legitimate end of chain, fall through to 401
				break
			}

			// Found live token deeper in the chain — rotate it to issue a new string
			newRT, newTokenStr, err := store.RotateById(r.Context(), liveToken, payload.DeviceID, payload.DeviceName)
			if err == nil {
				h.respondRefreshSuccess(w, r, store, newRT, newTokenStr, payload.FCMToken)
				return
			}
			if err != auth.ErrTokenAlreadyRevoked {
				logger.Log.Error().Err(err).Str("request_id", reqID).Msg("Chain rotation failed")
				response.Error(w, "Internal error", http.StatusInternalServerError)
				return
			}
			// Race rotating the live chain head — retry with fresh DB state instead of 401.
			continue
		}

		break
	}

	// 401 with a machine-readable reason so clients can tell "logged in
	// elsewhere" apart from a generic expired session.
	if lastDoc != nil && lastDoc.Revoked && lastDoc.RevokedReason == "session_replaced" {
		response.ErrorWithReason(w, "You have been logged in on another device", "session_replaced", http.StatusUnauthorized)
		return
	}
	response.Error(w, "Invalid or expired refresh token", http.StatusUnauthorized)
}

func (h *AuthHandler) respondRefreshSuccess(w http.ResponseWriter, r *http.Request, store refreshTokenStore, newRT *auth.RefreshToken, newTokenStr, fcmToken string) {
	_ = store.SetSessionFCMToken(r.Context(), newRT.UserID, newRT.SessionID, fcmToken)
	if fcmToken != "" {
		if newRT.Role == "user" {
			_ = store.UpdateUserFCM(r.Context(), newRT.UserID, fcmToken)
		} else if newRT.Role == "driver" {
			_ = store.UpdateDriverFCM(r.Context(), newRT.UserID, fcmToken)
		}
	}
	newAccessToken, err := h.generateAccessTokenForRole(r.Context(), newRT)
	if err != nil {
		response.Error(w, "Failed to generate token", http.StatusInternalServerError)
		return
	}
	response.Success(w, http.StatusOK, map[string]string{
		"access_token":  newAccessToken,
		"refresh_token": newTokenStr,
		"session_id":    newRT.SessionID,
	})
}

// V4: Logout endpoint
func (h *AuthHandler) HandleLogout(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(middleware.UserIDKey).(string)
	role, _ := r.Context().Value(middleware.UserRoleKey).(string)
	reqID := requestid.FromContext(r.Context())

	// Revoke all refresh tokens for this user
	if _, err := h.AuthStore.RevokeAllUserRefreshTokens(r.Context(), userID, "logout"); err != nil {
		logger.Log.Error().Err(err).Str("user_id", userID).Str("request_id", reqID).Msg("Failed to revoke all refresh tokens on logout")
	}

	// Clear stored JWT (PG: ids are UUID strings; Clear*JWT now takes string)
	if ids.IsValid(userID) {
		switch role {
		case "user":
			_ = h.AuthStore.ClearUserJWT(r.Context(), userID)
		case "driver":
			_ = h.AuthStore.ClearDriverJWT(r.Context(), userID)
		case "unvrf_driver":
			_ = h.AuthStore.ClearUnverifiedDriverJWT(r.Context(), userID)
		case "attendant":
			_ = h.AuthStore.ClearAmbulanceAttendantJWT(r.Context(), userID)
		case "hospital_md":
			_ = h.AuthStore.ClearHospitalMDJWT(r.Context(), userID)
		case "hospital_receptionist":
			_ = h.AuthStore.ClearHospitalReceptionistJWT(r.Context(), userID)
		}
	}

	// Publish for audit trail (logout was previously invisible in audit_log)
	h.EventBus.PublishEvent(eventbus.ChannelAuthLoggedOut, eventbus.AuthLoggedOutPayload{
		UserID: userID, Role: role, RequestID: reqID,
	})

	response.Success(w, http.StatusOK, map[string]string{"detail": "Logged out"})
}

// V18: List active sessions
func (h *AuthHandler) HandleListSessions(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(middleware.UserIDKey).(string)
	sessions, err := h.AuthStore.ListUserSessions(r.Context(), userID)
	if err != nil {
		response.Error(w, "Internal error", http.StatusInternalServerError)
		return
	}
	response.Success(w, http.StatusOK, map[string]interface{}{"sessions": sessions})
}

// V18: Revoke a specific session
func (h *AuthHandler) HandleRevokeSession(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(middleware.UserIDKey).(string)
	var payload struct {
		DeviceID string `json:"device_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.DeviceID == "" {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}
	_ = h.AuthStore.RevokeSessionByDeviceID(r.Context(), userID, payload.DeviceID, "manual_revoke")
	response.Success(w, http.StatusOK, map[string]string{"detail": "Session revoked"})
}

func (h *AuthHandler) generateAccessTokenForRole(ctx context.Context, rt *auth.RefreshToken) (string, error) {
	if rt.Role == "hospital_md" {
		if md, _ := h.AuthStore.FindHospitalMDByID(ctx, rt.UserID); md != nil && md.HospitalID != nil && *md.HospitalID != "" {
			return auth.GenerateHospitalAccessToken(rt.UserID, rt.Role, *md.HospitalID, h.JWTSecret)
		}
	} else if rt.Role == "hospital_receptionist" {
		if rec, _ := h.AuthStore.FindHospitalReceptionistByID(ctx, rt.UserID); rec != nil && rec.HospitalID != "" {
			return auth.GenerateHospitalAccessToken(rt.UserID, rt.Role, rec.HospitalID, h.JWTSecret)
		}
	}
	return auth.GenerateAccessToken(rt.UserID, rt.Role, h.JWTSecret)
}
