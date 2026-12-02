package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ambigo-backend/internal/auth"
)

type fakeRefreshStore struct {
	mu      sync.Mutex
	byHash  map[string]*auth.RefreshToken
	byID    map[string]*auth.RefreshToken
	seq     atomic.Int64
	raceHit atomic.Bool
	// Optional hook invoked once inside RotateById before locking to simulate
	// another goroutine committing a rotation after LookupRefreshTokenByHash.
	beforeRotate func(store *fakeRefreshStore, oldID string)
}

func newFakeRefreshStore() *fakeRefreshStore {
	return &fakeRefreshStore{
		byHash: make(map[string]*auth.RefreshToken),
		byID:   make(map[string]*auth.RefreshToken),
	}
}

func (f *fakeRefreshStore) seed(id, rawToken, userID, role, sessionID string) *auth.RefreshToken {
	rt := &auth.RefreshToken{
		ID:        id,
		UserID:    userID,
		Role:      role,
		TokenHash: rawToken,
		SessionID: sessionID,
		CreatedAt: time.Now(),
		ExpiresAt: time.Now().Add(24 * time.Hour),
	}
	f.mu.Lock()
	f.byHash[rawToken] = rt
	f.byID[id] = rt
	f.mu.Unlock()
	return rt
}

func cloneRT(rt *auth.RefreshToken) *auth.RefreshToken {
	if rt == nil {
		return nil
	}
	cp := *rt
	if rt.SupersededBy != nil {
		s := *rt.SupersededBy
		cp.SupersededBy = &s
	}
	return &cp
}

func (f *fakeRefreshStore) LookupRefreshTokenByHash(_ context.Context, tokenStr string) (*auth.RefreshToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return cloneRT(f.byHash[tokenStr]), nil
}

func (f *fakeRefreshStore) RotateById(_ context.Context, oldToken *auth.RefreshToken, deviceID, deviceName string) (*auth.RefreshToken, string, error) {
	if f.beforeRotate != nil && f.raceHit.CompareAndSwap(false, true) {
		f.beforeRotate(f, oldToken.ID)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.byID[oldToken.ID]
	if cur == nil || cur.Revoked || time.Now().After(cur.ExpiresAt) {
		return nil, "", auth.ErrTokenAlreadyRevoked
	}

	n := f.seq.Add(1)
	newID := fmt.Sprintf("11111111-1111-4111-8111-%012d", n)
	newRaw := fmt.Sprintf("raw-token-%d", n)
	newRT := &auth.RefreshToken{
		ID:         newID,
		UserID:     cur.UserID,
		Role:       cur.Role,
		TokenHash:  newRaw,
		SessionID:  cur.SessionID,
		DeviceID:   deviceID,
		DeviceName: deviceName,
		CreatedAt:  time.Now(),
		ExpiresAt:  time.Now().Add(24 * time.Hour),
	}
	cur.Revoked = true
	cur.RevokedReason = "rotated"
	cur.SupersededBy = &newID
	f.byID[newID] = newRT
	f.byHash[newRaw] = newRT
	return cloneRT(newRT), newRaw, nil
}

func (f *fakeRefreshStore) FindLiveInChain(_ context.Context, startingFrom *auth.RefreshToken) (*auth.RefreshToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur := f.byID[startingFrom.ID]
	for depth := 0; cur != nil && depth < 100; depth++ {
		if cur.SupersededBy == nil {
			break
		}
		next := f.byID[*cur.SupersededBy]
		if next == nil {
			return nil, auth.ErrBrokenChain
		}
		if !next.Revoked && time.Now().After(next.ExpiresAt) == false {
			return cloneRT(next), nil
		}
		cur = next
	}
	return nil, auth.ErrNoLiveToken
}

func (f *fakeRefreshStore) SetSessionFCMToken(_ context.Context, _, _, _ string) error { return nil }
func (f *fakeRefreshStore) UpdateUserFCM(_ context.Context, _, _ string) error         { return nil }
func (f *fakeRefreshStore) UpdateDriverFCM(_ context.Context, _, _ string) error       { return nil }

func doRefreshReq(h *AuthHandler, store refreshTokenStore, rawToken string) *httptest.ResponseRecorder {
	body := fmt.Sprintf(`{"refresh_token":%q}`, rawToken)
	req := httptest.NewRequest(http.MethodPost, "/api/v2/auth/refresh", bytes.NewBufferString(body))
	rec := httptest.NewRecorder()
	h.handleRefreshWithStore(rec, req, store)
	return rec
}

func TestHandleRefreshToken_RecoversAttempt1Race(t *testing.T) {
	store := newFakeRefreshStore()
	rootID := "00000000-0000-4000-8000-000000000001"
	store.seed(rootID, "t0", "usr-1", "user", "sess-1")

	// Simulate Call 1 winning RotateById right after Call 2 read t0 with SupersededBy == nil.
	store.beforeRotate = func(s *fakeRefreshStore, oldID string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.byID[oldID]
		winID := "11111111-1111-4111-8111-000000000099"
		winRaw := "winner-token"
		winRT := &auth.RefreshToken{
			ID:        winID,
			UserID:    cur.UserID,
			Role:      cur.Role,
			TokenHash: winRaw,
			SessionID: cur.SessionID,
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(24 * time.Hour),
		}
		cur.Revoked = true
		cur.RevokedReason = "rotated"
		cur.SupersededBy = &winID
		s.byID[winID] = winRT
		s.byHash[winRaw] = winRT
	}

	h := &AuthHandler{JWTSecret: "test-secret", AllowStaleRefreshChain: true}
	rec := doRefreshReq(h, store, "t0")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on Attempt 1 race recovery, got %d (%s)", rec.Code, rec.Body.String())
	}
	var out map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if out["access_token"] == "" || out["refresh_token"] == "" || out["session_id"] != "sess-1" {
		t.Fatalf("unexpected refresh payload: %+v", out)
	}
}

