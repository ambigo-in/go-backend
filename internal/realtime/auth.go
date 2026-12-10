package realtime

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"ambigo-backend/api/response"
	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/ride"

	"github.com/centrifugal/centrifuge"
)

type httpMetaContextKey struct{}

type httpConnectMeta struct {
	SessionID string
	Token     string
}

type connectData struct {
	SessionID string `json:"session_id"`
}

// clientInfo is serialized into centrifuge.Credentials.Info so every downstream
// callback (OnRefresh, OnSubscribe, OnRPC, OnDisconnect) has verified identity.
type clientInfo struct {
	ID         string `json:"id"`
	Role       string `json:"role"`
	AdminRole  string `json:"admin_role,omitempty"`
	HospitalID string `json:"hospital_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
}

// RideAccessChecker provides read access to ride ownership for channel ACLs.
type RideAccessChecker interface {
	GetRideByID(ctx context.Context, rideID string) (*ride.Ride, error)
}

// AttendantLookup resolves an attendant's assigned driver for ride subscription ACLs.
type AttendantLookup interface {
	FindAmbulanceAttendantByID(ctx context.Context, id string) (*auth.AmbulanceAttendant, error)
}

// WebsocketMiddleware validates the client API key before upgrading the Centrifuge
// WebSocket connection and passes optional query parameters into request context.
func WebsocketMiddleware(expectedAPIKey string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if expectedAPIKey != "" {
			key := r.Header.Get("X-API-Key")
			if key == "" {
				key = r.URL.Query().Get("api_key")
			}
			if subtle.ConstantTimeCompare([]byte(key), []byte(expectedAPIKey)) != 1 {
				response.Error(w, "Invalid or missing API key", http.StatusUnauthorized)
				return
			}
		}

		meta := httpConnectMeta{
			SessionID: r.URL.Query().Get("session_id"),
			Token:     r.URL.Query().Get("token"),
		}
		ctx := context.WithValue(r.Context(), httpMetaContextKey{}, meta)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func extractHTTPMeta(ctx context.Context) httpConnectMeta {
	if ctx == nil {
		return httpConnectMeta{}
	}
	if meta, ok := ctx.Value(httpMetaContextKey{}).(httpConnectMeta); ok {
		return meta
	}
	return httpConnectMeta{}
}

func extractSessionID(e centrifuge.ConnectEvent, meta httpConnectMeta) string {
	if len(e.Data) > 0 {
		var payload connectData
		if err := json.Unmarshal(e.Data, &payload); err == nil && payload.SessionID != "" {
			return payload.SessionID
		}
	}
	return meta.SessionID
}

func parseClientInfo(raw []byte) (clientInfo, error) {
	var info clientInfo
	if len(raw) == 0 {
		return info, errors.New("empty client info")
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return info, err
	}
	return info, nil
}

func isDriverRole(role string) bool {
	return role == "driver" || role == "unvrf_driver"
}

func isSingleSessionRole(role string) bool {
	return role == "driver" || role == "unvrf_driver" || role == "user" || role == "attendant"
}

func isHospitalRole(role string) bool {
	return role == "hospital_md" || role == "hospital_receptionist" || role == "hospital_staff"
}

func authorizeChannel(
	ctx context.Context,
	info clientInfo,
	channel string,
	rideStore RideAccessChecker,
	attendantLookup AttendantLookup,
) error {
	switch {
	case strings.HasPrefix(channel, "driver:"):
		targetID := strings.TrimPrefix(channel, "driver:")
		if targetID == "" {
			return centrifuge.ErrorPermissionDenied
		}
		if info.Role == "admin" {
			return nil
		}
		if isDriverRole(info.Role) && info.ID == targetID {
			return nil
		}
		return centrifuge.ErrorPermissionDenied

	case strings.HasPrefix(channel, "user:"):
		targetID := strings.TrimPrefix(channel, "user:")
		if targetID == "" {
			return centrifuge.ErrorPermissionDenied
		}
		if info.Role == "admin" {
			return nil
		}
		if (info.Role == "user" || info.Role == "attendant") && info.ID == targetID {
			return nil
		}
		return centrifuge.ErrorPermissionDenied

	case strings.HasPrefix(channel, "ride:"):
		rideID := strings.TrimPrefix(channel, "ride:")
		if rideID == "" {
			return centrifuge.ErrorPermissionDenied
		}
		if info.Role == "admin" {
			return nil
		}
		if rideStore == nil {
			return centrifuge.ErrorPermissionDenied
		}
		r, err := rideStore.GetRideByID(ctx, rideID)
		if err != nil || r == nil {
			return centrifuge.ErrorPermissionDenied
		}
		if isHospitalRole(info.Role) && info.HospitalID != "" && r.HospitalID != nil && *r.HospitalID == info.HospitalID {
			return nil
		}
		if info.Role == "user" && r.UserID == info.ID {
			return nil
		}
		if isDriverRole(info.Role) && r.DriverID != nil && *r.DriverID == info.ID {
			return nil
		}
		if info.Role == "attendant" {
			if r.UserID == info.ID {
				return nil
			}
			if attendantLookup != nil && r.DriverID != nil {
				att, attErr := attendantLookup.FindAmbulanceAttendantByID(ctx, info.ID)
				if attErr == nil && att != nil && att.Active && att.AssignedDriverID != nil && *att.AssignedDriverID == *r.DriverID {
					return nil
				}
			}
		}
		return centrifuge.ErrorPermissionDenied

	case channel == "admin:activity" || channel == "admin:fleet" || channel == "admin:safety" || channel == "admin:approvals":
		if info.Role == "admin" {
			return nil
		}
		return centrifuge.ErrorPermissionDenied

	case strings.HasPrefix(channel, "hospital:"):
		targetHospitalID := strings.TrimPrefix(channel, "hospital:")
		if targetHospitalID == "" {
			return centrifuge.ErrorPermissionDenied
		}
		if info.Role == "admin" {
			return nil
		}
		if (info.Role == "hospital_md" || info.Role == "hospital_receptionist" || info.Role == "hospital_staff") &&
			info.HospitalID == targetHospitalID {
			return nil
		}
		return centrifuge.ErrorPermissionDenied

	default:
		return centrifuge.ErrorPermissionDenied
	}
}
