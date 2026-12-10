package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"ambigo-backend/api/middleware"
	"ambigo-backend/api/response"
	"ambigo-backend/internal/admin"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/ids"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/payment"
	"ambigo-backend/internal/requestid"
	"ambigo-backend/internal/ride"
	"ambigo-backend/internal/storage"
	"golang.org/x/crypto/bcrypt"
)

// AccountDeleteHandler implements self-service permanent account deletion across
// all mobile roles (`user`, `driver`, `unvrf_driver`, `attendant`, `hospital_md`, `admin`)
// to satisfy Apple App Store Guideline 5.1.1(v).
type CallAnonymizer interface {
	AnonymizeAccount(ctx context.Context, role, accountID string) error
}

type AccountDeleteHandler struct {
	AuthStore     *auth.Store
	AdminStore    *admin.Store
	HospitalStore *admin.HospitalStore
	RideStore     *ride.Store
	PaymentStore  *payment.Store
	WalletStore   *payment.WalletStore
	LocStore      *location.MemoryStore
	StorageSvc    *storage.StorageService
	EventBus      *eventbus.InMemoryBus
	CallStore     CallAnonymizer
}

func NewAccountDeleteHandler(
	authStore *auth.Store,
	adminStore *admin.Store,
	hospitalStore *admin.HospitalStore,
	rideStore *ride.Store,
	paymentStore *payment.Store,
	walletStore *payment.WalletStore,
	locStore *location.MemoryStore,
	storageSvc *storage.StorageService,
	eventBus *eventbus.InMemoryBus,
) *AccountDeleteHandler {
	return &AccountDeleteHandler{
		AuthStore:     authStore,
		AdminStore:    adminStore,
		HospitalStore: hospitalStore,
		RideStore:     rideStore,
		PaymentStore:  paymentStore,
		WalletStore:   walletStore,
		LocStore:      locStore,
		StorageSvc:    storageSvc,
		EventBus:      eventBus,
	}
}

type DeleteAccountPreflight struct {
	CanDelete        bool    `json:"can_delete"`
	BlockerType      string  `json:"blocker_type,omitempty"`
	Reason           string  `json:"reason,omitempty"`
	RequiresPassword bool    `json:"requires_password"`
	WalletBalance    float64 `json:"wallet_balance,omitempty"`
	IsSoleMD         bool    `json:"is_sole_md,omitempty"`
	HospitalName     string  `json:"hospital_name,omitempty"`
	StaffCount       int     `json:"staff_count,omitempty"`
}

type deleteAccountRequest struct {
	Confirmation          string `json:"confirmation"`
	Password              string `json:"password,omitempty"`
	ConfirmHospitalClosure bool   `json:"confirm_hospital_closure,omitempty"`
}

