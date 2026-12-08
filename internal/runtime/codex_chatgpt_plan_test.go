package runtime

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"agentflow/internal/domain"
)

func TestCodexPlanBindingPinsProviderAndKeepsTokenOutOfArguments(t *testing.T) {
	command := CommandSpec{
		Argv: []string{"codex", "app-server", "--stdio"}, Provider: "codex",
		CredentialBindings: []CredentialBinding{BindCodex},
	}
	cred := RunCredentials{Codex: ProviderCredential{
		APIKey: "separate-paid-key", BaseURL: "https://example.invalid", CodexPlanAccessToken: "fixture-plan-access",
	}}
	got, err := bindCommand(context.Background(), nil, t.TempDir(), command, cred)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Join(got.Argv, " ")
	for _, flag := range []string{"https://api.openai.com/v1", "supports_websockets=false", "openai_chatgpt_plan"} {
		if !strings.Contains(args, flag) {
			t.Fatalf("missing %s in %v", flag, got.Argv)
		}
	}
	if strings.Contains(args, "fixture-plan-access") || strings.Contains(args, "example.invalid") ||
		!slices.Contains(got.credentialEnvKeys, codexPlanKey) || got.environment[codexPlanKey] != "fixture-plan-access" ||
		got.environment["CODEX_API_KEY"] != "" {
		t.Fatalf("subscription was not isolated: %v", got.Argv)
	}
}

