package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"agentflow/internal/chatgptplan"
	"agentflow/internal/credcrypt"
	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func TestChatGPTPlanStartRequiresLocalBrowserSession(t *testing.T) {
	assistant, user := workbenchFixture(t)
	keys, err := credcrypt.Parse("test:" + strings.Repeat("A", 43) + "=")
	if err != nil {
		t.Fatal(err)
	}
	service, err := chatgptplan.New(t.TempDir(), "http://127.0.0.1:8090"+chatgptplan.CallbackPath, keys)
	if err != nil {
		t.Fatal(err)
	}
	h := chatGPTPlanHandlers{deps: assistant.deps, service: service}
	for _, tc := range []struct {
		name, host, origin string
		cookie             bool
		code               int
	}{
		{"local", "127.0.0.1:8090", "http://127.0.0.1:8090", true, http.StatusOK},
		{"non-local host", "external.test:8090", "http://external.test:8090", true, http.StatusForbidden},
		{"cross origin", "127.0.0.1:8090", "https://external.test", true, http.StatusForbidden},
		{"no browser cookie", "127.0.0.1:8090", "http://127.0.0.1:8090", false, http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w := workbenchContext(user, http.MethodPost, "/api/chatgpt-plan/start", bytes.NewBufferString("{}"))
			c.Request.Host = tc.host
			c.Request.Header.Set("Origin", tc.origin)
			if tc.cookie {
				c.Request.AddCookie(&http.Cookie{Name: authCookieName, Value: "fixture-browser-cookie"})
			}
			h.start(c)
			if w.Code != tc.code {
				t.Fatalf("status %d, expected %d: %s", w.Code, tc.code, w.Body)
			}
			if tc.code == http.StatusOK && !strings.Contains(w.Body.String(), "https://auth.openai.com/api/accounts/authorize?") {
				t.Fatal("approved browser did not get official authorization URL")
			}
		})
	}
}