func TestHandleRefreshToken_RecoversAttempt2ChainRace(t *testing.T) {
	store := newFakeRefreshStore()
	rootID := "00000000-0000-4000-8000-000000000001"
	t1ID := "00000000-0000-4000-8000-000000000002"
	t0 := store.seed(rootID, "t0", "drv-1", "driver", "sess-drv")
	store.seed(t1ID, "t1", "drv-1", "driver", "sess-drv")
	t0.Revoked = true
	t0.RevokedReason = "rotated"
	t0.SupersededBy = &t1ID

	// Simulate another request rotating t1 -> t1b while this request enters Attempt 2 RotateById(t1).
	store.beforeRotate = func(s *fakeRefreshStore, oldID string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.byID[oldID]
		t2ID := "00000000-0000-4000-8000-000000000003"
		t2Raw := "t2"
		t2 := &auth.RefreshToken{
			ID:        t2ID,
			UserID:    cur.UserID,
			Role:      cur.Role,
			TokenHash: t2Raw,
			SessionID: cur.SessionID,
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(24 * time.Hour),
		}
		cur.Revoked = true
		cur.RevokedReason = "rotated"
		cur.SupersededBy = &t2ID
		s.byID[t2ID] = t2
		s.byHash[t2Raw] = t2
	}

	h := &AuthHandler{JWTSecret: "test-secret", AllowStaleRefreshChain: true}
	rec := doRefreshReq(h, store, "t0")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on Attempt 2 chain race recovery, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestHandleRefreshToken_SessionReplacedStillReturns401WithReason(t *testing.T) {
	store := newFakeRefreshStore()
	rootID := "00000000-0000-4000-8000-000000000001"
	store.seed(rootID, "t0", "usr-1", "user", "sess-1")

	store.beforeRotate = func(s *fakeRefreshStore, oldID string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		cur := s.byID[oldID]
		cur.Revoked = true
		cur.RevokedReason = "session_replaced"
	}

	h := &AuthHandler{JWTSecret: "test-secret", AllowStaleRefreshChain: true}
	rec := doRefreshReq(h, store, "t0")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when session_replaced, got %d", rec.Code)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(`"session_replaced"`)) {
		t.Fatalf("expected reason session_replaced, got %s", rec.Body.String())
	}
}

func TestHandleRefreshToken_ConcurrentStormAllSucceed(t *testing.T) {
	store := newFakeRefreshStore()
	store.seed("00000000-0000-4000-8000-000000000001", "t0", "usr-1", "user", "sess-1")
	h := &AuthHandler{JWTSecret: "test-secret", AllowStaleRefreshChain: true}

	const n = 4
	var wg sync.WaitGroup
	codes := make([]int, n)
	tokens := make([]string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := doRefreshReq(h, store, "t0")
			codes[idx] = rec.Code
			var out map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			tokens[idx] = out["refresh_token"]
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool)
	for i := 0; i < n; i++ {
		if codes[i] != http.StatusOK {
			t.Fatalf("goroutine %d got %d, want 200", i, codes[i])
		}
		if tokens[i] == "" || seen[tokens[i]] {
			t.Fatalf("expected distinct non-empty refresh tokens, got %v", tokens)
		}
		seen[tokens[i]] = true
	}
}
