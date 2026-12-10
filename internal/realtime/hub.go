package realtime

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"ambigo-backend/internal/auth"
	"ambigo-backend/internal/eventbus"
	"ambigo-backend/internal/location"
	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/websocket"

	"github.com/centrifugal/centrifuge"
	"github.com/golang-jwt/jwt/v5"
)

const (
	// DisconnectCodeSessionReplaced is a terminal custom Centrifuge disconnect code
	// (4500-4999) telling the client NOT to reconnect because another device took
	// over the session or the user logged out.
	DisconnectCodeSessionReplaced uint32 = 4503

	defaultHistorySize     = 50
	driverUserHistoryTTL   = 45 * time.Second
	rideHistoryTTL         = 60 * time.Second
	adminHistorySize       = 100
	adminHistoryTTL        = 30 * time.Second
)

// HubConfig wires dependencies into the embedded Centrifuge Hub.
type HubConfig struct {
	JWTSecret       string
	JWTOpts         []jwt.ParserOption
	ExpectedAPIKey  string
	IsTokenRevoked  func(userID string, issuedAt time.Time) bool
	RideStore       RideAccessChecker
	AttendantLookup AttendantLookup
	LocStore        *location.MemoryStore
	WSManager       *websocket.Manager
	DeclineHandler  websocket.DeclineHandler

	// Optional overrides for unit testing without full WSManager/Dispatcher.
	ProcessLocationFn func(driverID, role, sessionID string, lat, lng float64)
	TouchDriverFn     func(driverID string) bool
	DeclineFn         func(ctx context.Context, rideID, driverID string)
	CallHandler       CallRPCHandler
}

// CallRPCHandler processes call-signaling RPCs arriving over Centrifuge.
type CallRPCHandler interface {
	HandleCallRingingRPC(ctx context.Context, callID, actorRole, actorID, hospitalID string) error
	HandleCallDeclineRPC(ctx context.Context, callID, actorRole, actorID, hospitalID, reason string) error
	HandleCallEndRPC(ctx context.Context, callID, actorRole, actorID, hospitalID string) error
}

type clientEntry struct {
	ClientID  string
	UserID    string
	Role      string
	SessionID string
}

// Hub embeds a Centrifuge node for mobile clients (driver-app, user-app, attendant)
// while sharing Ambigo's H3 LocationStore, Dispatcher decline pipeline, and auth sessions.
type Hub struct {
	node           *centrifuge.Node
	cfg            HubConfig
	metrics        HubMetrics
	wsHandler      http.Handler
	mu             sync.RWMutex
	entityClients  map[string]map[string]clientEntry // "role:id" -> clientID -> entry
	currentSession map[string]string                 // "role:id" -> authoritative session_id
}

// NewHub initializes and runs a Centrifuge node configured for Ambigo's channels,
// client-side JWT refresh, stream recovery, and same-session deduplication.
func NewHub(cfg HubConfig) (*Hub, error) {
	if cfg.ProcessLocationFn == nil && cfg.WSManager != nil {
		cfg.ProcessLocationFn = cfg.WSManager.ProcessDriverLocation
	}
	if cfg.TouchDriverFn == nil && cfg.LocStore != nil {
		cfg.TouchDriverFn = cfg.LocStore.TouchDriver
	}
	if cfg.DeclineFn == nil && cfg.DeclineHandler != nil {
		cfg.DeclineFn = cfg.DeclineHandler.HandleDriverDecline
	}

	node, err := centrifuge.New(centrifuge.Config{
		LogLevel: centrifuge.LogLevelNone,
	})
	if err != nil {
		return nil, err
	}

	h := &Hub{
		node:           node,
		cfg:            cfg,
		entityClients:  make(map[string]map[string]clientEntry),
		currentSession: make(map[string]string),
	}

	h.registerHandlers()

	if err := node.Run(); err != nil {
		return nil, err
	}

	rawWSHandler := centrifuge.NewWebsocketHandler(node, centrifuge.WebsocketConfig{
		CheckOrigin: func(r *http.Request) bool { return true },
	})
	h.wsHandler = WebsocketMiddleware(cfg.ExpectedAPIKey, rawWSHandler)

	return h, nil
}

