// Package chatgptplan connects personal ChatGPT subscriptions to LoopForge.
package chatgptplan

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"agentflow/internal/credcrypt"
	"agentflow/internal/domain"
)

const (
	ModePlan        = "chatgpt_plan"
	ModeAPI         = "api_key"
	AgentName       = "LoopForge"
	CallbackPath    = "/auth/chatgpt-plan/callback"
	resource        = "https://api.openai.com/v1"
	issuer          = "https://auth.openai.com"
	planScope       = "chatgpt.tokens.use.direct"
	scope           = "openid profile email offline_access resource.invoke " + planScope
	dynamicClient   = "dynamic_agent_client"
	attemptLifetime = 10 * time.Minute
)

var (
	ErrCallback    = errors.New("授权链接已失效，请返回 LoopForge 重新连接")
	ErrReconnect   = errors.New("请在个人配置中重新连接 ChatGPT 订阅")
	ErrDenied      = errors.New("未授予 ChatGPT 订阅使用权限")
	ErrUnavailable = errors.New("暂时无法连接 OpenAI，请重试")
	ErrMode        = errors.New("无效的 Codex 认证方式")
)

type Status struct {
	Mode      string `json:"mode"`
	Connected bool   `json:"connected"`
	Email     string `json:"email,omitempty"`
}

type identity struct {
	Subject string `json:"sub"`
	Email   string `json:"email"`
}

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	ID      string `json:"id_token"`
	Scope   string `json:"scope"`
	Seconds int    `json:"expires_in"`
}

func (t tokens) authorized() bool {
	return t.Access != "" && t.Refresh != "" && strings.Contains(" "+strings.Join(strings.Fields(t.Scope), " ")+" ", " "+planScope+" ")
}

type record struct {
	Mode     string
	Client   string
	Identity identity
	Tokens   tokens
	Expiry   time.Time
}

type attempt struct {
	owner           int64
	session         string
	client          string
	identity        identity
	verifier, nonce string
	deadline        time.Time
}

type Service struct {
	root, callback, origin string
	keyring                *credcrypt.Keyring
	exchange               func(context.Context, url.Values) (tokens, error)
	verify                 func(context.Context, string, string, string) (identity, error)
	fetchModels            func(context.Context, string) ([]domain.CLIModel, error)
	mu                     sync.Mutex
	pending                map[string]attempt
}

func New(root, callback string, keyring *credcrypt.Keyring) (*Service, error) {
	u, err := url.Parse(callback)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" ||
		u.User != nil || u.Path != CallbackPath || u.RawQuery != "" || u.Fragment != "" || u.String() != callback {
		return nil, errors.New("ChatGPT 订阅授权需要固定的 127.0.0.1 HTTP 回调地址")
	}
	if !filepath.IsAbs(root) || keyring.CurrentKID() == "" {
		return nil, errors.New("ChatGPT 订阅授权需要持久化凭证目录和加密密钥")
	}
	return &Service{root: root, callback: callback, origin: u.Scheme + "://" + u.Host, keyring: keyring,
		pending: map[string]attempt{}, exchange: requestTokens, verify: newVerifier()}, nil
}

func (s *Service) Origin() string { return s.origin }

// ConfigureTestOverrides wires in-memory OAuth exchange, OIDC verification, and
// model catalog lookup for cross-package tests without contacting auth.openai.com.
func (s *Service) ConfigureTestOverrides(
	exchange func(ctx context.Context, form url.Values) (access, refresh, idToken, scope string, expiresIn int, err error),
	verify func(raw, audience, nonce string) (subject, email string, err error),
	models func(ctx context.Context, accessToken string) ([]domain.CLIModel, error),
) {
	if exchange != nil {
		s.exchange = func(ctx context.Context, form url.Values) (tokens, error) {
			acc, ref, idTok, sc, sec, err := exchange(ctx, form)
			return tokens{Access: acc, Refresh: ref, ID: idTok, Scope: sc, Seconds: sec}, err
		}
	}
	if verify != nil {
		s.verify = func(_ context.Context, raw, audience, nonce string) (identity, error) {
			sub, email, err := verify(raw, audience, nonce)
			return identity{Subject: sub, Email: email}, err
		}
	}
	if models != nil {
		s.fetchModels = models
	}
}

func (s *Service) Status(userID int64) (Status, error) {
	r, err := s.load(userID)
	if r.Mode == "" {
		r.Mode = ModeAPI
	}
	return Status{Mode: r.Mode, Connected: r.Tokens.authorized(), Email: r.Identity.Email}, err
}