func TestChatGPTPlanHTTPFlowIsolationAndSpeakerModels(t *testing.T) {
	assistant, speaker := workbenchFixture(t)
	otherUser := domain.User{ID: 77, LoginName: "other-speaker", CodexModels: []domain.CLIModel{{ID: "other-api-model"}}, CodexAPIKey: "other-api-key"}
	if err := assistant.repo.PutUser(otherUser); err != nil {
		t.Fatal(err)
	}
	if _, err := assistant.repo.UpdateUserCredentials(speaker.ID, repo.UserCredentialUpdate{CodexAPIKey: "speaker-api-key"}); err != nil {
		t.Fatal(err)
	}
	speaker, _ = assistant.repo.User(speaker.ID)

	keys, err := credcrypt.Parse("test:" + strings.Repeat("A", 43) + "=")
	if err != nil {
		t.Fatal(err)
	}
	service, err := chatgptplan.New(t.TempDir(), "http://127.0.0.1:8090"+chatgptplan.CallbackPath, keys)
	if err != nil {
		t.Fatal(err)
	}
	service.ConfigureTestOverrides(
		func(_ context.Context, _ url.Values) (string, string, string, string, int, error) {
			return "secret-plan-access-tok", "secret-plan-refresh-tok", "id-tok", "openid profile email offline_access chatgpt.tokens.use.direct", 3600, nil
		},
		func(_, _, _ string) (string, string, error) {
			return "sub-speaker", "speaker@example.org", nil
		},
		func(_ context.Context, accessToken string) ([]domain.CLIModel, error) {
			if accessToken != "secret-plan-access-tok" {
				return nil, chatgptplan.ErrReconnect
			}
			return []domain.CLIModel{{ID: "gpt-5.4", Name: "GPT-5.4"}, {ID: "gpt-5.4-mini", Name: "GPT-5.4 Mini"}}, nil
		},
	)
	assistant.deps.chatGPTPlan = service
	h := chatGPTPlanHandlers{deps: assistant.deps, service: service}

	// 1. Start OAuth flow
	cStart, wStart := workbenchContext(speaker, http.MethodPost, "/api/chatgpt-plan/start", bytes.NewBufferString("{}"))
	cStart.Request.Host = "127.0.0.1:8090"
	cStart.Request.Header.Set("Origin", "http://127.0.0.1:8090")
	cStart.Request.AddCookie(&http.Cookie{Name: authCookieName, Value: "speaker-cookie"})
	h.start(cStart)
	if wStart.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", wStart.Code, wStart.Body)
	}
	var startResp struct {
		AuthorizeURL string `json:"authorizeUrl"`
	}
	if err := json.Unmarshal(wStart.Body.Bytes(), &startResp); err != nil {
		t.Fatal(err)
	}
	parsedAuth, err := url.Parse(startResp.AuthorizeURL)
	if err != nil {
		t.Fatal(err)
	}
	stateParam := parsedAuth.Query().Get("state")

	// 2. Callback with successful authorization code
	cCb, wCb := workbenchContext(speaker, http.MethodGet, "/auth/chatgpt-plan/callback?state="+url.QueryEscape(stateParam)+"&client_id=oaiapp_http_test&code=ok-code", bytes.NewBuffer(nil))
	cCb.Request.Host = "127.0.0.1:8090"
	cCb.Request.AddCookie(&http.Cookie{Name: authCookieName, Value: "speaker-cookie"})
	h.callback(cCb)
	if wCb.Code != http.StatusSeeOther || wCb.Header().Get("Location") != "/#/settings" {
		t.Fatalf("callback status=%d loc=%q body=%s", wCb.Code, wCb.Header().Get("Location"), wCb.Body)
	}

	// 3. Status endpoint returns connected status & email, and never leaks tokens
	cStatus, wStatus := workbenchContext(speaker, http.MethodGet, "/api/chatgpt-plan", bytes.NewBuffer(nil))
	cStatus.Request.Host = "127.0.0.1:8090"
	cStatus.Request.AddCookie(&http.Cookie{Name: authCookieName, Value: "speaker-cookie"})
	h.status(cStatus)
	if wStatus.Code != http.StatusOK || !strings.Contains(wStatus.Body.String(), `"email":"speaker@example.org"`) ||
		strings.Contains(wStatus.Body.String(), "secret-plan-access-tok") || strings.Contains(wStatus.Body.String(), "secret-plan-refresh-tok") {
		t.Fatalf("unexpected account status or credential disclosure (HTTP %d)", wStatus.Code)
	}

	// 4. Other user is strictly isolated
	cOtherStatus, wOtherStatus := workbenchContext(otherUser, http.MethodGet, "/api/chatgpt-plan", bytes.NewBuffer(nil))
	cOtherStatus.Request.Host = "127.0.0.1:8090"
	cOtherStatus.Request.AddCookie(&http.Cookie{Name: authCookieName, Value: "other-cookie"})
	h.status(cOtherStatus)
	if wOtherStatus.Code != http.StatusOK || strings.Contains(wOtherStatus.Body.String(), "speaker@example.org") || strings.Contains(wOtherStatus.Body.String(), `"connected":true`) {
		t.Fatalf("account isolation violated (HTTP %d)", wOtherStatus.Code)
	}

	// 5. Speaker AI conversation model catalog & bindAssistantChatGPTPlan
	cModels, wModels := workbenchContext(speaker, http.MethodGet, "/api/assistant/models?executor=codex", bytes.NewBuffer(nil))
	assistant.models(cModels)
	var catalog assistantModelCatalog
	if wModels.Code != http.StatusOK || json.Unmarshal(wModels.Body.Bytes(), &catalog) != nil {
		t.Fatalf("invalid speaker catalog response (HTTP %d)", wModels.Code)
	}
	if catalog.Default != "gpt-5.4" || len(catalog.Models) != 2 || catalog.Models[0].ID != "gpt-5.4" || catalog.Models[1].ID != "gpt-5.4-mini" {
		t.Fatalf("expected the connected speaker's two subscription models, got default %q and %d models", catalog.Default, len(catalog.Models))
	}

	// The composer first uses the combined catalog and only asks for a single
	// executor if no models for it were listed. Both paths must agree.
	codexModelIDs := func(user domain.User) []string {
		t.Helper()
		c, w := workbenchContext(user, http.MethodGet, "/api/assistant/models", bytes.NewBuffer(nil))
		assistant.models(c)
		var response assistantModelCatalog
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &response) != nil {
			t.Fatalf("invalid combined catalog (HTTP %d)", w.Code)
		}
		var ids []string
		for _, model := range response.Models {
			if model.Engine == assistantEngineCodex {
				ids = append(ids, model.ID)
			}
		}
		return ids
	}
	if got := codexModelIDs(speaker); !slices.Equal(got, []string{"codex:gpt-5.4", "codex:gpt-5.4-mini"}) {
		t.Fatalf("combined catalog did not list the speaker's subscription models: %v", got)
	}
	if got := codexModelIDs(otherUser); !slices.Equal(got, []string{"codex:other-api-model"}) {
		t.Fatalf("unexpected model catalog for the other speaker: %v", got)
	}

	target := &domain.AssistantExecutionTarget{Pool: domain.ExecutionModeCloud}
	boundUser := speaker
	model := "codex:default"
	cBind, wBind := workbenchContext(speaker, http.MethodPost, "/api/assistant/chat", bytes.NewBufferString("{}"))
	if !bindAssistantChatGPTPlan(cBind, service, &boundUser, target, assistantEngineCodex, &model) {
		t.Fatalf("expected bindAssistantChatGPTPlan to succeed, got %d: %s", wBind.Code, wBind.Body)
	}
	if model != "codex:gpt-5.4" || boundUser.CodexPlanAccessToken != "secret-plan-access-tok" {
		t.Fatalf("unexpected bound model or subscription credential for model %q", model)
	}

	// Model not in account's available models is rejected
	badModel := "codex:gpt-4-forbidden"
	cBadModel, wBadModel := workbenchContext(speaker, http.MethodPost, "/api/assistant/chat", bytes.NewBufferString("{}"))
	if bindAssistantChatGPTPlan(cBadModel, service, &boundUser, target, assistantEngineCodex, &badModel) || wBadModel.Code != http.StatusBadRequest {
		t.Fatalf("expected unavailable model to be rejected with 400, got %d: %s", wBadModel.Code, wBadModel.Body)
	}

	// 6. Disconnect keeps mode=chatgpt_plan and blocks fallback to speaker's API key
	cDisc, wDisc := workbenchContext(speaker, http.MethodDelete, "/api/chatgpt-plan", bytes.NewBuffer(nil))
	cDisc.Request.Host = "127.0.0.1:8090"
	cDisc.Request.Header.Set("Origin", "http://127.0.0.1:8090")
	cDisc.Request.AddCookie(&http.Cookie{Name: authCookieName, Value: "speaker-cookie"})
	h.disconnect(cDisc)
	if wDisc.Code != http.StatusOK || !strings.Contains(wDisc.Body.String(), `"mode":"chatgpt_plan"`) || !strings.Contains(wDisc.Body.String(), `"connected":false`) {
		t.Fatalf("disconnect should keep mode=chatgpt_plan with connected=false: %s", wDisc.Body)
	}
	if got := codexModelIDs(speaker); len(got) != 0 {
		t.Fatalf("disconnected plan advertised %d fallback Codex models", len(got))
	}
	cAfterDisc, wAfterDisc := workbenchContext(speaker, http.MethodPost, "/api/assistant/chat", bytes.NewBufferString("{}"))
	retryModel := "codex:gpt-5.4"
	if bindAssistantChatGPTPlan(cAfterDisc, service, &boundUser, target, assistantEngineCodex, &retryModel) || wAfterDisc.Code != http.StatusBadRequest {
		t.Fatalf("disconnected ModePlan must block turn instead of falling back to API Key: %d %s", wAfterDisc.Code, wAfterDisc.Body)
	}

	// 7. Explicitly switch back to api_key mode
	cMode, wMode := workbenchContext(speaker, http.MethodPut, "/api/chatgpt-plan/mode", bytes.NewBufferString(`{"mode":"api_key"}`))
	cMode.Request.Host = "127.0.0.1:8090"
	cMode.Request.Header.Set("Origin", "http://127.0.0.1:8090")
	cMode.Request.AddCookie(&http.Cookie{Name: authCookieName, Value: "speaker-cookie"})
	h.selectMode(cMode)
	if wMode.Code != http.StatusOK || !strings.Contains(wMode.Body.String(), `"mode":"api_key"`) {
		t.Fatalf("mode switch to api_key failed: %d %s", wMode.Code, wMode.Body)
	}
	cApiTurn, wApiTurn := workbenchContext(speaker, http.MethodPost, "/api/assistant/chat", bytes.NewBufferString("{}"))
	boundUser = speaker
	if !bindAssistantChatGPTPlan(cApiTurn, service, &boundUser, target, assistantEngineCodex, &retryModel) || boundUser.CodexPlanAccessToken != "" {
		t.Fatalf("api_key mode should pass through without a subscription credential (HTTP %d)", wApiTurn.Code)
	}
}

