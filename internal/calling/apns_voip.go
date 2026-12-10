package calling

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"ambigo-backend/internal/logger"
	"ambigo-backend/internal/metrics"
	"github.com/golang-jwt/jwt/v5"
)

const (
	apnsProdEndpoint    = "https://api.push.apple.com"
	apnsSandboxEndpoint = "https://api.sandbox.push.apple.com"
)

// VoIPPusher delivers PushKit wakes to iOS devices via Apple HTTP/2 APNs.
type VoIPPusher interface {
	Enabled() bool
	SendVoIP(ctx context.Context, device DevicePushToken, payload map[string]any, expirationEpoch int64) (invalidated bool, err error)
}

// APNsVoIPClient uses token-based (.p8 ES256) authentication to deliver
// PushKit VoIP payloads over HTTP/2 to iOS devices.
type APNsVoIPClient struct {
	keyID  string
	teamID string
	key    *ecdsa.PrivateKey
	client *http.Client

	mu       sync.Mutex
	token    string
	issuedAt time.Time
}

// NewAPNsVoIPClient loads the Apple .p8 private key if configured. Missing credentials
// disable direct PushKit dispatch without breaking server startup.
func NewAPNsVoIPClient(keyID, teamID, p8Path string) *APNsVoIPClient {
	if keyID == "" || teamID == "" || p8Path == "" {
		logger.Log.Warn().Msg("APNS_VOIP_KEY_ID / APNS_VOIP_KEY_PATH not configured — direct iOS PushKit VoIP wakes disabled")
		return &APNsVoIPClient{}
	}
	raw, err := os.ReadFile(p8Path)
	if err != nil {
		logger.Log.Warn().Err(err).Str("path", p8Path).Msg("Failed to read APNs VoIP .p8 key")
		return &APNsVoIPClient{}
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		logger.Log.Warn().Str("path", p8Path).Msg("Invalid PEM block in APNs VoIP .p8 key")
		return &APNsVoIPClient{}
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		logger.Log.Warn().Err(err).Msg("Failed to parse APNs VoIP .p8 PKCS8 key")
		return &APNsVoIPClient{}
	}
	ecKey, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		logger.Log.Warn().Msg("APNs VoIP .p8 key is not ECDSA")
		return &APNsVoIPClient{}
	}
	return &APNsVoIPClient{
		keyID:  keyID,
		teamID: teamID,
		key:    ecKey,
		client: &http.Client{Timeout: 8 * time.Second},
	}
}

func (c *APNsVoIPClient) Enabled() bool {
	return c != nil && c.key != nil && c.keyID != "" && c.teamID != "" && c.client != nil
}

func (c *APNsVoIPClient) bearerToken() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Since(c.issuedAt) < 45*time.Minute {
		return c.token, nil
	}
	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss": c.teamID,
		"iat": now.Unix(),
	})
	tok.Header["kid"] = c.keyID
	signed, err := tok.SignedString(c.key)
	if err != nil {
		return "", err
	}
	c.token = signed
	c.issuedAt = now
	return signed, nil
}

// voipTopicForRole maps an Ambigo account role to its iOS app's .voip APNs topic.
func voipTopicForRole(role string) string {
	switch role {
	case "user":
		return "in.ambigo.user.voip"
	case "driver", "unvrf_driver", "attendant":
		return "in.ambigo.driver.voip"
	case "admin", "hospital_md":
		return "in.ambigo.admin.voip"
	default:
		return ""
	}
}

func (c *APNsVoIPClient) SendVoIP(ctx context.Context, device DevicePushToken, payload map[string]any, expirationEpoch int64) (bool, error) {
	if !c.Enabled() || strings.TrimSpace(device.APNsVoIPToken) == "" {
		return false, nil
	}
	topic := voipTopicForRole(device.AccountRole)
	if topic == "" {
		return false, nil
	}
	jwtToken, err := c.bearerToken()
	if err != nil {
		return false, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return false, err
	}

	base := apnsProdEndpoint
	if strings.EqualFold(device.APNsEnv, "sandbox") {
		base = apnsSandboxEndpoint
	}
	url := fmt.Sprintf("%s/3/device/%s", base, strings.TrimSpace(device.APNsVoIPToken))

	reqCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("authorization", "bearer "+jwtToken)
	req.Header.Set("apns-push-type", "voip")
	req.Header.Set("apns-priority", "10")
	req.Header.Set("apns-topic", topic)
	req.Header.Set("apns-expiration", strconv.FormatInt(expirationEpoch, 10))
	req.Header.Set("content-type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		metrics.APNsVoIPErrorsTotal.WithLabelValues("network").Inc()
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return false, nil
	}
	rawErr, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	statusStr := strconv.Itoa(resp.StatusCode)
	metrics.APNsVoIPErrorsTotal.WithLabelValues(statusStr).Inc()
	invalidated := resp.StatusCode == http.StatusGone ||
		(resp.StatusCode == http.StatusBadRequest && strings.Contains(string(rawErr), "BadDeviceToken"))
	return invalidated, fmt.Errorf("apns voip error status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(rawErr)))
}
