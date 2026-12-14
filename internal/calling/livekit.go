package calling

import (
	"context"
	"net/http"
	"strings"
	"time"

	"ambigo-backend/internal/logger"
	"github.com/livekit/protocol/auth"
	"github.com/livekit/protocol/livekit"
	"github.com/livekit/protocol/webhook"
	lksdk "github.com/livekit/server-sdk-go/v2"
)

// RoomController abstracts LiveKit Room API, token minting, and webhook validation
// so business logic is cleanly unit-testable without a live SFU.
type RoomController interface {
	Enabled() bool
	ClientURL() string
	CreateRoom(ctx context.Context, roomName string, maxParticipants uint32, emptyTimeoutSec uint32) (string, error)
	DeleteRoom(ctx context.Context, roomName string) error
	ListRoomParticipants(ctx context.Context, roomName string) ([]string, bool, error)
	RemoveParticipant(ctx context.Context, roomName, identity string) error
	MintToken(roomName, identity, displayName string, canPublishVideo bool, ttl time.Duration) (string, error)
	ReceiveWebhook(r *http.Request) (*livekit.WebhookEvent, error)
}

// LiveKitClient wraps LiveKit's Go v2 RoomServiceClient and token/webhook helpers.
type LiveKitClient struct {
	wsURL     string
	apiKey    string
	apiSecret string
	roomSvc   *lksdk.RoomServiceClient
}

// NewLiveKitClient initializes a shared LiveKit client. Empty credentials disable
// calling gracefully without blocking application startup.
func NewLiveKitClient(rawURL, apiKey, apiSecret string) *LiveKitClient {
	wsURL, httpURL := normalizeLiveKitURLs(rawURL)
	if wsURL == "" || apiKey == "" || apiSecret == "" {
		logger.Log.Warn().Msg("LIVEKIT_URL / LIVEKIT_API_KEY / LIVEKIT_API_SECRET not fully configured — LiveKit calling disabled")
		return &LiveKitClient{}
	}
	roomSvc := lksdk.NewRoomServiceClient(httpURL, apiKey, apiSecret)
	logger.Log.Info().Str("livekit_url", wsURL).Msg("LiveKit RoomServiceClient initialized")
	return &LiveKitClient{
		wsURL:     wsURL,
		apiKey:    apiKey,
		apiSecret: apiSecret,
		roomSvc:   roomSvc,
	}
}

func normalizeLiveKitURLs(raw string) (wsURL, httpURL string) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", ""
	}
	switch {
	case strings.HasPrefix(trimmed, "wss://"):
		return trimmed, "https://" + strings.TrimPrefix(trimmed, "wss://")
	case strings.HasPrefix(trimmed, "ws://"):
		return trimmed, "http://" + strings.TrimPrefix(trimmed, "ws://")
	case strings.HasPrefix(trimmed, "https://"):
		return "wss://" + strings.TrimPrefix(trimmed, "https://"), trimmed
	case strings.HasPrefix(trimmed, "http://"):
		return "ws://" + strings.TrimPrefix(trimmed, "http://"), trimmed
	default:
		return "wss://" + trimmed, "https://" + trimmed
	}
}

func (c *LiveKitClient) Enabled() bool {
	return c != nil && c.wsURL != "" && c.apiKey != "" && c.apiSecret != "" && c.roomSvc != nil
}

func (c *LiveKitClient) ClientURL() string {
	if c == nil {
		return ""
	}
	return c.wsURL
}

func (c *LiveKitClient) CreateRoom(ctx context.Context, roomName string, maxParticipants uint32, emptyTimeoutSec uint32) (string, error) {
	if !c.Enabled() {
		return "", ErrLiveKitDisabled
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	room, err := c.roomSvc.CreateRoom(callCtx, &livekit.CreateRoomRequest{
		Name:             roomName,
		EmptyTimeout:     emptyTimeoutSec,
		DepartureTimeout: 20,
		MaxParticipants:  maxParticipants,
	})
	if err != nil {
		return "", err
	}
	return room.GetSid(), nil
}

func (c *LiveKitClient) DeleteRoom(ctx context.Context, roomName string) error {
	if !c.Enabled() || roomName == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := c.roomSvc.DeleteRoom(callCtx, &livekit.DeleteRoomRequest{Room: roomName})
	return err
}

func (c *LiveKitClient) ListRoomParticipants(ctx context.Context, roomName string) ([]string, bool, error) {
	if !c.Enabled() || roomName == "" {
		return nil, false, ErrLiveKitDisabled
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := c.roomSvc.ListParticipants(callCtx, &livekit.ListParticipantsRequest{Room: roomName})
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "not found") || strings.Contains(msg, "does not exist") || strings.Contains(msg, "404") {
			return nil, false, nil
		}
		return nil, false, err
	}
	identities := make([]string, 0, len(resp.GetParticipants()))
	for _, p := range resp.GetParticipants() {
		if id := p.GetIdentity(); id != "" {
			identities = append(identities, id)
		}
	}
	return identities, true, nil
}

func (c *LiveKitClient) RemoveParticipant(ctx context.Context, roomName, identity string) error {
	if !c.Enabled() || roomName == "" || identity == "" {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, err := c.roomSvc.RemoveParticipant(callCtx, &livekit.RoomParticipantIdentity{
		Room:     roomName,
		Identity: identity,
	})
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "not found") || strings.Contains(msg, "does not exist") || strings.Contains(msg, "404") {
			return nil
		}
	}
	return err
}

// MintToken issues a short-lived, room-scoped LiveKit participant JWT enforcing
// least-privilege media sources (microphone only unless video triage is enabled).
func (c *LiveKitClient) MintToken(roomName, identity, displayName string, canPublishVideo bool, ttl time.Duration) (string, error) {
	if !c.Enabled() {
		return "", ErrLiveKitDisabled
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	sources := []livekit.TrackSource{livekit.TrackSource_MICROPHONE}
	if canPublishVideo {
		sources = append(sources, livekit.TrackSource_CAMERA)
	}
	grant := &auth.VideoGrant{
		RoomJoin:   true,
		Room:       roomName,
		RoomCreate: false,
	}
	grant.SetCanPublish(true)
	grant.SetCanSubscribe(true)
	grant.SetCanPublishData(false)
	grant.SetCanPublishSources(sources)
	grant.SetCanUpdateOwnMetadata(false)

	at := auth.NewAccessToken(c.apiKey, c.apiSecret).
		AddGrant(grant).
		SetIdentity(identity).
		SetName(displayName).
		SetValidFor(ttl)
	return at.ToJWT()
}

// ReceiveWebhook verifies the LiveKit Authorization JWT SHA-256 signature and decodes the event.
func (c *LiveKitClient) ReceiveWebhook(r *http.Request) (*livekit.WebhookEvent, error) {
	if !c.Enabled() {
		return nil, ErrLiveKitDisabled
	}
	return webhook.ReceiveWebhookEvent(r, auth.NewSimpleKeyProvider(c.apiKey, c.apiSecret))
}
