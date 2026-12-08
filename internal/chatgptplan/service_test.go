package chatgptplan

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"agentflow/internal/credcrypt"
)

func TestAuthorizationBoundToSessionAndSingleUse(t *testing.T) {
	s := newTestService(t)
	s.exchange = func(_ context.Context, form url.Values) (tokens, error) {
		if form.Get("client_id") != "oaiapp_test" || form.Get("code_verifier") == "" ||
			form.Get("redirect_uri") != s.callback || form.Get("resource") != resource {
			t.Fatalf("incorrect code exchange: %v", form)
		}
		return tokens{Access: "private-access", Refresh: "private-refresh", ID: "fixture", Seconds: 3600, Scope: planScope}, nil
	}
	s.verify = func(_ context.Context, raw, audience, nonce string) (identity, error) {
		if raw != "fixture" || audience != "oaiapp_test" || nonce == "" {
			t.Fatal("missing ID-token checks")
		}
		return identity{Subject: "account-subject", Email: "test@example.org"}, nil
	}
	u, err := s.Begin(context.Background(), 7, "session-A")
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(u)
	if err != nil || target.Host != "auth.openai.com" || target.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("unexpected authorization: %s, %v", u, err)
	}
	callback := url.Values{"state": {target.Query().Get("state")}, "client_id": {"oaiapp_test"}, "code": {"code"}}
	if err := s.Connect(context.Background(), 7, "session-B", callback); !errors.Is(err, ErrCallback) {
		t.Fatalf("wrong session: %v", err)
	}
	if err := s.Connect(context.Background(), 7, "session-A", callback); err != nil {
		t.Fatal(err)
	}
	if err := s.Connect(context.Background(), 7, "session-A", callback); !errors.Is(err, ErrCallback) {
		t.Fatalf("replay: %v", err)
	}
	status, err := s.Status(7)
	if err != nil || status.Mode != ModePlan || status.Email != "test@example.org" || !status.Connected {
		t.Fatalf("status: %+v, %v", status, err)
	}
	if _, err := s.AccessToken(context.Background(), 8); !errors.Is(err, ErrReconnect) {
		t.Fatalf("different account accessed grant: %v", err)
	}
}

