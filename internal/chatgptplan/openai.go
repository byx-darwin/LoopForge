package chatgptplan

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agentflow/internal/domain"

	"github.com/coreos/go-oidc/v3/oidc"
)

var openAIClient = &http.Client{
	Timeout:       15 * time.Second,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
}

func newVerifier() func(context.Context, string, string, string) (identity, error) {
	keyset := oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), openAIClient), issuer+"/.well-known/jwks.json")
	return func(ctx context.Context, raw, audience, nonce string) (identity, error) {
		verifier := oidc.NewVerifier(issuer, keyset, &oidc.Config{ClientID: audience})
		id, err := verifier.Verify(ctx, raw)
		if err != nil || id.Nonce != nonce {
			return identity{}, ErrCallback
		}
		var subject identity
		if err = id.Claims(&subject); err != nil {
			return identity{}, ErrCallback
		}
		return subject, nil
	}
}

func requestTokens(ctx context.Context, form url.Values) (tokens, error) {
	var result tokens
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, issuer+"/api/accounts/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return result, ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := openAIClient.Do(req)
	if err != nil {
		return result, ErrUnavailable
	}
	defer resp.Body.Close()
	body := io.LimitReader(resp.Body, 128<<10)
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Code string `json:"error"`
		}
		if json.NewDecoder(body).Decode(&failure) == nil && failure.Code == "invalid_grant" {
			return result, ErrReconnect
		}
		return result, ErrUnavailable
	}
	if json.NewDecoder(body).Decode(&result) != nil {
		return tokens{}, ErrUnavailable
	}
	return result, nil
}

func (s *Service) Models(ctx context.Context, userID int64) ([]domain.CLIModel, error) {
	access, err := s.AccessToken(ctx, userID)
	if err != nil {
		return nil, err
	}
	if s.fetchModels != nil {
		return s.fetchModels(ctx, access)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resource+"/models", nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+access)
	resp, err := openAIClient.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrReconnect
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrDenied
	}
	if resp.StatusCode != http.StatusOK {
		return nil, ErrUnavailable
	}
	var catalog struct {
		Models []struct {
			Slug       string `json:"slug"`
			Name       string `json:"display_name"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&catalog) != nil {
		return nil, ErrUnavailable
	}
	models := make([]domain.CLIModel, 0, len(catalog.Models))
	for _, model := range catalog.Models {
		if model.Visibility == "list" && model.Slug != "" {
			models = append(models, domain.CLIModel{ID: model.Slug, Name: model.Name})
		}
	}
	return models, nil
}