func TestCodexPlanLOOPUsesAppServerInDocker(t *testing.T) {
	ex := domain.ExecutorDefinition{Kind: "codex", Binary: "codex", Args: []string{"exec", "--json", "--skip-git-repo-check"}}
	command, err := (codexProvider{}).Prepare(providerInvocation{
		Executor: ex, Driver: "docker", SOP: true, Prompt: "Reply OK", Options: InvocationOptions{CodexPlanAccessToken: "plan-fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if command.codexSOP == nil || command.Argv[1] != "app-server" || command.codexPlanAccessToken != "plan-fixture" {
		t.Fatalf("expected Docker app-server invocation, got %v", command.Argv)
	}
}

func TestCodexPlanLoopDockerTransport(t *testing.T) {
	image := os.Getenv("LOOPFORGE_TEST_CHATGPT_PLAN_IMAGE")
	if image == "" {
		t.Skip("requires a local LoopForge test image")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	workspace := t.TempDir()
	name := fmt.Sprintf("loopforge-chatgpt-plan-test-%d", time.Now().UnixNano())
	if err := os.WriteFile(filepath.Join(workspace, "mock-codex"), []byte(mockPlanCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	created, err := exec.CommandContext(ctx, "docker", "run", "-d", "--name", name, "--network", "none",
		"--mount", "type=bind,source="+workspace+",target=/workspace",
		"--entrypoint", "/bin/sleep", image, "60").CombinedOutput()
	if err != nil {
		t.Fatalf("create test container: %v: %s", err, created)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	sandbox := &dockerSandbox{name: name, workspace: workspace}
	command, err := (codexProvider{}).Prepare(providerInvocation{
		Executor: domain.ExecutorDefinition{Kind: "codex", Binary: "/workspace/mock-codex", Args: []string{"exec", "--json"}},
		Driver:   "docker", SOP: true, Prompt: "Reply OK", Options: InvocationOptions{CodexPlanAccessToken: "fixture-grant-not-a-real-token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	command.CredentialBindings = []CredentialBinding{BindCodex}
	command, err = bindCommand(ctx, sandbox, workspace, command, RunCredentials{})
	if err != nil {
		t.Fatal(err)
	}
	out, err := sandbox.execOnce(ctx, command, nil)
	if err != nil || !strings.Contains(out, "turn.completed") || !strings.Contains(out, "Reply received") || strings.Contains(out, "fixture-grant-not-a-real-token") {
		t.Fatalf("app-server test failed: %v, %s", err, out)
	}
}

func TestCodexPlanMinimalLoopNodeSimulatedAppServer(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	_ = python
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	workspace := t.TempDir()
	bin := filepath.Join(workspace, "mock-codex")
	if err := os.WriteFile(bin, []byte(mockPlanCodex), 0o755); err != nil {
		t.Fatal(err)
	}
	command, err := (codexProvider{}).Prepare(providerInvocation{
		Executor: domain.ExecutorDefinition{Kind: "codex", Binary: bin, Args: []string{"exec", "--json"}},
		Driver:   "docker", SOP: true, Prompt: "Reply OK",
		Options: InvocationOptions{CodexPlanAccessToken: "fixture-grant-not-a-real-token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	command.CredentialBindings = []CredentialBinding{BindCodex}
	command, err = bindCommand(ctx, nil, workspace, command, RunCredentials{
		Codex: ProviderCredential{APIKey: "paid-api-key-must-stay-unused", BaseURL: "https://example.invalid"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var events []domain.TelemetryEvent
	cmd := exec.CommandContext(ctx, command.Argv[0], command.Argv[1:]...)
	cmd.Dir = workspace
	cmd.Env = os.Environ()
	for k, v := range command.environment {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := runCommand(cmd, func(ev domain.TelemetryEvent) {
		events = append(events, ev)
	}, command)
	if err != nil {
		t.Fatalf("minimal LOOP Codex plan node execution failed: %v\nout=%s", err, out)
	}
	if !strings.Contains(out, "turn.completed") || !strings.Contains(out, "Reply received") {
		t.Fatalf("expected turn.completed and Reply received, got: %s", out)
	}
	eventBlob := fmt.Sprintf("%+v", events)
	if strings.Contains(out, "fixture-grant-not-a-real-token") || strings.Contains(eventBlob, "fixture-grant-not-a-real-token") {
		t.Fatalf("access token leaked into LOOP node output or events: %s", out)
	}
}

func TestCodexAPIKeyModeRemainsUnchanged(t *testing.T) {
	ex := domain.ExecutorDefinition{Kind: "codex", Binary: "codex", Args: []string{"exec", "--json", "--skip-git-repo-check"}}
	command, err := (codexProvider{}).Prepare(providerInvocation{
		Executor: ex, Driver: "docker", SOP: true, Prompt: "Reply via API Key",
		Options: InvocationOptions{CodexContextWindow: 128000},
	})
	if err != nil {
		t.Fatal(err)
	}
	if command.codexSOP != nil || command.Argv[1] != "exec" {
		t.Fatalf("API Key mode should keep codex exec path, got %v", command.Argv)
	}
	command.CredentialBindings = []CredentialBinding{BindCodex}
	got, err := bindCommand(context.Background(), nil, t.TempDir(), command, RunCredentials{
		Codex: ProviderCredential{APIKey: "sk-api-key-123", BaseURL: "https://custom.codex.test/v1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.environment["CODEX_API_KEY"] != "sk-api-key-123" || got.environment[codexPlanKey] != "" {
		t.Fatalf("API Key binding altered: %+v", got.environment)
	}
	joined := strings.Join(got.Argv, " ")
	if !strings.Contains(joined, "https://custom.codex.test/v1") || strings.Contains(joined, "openai_chatgpt_plan") {
		t.Fatalf("API Key custom base_url should remain intact: %s", joined)
	}
}

const mockPlanCodex = `#!/usr/bin/env python3
import json
import os
import sys

assert os.environ["LOOPFORGE_CHATGPT_ACCESS_TOKEN"] == "fixture-grant-not-a-real-token"
assert not os.environ.get("CODEX_API_KEY")
assert "openai_chatgpt_plan" in " ".join(sys.argv)
assert "fixture-grant-not-a-real-token" not in " ".join(sys.argv)
assert sys.argv[1] == "app-server"

def receive(method):
    request = json.loads(sys.stdin.readline())
    assert request["method"] == method, request
    return request

def send(message):
    print(json.dumps(message), flush=True)

request = receive("initialize")
assert request["params"]["clientInfo"]["name"] == "LoopForge"
send({"id": request["id"], "result": {}})
receive("initialized")
request = receive("thread/start")
assert request["params"]["approvalPolicy"]["granular"]["sandbox_approval"] is False
send({"id": request["id"], "result": {"thread": {"id": "fixture-thread"}, "approvalsReviewer": "user", "approvalPolicy": {"granular": {}}}})
request = receive("turn/start")
assert request["params"]["input"][0]["text"] == "Reply OK"
send({"id": request["id"], "result": {}})
send({"method": "item/completed", "params": {"threadId": "fixture-thread", "item": {"id": "reply-1", "type": "agentMessage", "text": "Reply received"}}})
send({"method": "turn/completed", "params": {"threadId": "fixture-thread", "turn": {"status": "completed"}}})
print(os.environ["LOOPFORGE_CHATGPT_ACCESS_TOKEN"], file=sys.stderr)
`