func TestRefreshAndDisconnect(t *testing.T) {
	s := newTestService(t)
	if err := s.save(7, record{Mode: ModePlan, Client: "oaiapp_test", Tokens: tokens{Access: "old", Refresh: "old-refresh", Scope: planScope}, Expiry: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	refreshes := 0
	s.exchange = func(_ context.Context, form url.Values) (tokens, error) {
		refreshes++
		if form.Get("grant_type") != "refresh_token" || form.Get("client_id") != "oaiapp_test" || form.Get("refresh_token") != "old-refresh" {
			t.Fatalf("wrong grant: %v", form)
		}
		return tokens{Access: "updated", Refresh: "rotated", Seconds: 3600, Scope: planScope}, nil
	}
	for range 2 {
		key, err := s.AccessToken(context.Background(), 7)
		if key != "updated" || err != nil {
			t.Fatalf("access: %q, %v", key, err)
		}
	}
	r, _ := s.load(7)
	if refreshes != 1 || r.Tokens.Refresh != "rotated" {
		t.Fatal("refresh state did not persist")
	}
	if err := s.Disconnect(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	status, _ := s.Status(7)
	if status.Mode != ModePlan || status.Connected {
		t.Fatalf("disconnect implicitly changed payment source: %+v", status)
	}
}

func newTestService(t *testing.T) *Service {
	t.Helper()
	keyring, err := credcrypt.Parse("tests:" + strings.Repeat("A", 43) + "=")
	if err != nil {
		t.Fatal(err)
	}
	service, err := New(t.TempDir(), "http://127.0.0.1:8090/auth/chatgpt-plan/callback", keyring)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestCallbackDenialAndMissingScopeKeepExistingConnection(t *testing.T) {
	s := newTestService(t)
	if err := s.save(7, record{
		Mode: ModePlan, Client: "oaiapp_existing",
		Identity: identity{Subject: "sub-7", Email: "user7@example.org"},
		Tokens:   tokens{Access: "valid-access", Refresh: "valid-refresh", Scope: planScope},
		Expiry:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// 1. User denies OAuth in browser (error=access_denied)
	u1, err := s.Begin(context.Background(), 7, "session-7")
	if err != nil {
		t.Fatal(err)
	}
	parsed1, _ := url.Parse(u1)
	if parsed1.Query().Get("client_id") != "oaiapp_existing" || parsed1.Query().Get("login_hint") != "user7@example.org" {
		t.Fatalf("expected registered client_id and login_hint on reconnect, got %s", u1)
	}
	err = s.Connect(context.Background(), 7, "session-7", url.Values{
		"state": {parsed1.Query().Get("state")}, "error": {"access_denied"},
	})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied on OAuth error callback, got %v", err)
	}

	// 2. Scope missing chatgpt.tokens.use.direct
	u2, err := s.Begin(context.Background(), 7, "session-7")
	if err != nil {
		t.Fatal(err)
	}
	parsed2, _ := url.Parse(u2)
	s.exchange = func(_ context.Context, _ url.Values) (tokens, error) {
		return tokens{Access: "no-plan-access", Refresh: "no-plan-refresh", ID: "id-tok", Seconds: 3600, Scope: "openid profile email"}, nil
	}
	s.verify = func(_ context.Context, _, _, _ string) (identity, error) {
		return identity{Subject: "sub-7", Email: "user7@example.org"}, nil
	}
	err = s.Connect(context.Background(), 7, "session-7", url.Values{
		"state": {parsed2.Query().Get("state")}, "client_id": {"oaiapp_existing"}, "code": {"code-2"},
	})
	if !errors.Is(err, ErrDenied) {
		t.Fatalf("expected ErrDenied when chatgpt.tokens.use.direct scope is missing, got %v", err)
	}

	// Existing connection must remain intact and usable
	tok, err := s.AccessToken(context.Background(), 7)
	if err != nil || tok != "valid-access" {
		t.Fatalf("existing connection should remain intact after failed re-auth: tok=%q err=%v", tok, err)
	}
}

func TestModeSwitchAndInvalidGrantRenewal(t *testing.T) {
	s := newTestService(t)
	// Cannot select ModePlan before connecting
	if err := s.Select(context.Background(), 9, ModePlan); !errors.Is(err, ErrReconnect) {
		t.Fatalf("expected ErrReconnect when selecting ModePlan without grant, got %v", err)
	}
	if err := s.Select(context.Background(), 9, "unknown_mode"); !errors.Is(err, ErrMode) {
		t.Fatalf("expected ErrMode for invalid mode, got %v", err)
	}

	// Save connected record, switch between api_key and chatgpt_plan
	if err := s.save(9, record{
		Mode: ModePlan, Client: "oaiapp_9",
		Identity: identity{Subject: "sub-9", Email: "u9@example.org"},
		Tokens:   tokens{Access: "tok-9", Refresh: "ref-9", Scope: planScope},
		Expiry:   time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Select(context.Background(), 9, ModeAPI); err != nil {
		t.Fatal(err)
	}
	status, _ := s.Status(9)
	if status.Mode != ModeAPI || !status.Connected {
		t.Fatalf("expected ModeAPI while still connected, got %+v", status)
	}
	// When mode is api_key, AccessToken must refuse so callers use API key path
	if _, err := s.AccessToken(context.Background(), 9); !errors.Is(err, ErrReconnect) {
		t.Fatalf("expected ErrReconnect when ModeAPI is selected, got %v", err)
	}
	// Switch back to ModePlan
	if err := s.Select(context.Background(), 9, ModePlan); err != nil {
		t.Fatal(err)
	}
	// Simulate expired token + upstream invalid_grant
	if err := s.save(9, record{
		Mode: ModePlan, Client: "oaiapp_9",
		Tokens: tokens{Access: "expired", Refresh: "revoked-ref", Scope: planScope},
		Expiry: time.Now().Add(-2 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	s.exchange = func(_ context.Context, _ url.Values) (tokens, error) {
		return tokens{}, ErrReconnect
	}
	if _, err := s.AccessToken(context.Background(), 9); !errors.Is(err, ErrReconnect) {
		t.Fatalf("expected ErrReconnect on invalid_grant renewal, got %v", err)
	}
}