// WebsocketHandler returns the HTTP handler for GET /connection/websocket.
func (h *Hub) WebsocketHandler() http.Handler {
	return h.wsHandler
}

// Node exposes the underlying centrifuge.Node (primarily for tests).
func (h *Hub) Node() *centrifuge.Node {
	return h.node
}

// Metrics returns the hub's telemetry counters.
func (h *Hub) Metrics() *HubMetrics {
	return &h.metrics
}

// Shutdown gracefully closes the embedded Centrifuge node.
func (h *Hub) Shutdown(ctx context.Context) error {
	if h.node == nil {
		return nil
	}
	return h.node.Shutdown(ctx)
}

// SeedCurrentSessions populates authoritative session IDs on startup before clients connect.
func (h *Hub) SeedCurrentSessions(sessions map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, sessionID := range sessions {
		if sessionID != "" {
			h.currentSession[key] = sessionID
		}
	}
}

// SetCurrentSession records the latest active session for (role, id) and returns any
// currently connected client entries whose SessionID does not match the new session.
func (h *Hub) SetCurrentSession(role, id, sessionID string) {
	key := entityKey(role, id)

	var toKick []clientEntry
	h.mu.Lock()
	if sessionID == "" {
		delete(h.currentSession, key)
	} else {
		h.currentSession[key] = sessionID
	}
	for _, entry := range h.entityClients[key] {
		if sessionID == "" || (entry.SessionID != "" && entry.SessionID != sessionID) {
			toKick = append(toKick, entry)
		}
	}
	h.mu.Unlock()

	reason := "session_replaced"
	if sessionID == "" {
		reason = "logged_out"
	}
	for _, entry := range toKick {
		h.metrics.SessionReplacedKicks.Add(1)
		_ = h.node.Disconnect(
			entry.UserID,
			centrifuge.WithDisconnectClient(entry.ClientID),
			centrifuge.WithCustomDisconnect(centrifuge.Disconnect{
				Code:   DisconnectCodeSessionReplaced,
				Reason: reason,
			}),
		)
	}
}

func entityKey(role, id string) string {
	return role + ":" + id
}

func (h *Hub) isSessionSuperseded(role, id, sessionID string) bool {
	if !isSingleSessionRole(role) || sessionID == "" {
		return false
	}
	h.mu.RLock()
	cur, ok := h.currentSession[entityKey(role, id)]
	h.mu.RUnlock()
	return ok && cur != "" && cur != sessionID
}