func (s *Service) Begin(ctx context.Context, userID int64, session string) (string, error) {
	if userID <= 0 || session == "" {
		return "", ErrCallback
	}
	host, err := s.hostID(ctx)
	if err != nil {
		return "", err
	}
	r, err := s.load(userID)
	if err != nil {
		return "", err
	}
	state, verifier, nonce := rand.Text(), rand.Text()+rand.Text(), rand.Text()
	now := time.Now()
	s.mu.Lock()
	for key, item := range s.pending {
		if !item.deadline.After(now) || item.owner == userID {
			delete(s.pending, key)
		}
	}
	if len(s.pending) >= 128 {
		s.mu.Unlock()
		return "", ErrUnavailable
	}
	s.pending[state] = attempt{owner: userID, session: session, client: r.Client, identity: r.Identity,
		verifier: verifier, nonce: nonce, deadline: now.Add(attemptLifetime)}
	s.mu.Unlock()
	challenge := sha256.Sum256([]byte(verifier))
	args := url.Values{
		"response_type": {"code"}, "redirect_uri": {s.callback}, "scope": {scope},
		"resource": {resource}, "state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"},
		"ext_agent_host_id": {host}, "code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])},
	}
	if r.Client == "" {
		args.Set("client_id", dynamicClient)
		args.Set("agent_name_hint", AgentName)
	} else {
		args.Set("client_id", r.Client)
		if r.Identity.Email != "" {
			args.Set("login_hint", r.Identity.Email)
		}
	}
	return issuer + "/api/accounts/authorize?" + args.Encode(), nil
}

func (s *Service) Connect(ctx context.Context, userID int64, session string, callback url.Values) error {
	state := callback.Get("state")
	s.mu.Lock()
	a, ok := s.pending[state]
	ok = ok && a.owner == userID && a.session == session && a.deadline.After(time.Now())
	if ok {
		delete(s.pending, state)
	}
	s.mu.Unlock()
	if !ok {
		return ErrCallback
	}
	if callback.Get("error") != "" {
		return ErrDenied
	}
	client, code := callback.Get("client_id"), callback.Get("code")
	if a.client != "" {
		if client != "" && client != a.client {
			return ErrCallback
		}
		client = a.client
	}
	if !strings.HasPrefix(client, "oaiapp_") || len(client) > 256 || code == "" {
		return ErrCallback
	}
	return s.update(ctx, userID, func(r *record) error {
		t, err := s.exchange(ctx, url.Values{"grant_type": {"authorization_code"}, "client_id": {client},
			"code": {code}, "code_verifier": {a.verifier}, "redirect_uri": {s.callback}, "resource": {resource}})
		if err != nil {
			return err
		}
		id, err := s.verify(ctx, t.ID, client, a.nonce)
		if err != nil || id.Subject == "" || (a.client != "" && a.identity.Subject != id.Subject) {
			return ErrCallback
		}
		if !t.authorized() || t.Seconds <= 0 {
			return ErrDenied
		}
		*r = record{Mode: ModePlan, Client: client, Identity: id, Tokens: t, Expiry: time.Now().Add(time.Duration(t.Seconds) * time.Second)}
		return nil
	})
}

func (s *Service) Select(ctx context.Context, userID int64, mode string) error {
	if mode != ModeAPI && mode != ModePlan {
		return ErrMode
	}
	return s.update(ctx, userID, func(r *record) error {
		if mode == ModePlan && !r.Tokens.authorized() {
			return ErrReconnect
		}
		r.Mode = mode
		return nil
	})
}

func (s *Service) Disconnect(ctx context.Context, userID int64) error {
	s.mu.Lock()
	for key, a := range s.pending {
		if a.owner == userID {
			delete(s.pending, key)
		}
	}
	s.mu.Unlock()
	return s.update(ctx, userID, func(r *record) error {
		*r = record{Mode: r.Mode}
		return nil
	})
}

func (s *Service) AccessToken(ctx context.Context, userID int64) (string, error) {
	r, err := s.load(userID)
	if err != nil {
		return "", err
	}
	if r.Mode != ModePlan || !r.Tokens.authorized() {
		return "", ErrReconnect
	}
	if time.Until(r.Expiry) > time.Minute {
		return r.Tokens.Access, nil
	}
	var access string
	err = s.update(ctx, userID, func(r *record) error {
		if r.Mode != ModePlan || !r.Tokens.authorized() {
			return ErrReconnect
		}
		if time.Until(r.Expiry) <= time.Minute {
			t, err := s.exchange(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {r.Tokens.Refresh},
				"client_id": {r.Client}, "resource": {resource}})
			if err != nil {
				return err
			}
			if t.Refresh == "" {
				t.Refresh = r.Tokens.Refresh
			}
			if t.Scope == "" {
				t.Scope = r.Tokens.Scope
			}
			if t.ID == "" {
				t.ID = r.Tokens.ID
			}
			if !t.authorized() || t.Seconds <= 0 {
				return ErrReconnect
			}
			r.Tokens, r.Expiry = t, time.Now().Add(time.Duration(t.Seconds)*time.Second)
		}
		access = r.Tokens.Access
		return nil
	})
	return access, err
}