// HandleDeleteAccountPreflight checks eligibility, blockers, and confirmation metadata
// before the user confirms permanent account deletion in-app.
func (h *AccountDeleteHandler) HandleDeleteAccountPreflight(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(middleware.UserIDKey).(string)
	role, _ := r.Context().Value(middleware.UserRoleKey).(string)

	res, statusCode, errMsg := h.evaluateEligibility(r.Context(), userID, role)
	if errMsg != "" {
		response.Error(w, errMsg, statusCode)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// HandleDeleteAccount validates confirmation + password (if applicable), re-checks
// eligibility guards, permanently removes account data + GCS KYC files, revokes sessions,
// and evicts active sockets.
func (h *AccountDeleteHandler) HandleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	userID, _ := r.Context().Value(middleware.UserIDKey).(string)
	role, _ := r.Context().Value(middleware.UserRoleKey).(string)
	reqID := requestid.FromContext(r.Context())

	var req deleteAccountRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.Error(w, "Invalid payload", http.StatusBadRequest)
		return
	}

	if strings.ToUpper(strings.TrimSpace(req.Confirmation)) != "DELETE" {
		response.Error(w, "Please type DELETE to confirm permanent account deletion", http.StatusBadRequest)
		return
	}

	preflight, statusCode, errMsg := h.evaluateEligibility(r.Context(), userID, role)
	if errMsg != "" {
		response.Error(w, errMsg, statusCode)
		return
	}
	if !preflight.CanDelete {
		response.ErrorWithReason(w, preflight.Reason, preflight.BlockerType, http.StatusConflict)
		return
	}

	switch role {
	case "user":
		user, err := h.AuthStore.FindUserByID(r.Context(), userID)
		if err != nil || user == nil {
			response.Error(w, "User not found", http.StatusNotFound)
			return
		}
		if err := h.AuthStore.DeleteUserPermanently(r.Context(), userID, user.Mobile); err != nil {
			logger.Log.Error().Err(err).Str("user_id", userID).Str("request_id", reqID).Msg("Failed to delete user account")
			response.Error(w, "Failed to delete account", http.StatusInternalServerError)
			return
		}

	case "driver":
		driver, err := h.AuthStore.FindDriverByID(r.Context(), userID)
		if err != nil || driver == nil {
			response.Error(w, "Driver not found", http.StatusNotFound)
			return
		}
		if err := h.AuthStore.DeleteDriverPermanently(r.Context(), userID, driver.Mobile); err != nil {
			logger.Log.Error().Err(err).Str("driver_id", userID).Str("request_id", reqID).Msg("Failed to delete driver account")
			response.Error(w, "Failed to delete account", http.StatusInternalServerError)
			return
		}
		if h.LocStore != nil {
			_ = h.LocStore.RemoveDriver(userID)
		}
		if h.StorageSvc != nil {
			if gcsErr := h.StorageSvc.DeletePrefix(r.Context(), "drivers/"+userID+"/"); gcsErr != nil {
				logger.Log.Warn().Err(gcsErr).Str("driver_id", userID).Str("request_id", reqID).Msg("Failed to remove GCS folder after driver deletion")
			}
		}

	case "unvrf_driver":
		unvrf, err := h.AuthStore.FindUnverifiedDriverByID(r.Context(), userID)
		if err != nil || unvrf == nil {
			response.Error(w, "Driver application not found", http.StatusNotFound)
			return
		}
		if err := h.AuthStore.DeleteUnverifiedDriverPermanently(r.Context(), userID, unvrf.Mobile); err != nil {
			logger.Log.Error().Err(err).Str("driver_id", userID).Str("request_id", reqID).Msg("Failed to delete unverified driver account")
			response.Error(w, "Failed to delete account", http.StatusInternalServerError)
			return
		}
		if h.StorageSvc != nil {
			if gcsErr := h.StorageSvc.DeletePrefix(r.Context(), "drivers/"+userID+"/"); gcsErr != nil {
				logger.Log.Warn().Err(gcsErr).Str("driver_id", userID).Str("request_id", reqID).Msg("Failed to remove GCS folder after unverified driver deletion")
			}
		}

	case "attendant":
		att, err := h.AuthStore.FindAmbulanceAttendantByID(r.Context(), userID)
		if err != nil || att == nil {
			response.Error(w, "Paramedic account not found", http.StatusNotFound)
			return
		}
		if err := h.AuthStore.DeleteAttendantPermanently(r.Context(), userID, att.Mobile); err != nil {
			logger.Log.Error().Err(err).Str("attendant_id", userID).Str("request_id", reqID).Msg("Failed to delete attendant account")
			response.Error(w, "Failed to delete account", http.StatusInternalServerError)
			return
		}

	case "hospital_md":
		md, err := h.AuthStore.FindHospitalMDByID(r.Context(), userID)
		if err != nil || md == nil {
			response.Error(w, "Hospital MD account not found", http.StatusNotFound)
			return
		}
		if md.PasswordHash != nil && *md.PasswordHash != "" {
			if strings.TrimSpace(req.Password) == "" || bcrypt.CompareHashAndPassword([]byte(*md.PasswordHash), []byte(req.Password)) != nil {
				response.Error(w, "Invalid password", http.StatusUnauthorized)
				return
			}
		}
		closeHospital := false
		var staffIDs []string
		if preflight.IsSoleMD {
			if preflight.StaffCount > 0 && !req.ConfirmHospitalClosure {
				response.ErrorWithReason(
					w,
					fmt.Sprintf("You are the only Managing Director for %s. Confirm closing the hospital portal and removing %d staff account(s).", preflight.HospitalName, preflight.StaffCount),
					"sole_md_hospital_closure",
					http.StatusConflict,
				)
				return
			}
			closeHospital = true
			if md.HospitalID != nil && ids.IsValid(*md.HospitalID) {
				receps, _ := h.AuthStore.ListReceptionistsByHospital(r.Context(), *md.HospitalID)
				for _, rc := range receps {
					staffIDs = append(staffIDs, rc.ID)
				}
			}
		}
		if err := h.AuthStore.DeleteHospitalMDPermanently(r.Context(), md, closeHospital, staffIDs); err != nil {
			logger.Log.Error().Err(err).Str("md_id", userID).Str("request_id", reqID).Msg("Failed to delete hospital MD account")
			response.Error(w, "Failed to delete account", http.StatusInternalServerError)
			return
		}
		for _, sid := range staffIDs {
			middleware.RevokeUserTokens(sid)
		}

	case "admin":
		adm, err := h.AdminStore.FindAdminByID(r.Context(), userID)
		if err != nil || adm == nil {
			response.Error(w, "Admin account not found", http.StatusNotFound)
			return
		}
		if adm.HashedPassword != "" {
			if strings.TrimSpace(req.Password) == "" || bcrypt.CompareHashAndPassword([]byte(adm.HashedPassword), []byte(req.Password)) != nil {
				response.Error(w, "Invalid password", http.StatusUnauthorized)
				return
			}
		}
		if err := h.AuthStore.DeleteAdminPermanently(r.Context(), userID, adm.Mobile); err != nil {
			logger.Log.Error().Err(err).Str("admin_id", userID).Str("request_id", reqID).Msg("Failed to delete admin account")
			response.Error(w, "Failed to delete account", http.StatusInternalServerError)
			return
		}

	default:
		response.Error(w, "Account deletion is not supported for this role", http.StatusBadRequest)
		return
	}

	// Immediately invalidate in-flight JWTs & active Centrifuge WebSocket connections.
	middleware.RevokeUserTokens(userID)
	if h.CallStore != nil {
		if cErr := h.CallStore.AnonymizeAccount(r.Context(), role, userID); cErr != nil {
			logger.Log.Warn().Err(cErr).Str("user_id", userID).Str("request_id", reqID).Msg("Failed to anonymize call sessions after account deletion")
		}
	}
	if h.EventBus != nil {
		h.EventBus.PublishEvent(eventbus.ChannelAuthLoggedOut, eventbus.AuthLoggedOutPayload{
			UserID: userID, Role: role, RequestID: reqID,
		})
		h.EventBus.PublishEvent(eventbus.ChannelAuthAccountDeleted, eventbus.AuthAccountDeletedPayload{
			UserID: userID, Role: role, RequestID: reqID,
		})
	}

	response.Success(w, http.StatusOK, map[string]string{"detail": "Account deleted permanently"})
}