func (h *Hub) registerHandlers() {
	h.node.OnConnecting(func(ctx context.Context, e centrifuge.ConnectEvent) (centrifuge.ConnectReply, error) {
		meta := extractHTTPMeta(ctx)
		tokenStr := strings.TrimSpace(e.Token)
		if tokenStr == "" {
			tokenStr = strings.TrimSpace(meta.Token)
		}
		if tokenStr == "" {
			return centrifuge.ConnectReply{}, centrifuge.DisconnectInvalidToken
		}

		claims, err := auth.ValidateToken(tokenStr, h.cfg.JWTSecret, h.cfg.JWTOpts...)
		if err != nil {
			if errors.Is(err, jwt.ErrTokenExpired) {
				return centrifuge.ConnectReply{}, centrifuge.DisconnectExpired
			}
			return centrifuge.ConnectReply{}, centrifuge.DisconnectInvalidToken
		}

		var issuedAt time.Time
		if claims.IssuedAt != nil {
			issuedAt = claims.IssuedAt.Time
		}
		if h.cfg.IsTokenRevoked != nil && h.cfg.IsTokenRevoked(claims.ID, issuedAt) {
			return centrifuge.ConnectReply{}, centrifuge.DisconnectInvalidToken
		}

		sessionID := extractSessionID(e, meta)
		if h.isSessionSuperseded(claims.Role, claims.ID, sessionID) {
			return centrifuge.ConnectReply{}, centrifuge.Disconnect{
				Code:   DisconnectCodeSessionReplaced,
				Reason: "session_replaced",
			}
		}

		infoBytes, err := json.Marshal(clientInfo{
			ID:         claims.ID,
			Role:       claims.Role,
			AdminRole:  claims.AdminRole,
			HospitalID: claims.HospitalID,
			SessionID:  sessionID,
		})
		if err != nil {
			return centrifuge.ConnectReply{}, centrifuge.ErrorInternal
		}

		var expireAt int64
		if claims.ExpiresAt != nil {
			expireAt = claims.ExpiresAt.Unix()
		}

		return centrifuge.ConnectReply{
			Credentials: &centrifuge.Credentials{
				UserID:   claims.ID,
				ExpireAt: expireAt,
				Info:     infoBytes,
			},
			ClientSideRefresh: true,
		}, nil
	})

	h.node.OnConnect(func(client *centrifuge.Client) {
		info, err := parseClientInfo(client.Info())
		if err != nil {
			client.Disconnect(centrifuge.DisconnectInvalidToken)
			return
		}

		key := entityKey(info.Role, info.ID)
		entry := clientEntry{
			ClientID:  client.ID(),
			UserID:    info.ID,
			Role:      info.Role,
			SessionID: info.SessionID,
		}

		// Guarantee strictly 1 active connection per (role, id, session_id).
		// Older sockets of the same session are evicted deterministically.
		var evictIDs []string
		h.mu.Lock()
		if h.entityClients[key] == nil {
			h.entityClients[key] = make(map[string]clientEntry)
		}
		for cid, existing := range h.entityClients[key] {
			if cid == client.ID() {
				continue
			}
			if info.Role == "admin" {
				if info.SessionID != "" && existing.SessionID == info.SessionID {
					evictIDs = append(evictIDs, cid)
				}
				continue
			}
			if info.SessionID == "" || existing.SessionID == info.SessionID || existing.SessionID == "" {
				evictIDs = append(evictIDs, cid)
			}
		}
		h.entityClients[key][client.ID()] = entry
		h.mu.Unlock()

		h.metrics.ConnectionsTotal.Add(1)
		h.metrics.ConnectedClients.Add(1)
		if isDriverRole(info.Role) {
			h.metrics.ActiveDrivers.Add(1)
		}

		for _, oldCID := range evictIDs {
			h.metrics.SessionEvictions.Add(1)
			_ = h.node.Disconnect(
				info.ID,
				centrifuge.WithDisconnectClient(oldCID),
				centrifuge.WithCustomDisconnect(centrifuge.DisconnectForceNoReconnect),
			)
		}

		client.OnRefresh(func(e centrifuge.RefreshEvent, cb centrifuge.RefreshCallback) {
			tokenStr := strings.TrimSpace(e.Token)
			if tokenStr == "" {
				cb(centrifuge.RefreshReply{Expired: true}, nil)
				return
			}
			claims, err := auth.ValidateToken(tokenStr, h.cfg.JWTSecret, h.cfg.JWTOpts...)
			if err != nil {
				if errors.Is(err, jwt.ErrTokenExpired) {
					cb(centrifuge.RefreshReply{Expired: true}, nil)
					return
				}
				cb(centrifuge.RefreshReply{}, centrifuge.DisconnectInvalidToken)
				return
			}
			if claims.ID != info.ID {
				cb(centrifuge.RefreshReply{}, centrifuge.DisconnectInvalidToken)
				return
			}
			var issuedAt time.Time
			if claims.IssuedAt != nil {
				issuedAt = claims.IssuedAt.Time
			}
			if h.cfg.IsTokenRevoked != nil && h.cfg.IsTokenRevoked(claims.ID, issuedAt) {
				cb(centrifuge.RefreshReply{}, centrifuge.DisconnectInvalidToken)
				return
			}
			if h.isSessionSuperseded(claims.Role, claims.ID, info.SessionID) {
				cb(centrifuge.RefreshReply{}, centrifuge.Disconnect{
					Code:   DisconnectCodeSessionReplaced,
					Reason: "session_replaced",
				})
				return
			}
			var expireAt int64
			if claims.ExpiresAt != nil {
				expireAt = claims.ExpiresAt.Unix()
			}
			cb(centrifuge.RefreshReply{
				ExpireAt: expireAt,
			}, nil)
		})

		client.OnSubscribe(func(e centrifuge.SubscribeEvent, cb centrifuge.SubscribeCallback) {
			if err := authorizeChannel(client.Context(), info, e.Channel, h.cfg.RideStore, h.cfg.AttendantLookup); err != nil {
				cb(centrifuge.SubscribeReply{}, err)
				return
			}
			cb(centrifuge.SubscribeReply{
				Options: centrifuge.SubscribeOptions{
					EnableRecovery:    true,
					EnablePositioning: true,
				},
			}, nil)
		})

		client.OnPublish(func(e centrifuge.PublishEvent, cb centrifuge.PublishCallback) {
			// Server-only publishing; clients mutate state via REST or RPCs.
			cb(centrifuge.PublishReply{}, centrifuge.ErrorPermissionDenied)
		})

		client.OnRPC(func(e centrifuge.RPCEvent, cb centrifuge.RPCCallback) {
			h.handleRPC(info, e, cb)
		})

		client.OnDisconnect(func(_ centrifuge.DisconnectEvent) {
			removed := false
			h.mu.Lock()
			if entries, ok := h.entityClients[key]; ok {
				if _, exists := entries[client.ID()]; exists {
					delete(entries, client.ID())
					removed = true
					if len(entries) == 0 {
						delete(h.entityClients, key)
					}
				}
			}
			h.mu.Unlock()

			if removed {
				h.metrics.DisconnectsTotal.Add(1)
				h.metrics.ConnectedClients.Add(-1)
				if isDriverRole(info.Role) {
					h.metrics.ActiveDrivers.Add(-1)
				}
			}
		})
	})
}