func TestAssistantCodexChatGPTPlanMinimalConversationAndSecretRedaction(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "mcp.json")
	if err := os.WriteFile(config, []byte(`{"mcpServers":{"agentflow_session":{"url":"http://gateway/mcp"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	inv, err := prepareAssistantCodexInvocation(assistantEngineInvocationOpts{
		Bin: "codex", Root: root, Config: config, Prompt: "Reply OK", Model: "gpt-5.4", Effort: "medium", SessionID: "s-plan",
		User: runtime.ProviderCredential{
			APIKey:               "paid-api-key-not-used",
			BaseURL:              "https://custom.example.invalid/v1",
			CodexPlanAccessToken: "secret-plan-token-value",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inv.finish(false) })
	stdinFile, ok := inv.command.Stdin.(*os.File)
	if !ok {
		t.Fatalf("stdin is %T", inv.command.Stdin)
	}
	stdin := bufio.NewReader(stdinFile)
	initRPC := readCodexTestRPC(t, stdin)
	clientInfo, _ := initRPC.Params["clientInfo"].(map[string]any)
	if initRPC.Method != "initialize" || clientInfo["name"] != "LoopForge" || clientInfo["version"] != "0.4.5" {
		t.Fatalf("expected LoopForge clientInfo for ChatGPT plan, got %+v", initRPC.Params)
	}
	inv.translate(`{"id":1,"result":{"userAgent":"codex"}}`)
	_ = readCodexTestRPC(t, stdin) // initialized
	startRPC := readCodexTestRPC(t, stdin)
	if startRPC.Method != "thread/start" || startRPC.Params["model"] != "gpt-5.4" {
		t.Fatalf("unexpected thread/start: %+v", startRPC)
	}
	inv.translate(`{"id":2,"result":{"thread":{"id":"thread-plan-1"}}}`)
	turnRPC := readCodexTestRPC(t, stdin)
	if turnRPC.Method != "turn/start" {
		t.Fatalf("unexpected turn/start: %+v", turnRPC)
	}

	// Verify secret redaction in diagnostics and stream
	user := domain.User{CodexPlanAccessToken: "secret-plan-token-value"}
	diag := sanitizeAssistantDiagnostic("error with secret-plan-token-value in stderr", user, 200)
	if strings.Contains(diag, "secret-plan-token-value") {
		t.Fatalf("CodexPlanAccessToken leaked in diagnostic: %s", diag)
	}
}