func (h *AccountDeleteHandler) evaluateEligibility(ctx context.Context, userID, role string) (*DeleteAccountPreflight, int, string) {
	if !ids.IsValid(userID) {
		return nil, http.StatusUnauthorized, "Invalid user ID"
	}

	out := &DeleteAccountPreflight{CanDelete: true}

	switch role {
	case "user":
		u, err := h.AuthStore.FindUserByID(ctx, userID)
		if err != nil || u == nil {
			return nil, http.StatusNotFound, "User not found"
		}
		if h.RideStore != nil {
			if cur, err := h.RideStore.GetCurrentRide(ctx, userID, "user"); err == nil && cur != nil {
				out.CanDelete = false
				out.BlockerType = "active_ride"
				out.Reason = "You have an active ride in progress. Please complete or cancel your ride before deleting your account."
				return out, http.StatusOK, ""
			}
		}
		if h.PaymentStore != nil {
			if pmt, err := h.PaymentStore.FindPendingPaymentByUserID(ctx, userID); err == nil && pmt != nil {
				out.CanDelete = false
				out.BlockerType = "pending_payment"
				out.Reason = "You have an unpaid ride balance. Please complete your pending payment before deleting your account."
				return out, http.StatusOK, ""
			}
		}
		return out, http.StatusOK, ""

	case "driver":
		drv, err := h.AuthStore.FindDriverByID(ctx, userID)
		if err != nil || drv == nil {
			return nil, http.StatusNotFound, "Driver not found"
		}
		out.WalletBalance = drv.WalletBalance
		if h.RideStore != nil {
			if cur, err := h.RideStore.GetCurrentRide(ctx, userID, "driver"); err == nil && cur != nil {
				out.CanDelete = false
				out.BlockerType = "active_ride"
				out.Reason = "You have an ongoing ride. Please complete your active ride before deleting your account."
				return out, http.StatusOK, ""
			}
		}
		if h.PaymentStore != nil {
			if pmt, err := h.PaymentStore.FindPendingPaymentByPartnerID(ctx, userID); err == nil && pmt != nil {
				out.CanDelete = false
				out.BlockerType = "pending_payment"
				out.Reason = "You have an unsettled ride payment. Please clear it before deleting your account."
				return out, http.StatusOK, ""
			}
		}
		if h.WalletStore != nil {
			if pendingW, err := h.WalletStore.HasPendingWithdrawal(ctx, userID); err == nil && pendingW {
				out.CanDelete = false
				out.BlockerType = "pending_withdrawal"
				out.Reason = "A wallet withdrawal is currently pending. Please wait for it to settle before deleting your account."
				return out, http.StatusOK, ""
			}
		}
		if drv.WalletBalance < 0 {
			out.CanDelete = false
			out.BlockerType = "negative_wallet"
			out.Reason = fmt.Sprintf("Your wallet balance is negative (₹%.2f owed). Please settle your negative balance before deleting your account.", -drv.WalletBalance)
			return out, http.StatusOK, ""
		}
		return out, http.StatusOK, ""

	case "unvrf_driver":
		unvrf, err := h.AuthStore.FindUnverifiedDriverByID(ctx, userID)
		if err != nil || unvrf == nil {
			return nil, http.StatusNotFound, "Driver application not found"
		}
		return out, http.StatusOK, ""

	case "attendant":
		att, err := h.AuthStore.FindAmbulanceAttendantByID(ctx, userID)
		if err != nil || att == nil {
			return nil, http.StatusNotFound, "Paramedic account not found"
		}
		return out, http.StatusOK, ""

	case "hospital_md":
		md, err := h.AuthStore.FindHospitalMDByID(ctx, userID)
		if err != nil || md == nil {
			return nil, http.StatusNotFound, "Hospital MD account not found"
		}
		out.RequiresPassword = md.PasswordHash != nil && *md.PasswordHash != ""
		if md.HospitalID != nil && ids.IsValid(*md.HospitalID) {
			if cnt, err := h.AuthStore.CountActiveHospitalRides(ctx, *md.HospitalID); err == nil && cnt > 0 {
				out.CanDelete = false
				out.BlockerType = "active_ride"
				out.Reason = "Your hospital currently has active ambulance rides. Please wait until they finish before deleting your account."
				return out, http.StatusOK, ""
			}
			mds, err := h.AuthStore.ListHospitalMDsByHospitalID(ctx, *md.HospitalID)
			if err == nil && len(mds) <= 1 {
				out.IsSoleMD = true
				if h.HospitalStore != nil {
					if hosp, herr := h.HospitalStore.FindByID(ctx, *md.HospitalID); herr == nil && hosp != nil {
						out.HospitalName = hosp.Name["en_US"]
					}
				}
				if receps, rerr := h.AuthStore.ListReceptionistsByHospital(ctx, *md.HospitalID); rerr == nil {
					out.StaffCount = len(receps)
				}
			}
		}
		return out, http.StatusOK, ""

	case "admin":
		adm, err := h.AdminStore.FindAdminByID(ctx, userID)
		if err != nil || adm == nil {
			return nil, http.StatusNotFound, "Admin account not found"
		}
		out.RequiresPassword = adm.HashedPassword != ""
		if adm.Role == "super_admin" && adm.Active {
			count, err := h.AdminStore.CountActiveSuperAdmins(ctx)
			if err != nil || count <= 1 {
				out.CanDelete = false
				out.BlockerType = "last_super_admin"
				out.Reason = "Cannot delete the only active super admin account. Assign another super admin first."
				return out, http.StatusOK, ""
			}
		}
		return out, http.StatusOK, ""

	default:
		return nil, http.StatusBadRequest, "Account deletion is not supported for this role"
	}
}