func (h *Hub) handleRPC(info clientInfo, e centrifuge.RPCEvent, cb centrifuge.RPCCallback) {
	switch e.Method {
	case "location_update":
		if !isDriverRole(info.Role) {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorPermissionDenied)
			return
		}
		var req struct {
			Lat float64 `json:"lat"`
			Lng float64 `json:"lng"`
		}
		if err := json.Unmarshal(e.Data, &req); err != nil || !validLatLng(req.Lat, req.Lng) {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorBadRequest)
			return
		}
		h.metrics.LocationRPCsTotal.Add(1)
		if h.cfg.ProcessLocationFn != nil {
			h.cfg.ProcessLocationFn(info.ID, info.Role, info.SessionID, req.Lat, req.Lng)
		}
		reply, _ := json.Marshal(map[string]any{"ok": true})
		cb(centrifuge.RPCReply{Data: reply}, nil)

	case "driver_heartbeat":
		if !isDriverRole(info.Role) {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorPermissionDenied)
			return
		}
		var req struct {
			Lat float64 `json:"lat"`
			Lng float64 `json:"lng"`
		}
		if len(e.Data) > 0 {
			_ = json.Unmarshal(e.Data, &req)
		}
		h.metrics.HeartbeatRPCsTotal.Add(1)
		present := true
		if h.cfg.TouchDriverFn != nil {
			present = h.cfg.TouchDriverFn(info.ID)
		}
		if validLatLng(req.Lat, req.Lng) && (req.Lat != 0 || req.Lng != 0) && h.cfg.ProcessLocationFn != nil {
			h.cfg.ProcessLocationFn(info.ID, info.Role, info.SessionID, req.Lat, req.Lng)
		}
		reply, _ := json.Marshal(map[string]any{"ok": true, "present": present})
		cb(centrifuge.RPCReply{Data: reply}, nil)

	case "ride_decline":
		if !isDriverRole(info.Role) {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorPermissionDenied)
			return
		}
		var req struct {
			RideID string `json:"ride_id"`
		}
		if err := json.Unmarshal(e.Data, &req); err != nil || req.RideID == "" {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorBadRequest)
			return
		}
		h.metrics.DeclineRPCsTotal.Add(1)
		if h.cfg.DeclineFn != nil {
			h.cfg.DeclineFn(context.Background(), req.RideID, info.ID)
		}
		reply, _ := json.Marshal(map[string]any{"ok": true})
		cb(centrifuge.RPCReply{Data: reply}, nil)

	case "call_ringing", "call_decline", "call_end":
		if h.cfg.CallHandler == nil {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorMethodNotFound)
			return
		}
		var req struct {
			CallID string `json:"call_id"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(e.Data, &req); err != nil || req.CallID == "" {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var err error
		switch e.Method {
		case "call_ringing":
			err = h.cfg.CallHandler.HandleCallRingingRPC(ctx, req.CallID, info.Role, info.ID, info.HospitalID)
		case "call_decline":
			err = h.cfg.CallHandler.HandleCallDeclineRPC(ctx, req.CallID, info.Role, info.ID, info.HospitalID, req.Reason)
		case "call_end":
			err = h.cfg.CallHandler.HandleCallEndRPC(ctx, req.CallID, info.Role, info.ID, info.HospitalID)
		}
		if err != nil {
			cb(centrifuge.RPCReply{}, centrifuge.ErrorPermissionDenied)
			return
		}
		reply, _ := json.Marshal(map[string]any{"ok": true})
		cb(centrifuge.RPCReply{Data: reply}, nil)

	default:
		cb(centrifuge.RPCReply{}, centrifuge.ErrorMethodNotFound)
	}
}

func validLatLng(lat, lng float64) bool {
	if math.IsNaN(lat) || math.IsInf(lat, 0) || math.IsNaN(lng) || math.IsInf(lng, 0) {
		return false
	}
	return lat >= -90 && lat <= 90 && lng >= -180 && lng <= 180
}

// Publish wraps payload into Ambigo's {type, payload} envelope and publishes it to the
// target Centrifuge channel with bounded stream recovery history.
func (h *Hub) Publish(channel, msgType string, payload any) error {
	if h == nil || h.node == nil || channel == "" {
		return nil
	}
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		h.metrics.PublishErrorsTotal.Add(1)
		return err
	}
	envelope, err := json.Marshal(websocket.BaseMessage{
		Type:    msgType,
		Payload: rawPayload,
	})
	if err != nil {
		h.metrics.PublishErrorsTotal.Add(1)
		return err
	}

	histSize, histTTL := historyPolicy(channel)
	if histSize > 0 && histTTL > 0 {
		_, err = h.node.Publish(channel, envelope, centrifuge.WithHistory(histSize, histTTL))
	} else {
		_, err = h.node.Publish(channel, envelope)
	}
	if err != nil {
		h.metrics.PublishErrorsTotal.Add(1)
		logger.Log.Error().Err(err).Str("channel", channel).Str("msg_type", msgType).Msg("Centrifuge publish failed")
		return err
	}
	h.metrics.PublishedEventsTotal.Add(1)
	return nil
}

// PublishToDriver publishes a message onto driver:<driverID>.
func (h *Hub) PublishToDriver(driverID, msgType string, payload any) {
	if driverID != "" {
		_ = h.Publish("driver:"+driverID, msgType, payload)
	}
}

// PublishToUser publishes a message onto user:<userID>.
func (h *Hub) PublishToUser(userID, msgType string, payload any) {
	if userID != "" {
		_ = h.Publish("user:"+userID, msgType, payload)
	}
}

// PublishToRide publishes a message onto ride:<rideID>.
func (h *Hub) PublishToRide(rideID, msgType string, payload any) {
	if rideID != "" {
		_ = h.Publish("ride:"+rideID, msgType, payload)
	}
}

// PublishToAdmin publishes an operational/safety/fleet event to admin:* channels.
func (h *Hub) PublishToAdmin(channelSuffix, msgType string, payload any) {
	if channelSuffix == "" {
		return
	}
	_ = h.Publish("admin:"+channelSuffix, msgType, payload)
}

// PublishToHospital publishes an event onto hospital:<hospitalID>.
func (h *Hub) PublishToHospital(hospitalID, msgType string, payload any) {
	if hospitalID != "" {
		_ = h.Publish("hospital:"+hospitalID, msgType, payload)
	}
}

func historyPolicy(channel string) (int, time.Duration) {
	switch {
	case channel == "admin:fleet":
		return 0, 0
	case strings.HasPrefix(channel, "ride:"):
		return defaultHistorySize, rideHistoryTTL
	case strings.HasPrefix(channel, "admin:"):
		return adminHistorySize, adminHistoryTTL
	default:
		return defaultHistorySize, driverUserHistoryTTL
	}
}

// IsConnected returns true if at least one Centrifuge socket is active for (role, id).
func (h *Hub) IsConnected(role, id string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.entityClients[entityKey(role, id)]) > 0
}

// ProcessDirectRPC is exported for white-box testing of RPC handling.
var _ = (*eventbus.InMemoryBus)(nil)
