package runtime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConversationOpenCodeVersionRejectsDifferentMajor(t *testing.T) {
	root := t.TempDir()
	if err := checkConversationOpenCodeVersion(root, "2.4.6"); err != nil {
		t.Fatal(err)
	}
	if err := checkConversationOpenCodeVersion(root, "1.19.6"); err == nil || !strings.Contains(err.Error(), "2.4.6") {
		t.Fatalf("version mismatch should be reported before opening the session: %v", err)
	}
	if err := checkConversationOpenCodeVersion(root, ""); err == nil {
		t.Fatal("unverified CLI must not open the versioned session")
	}
	if err := checkConversationOpenCodeVersion(root, "2.4.7"); err != nil {
		t.Fatal(err)
	}
}

func TestDockerConversationOpenCodePreparesBeforeProbingAndInstallsMatchingVersion(t *testing.T) {
	root := t.TempDir()
	if err := checkConversationOpenCodeVersion(root, "2.4.6"); err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AGENTFLOW_OPENCODE_BIN", "")
	t.Setenv("AGENTFLOW_RUNTIME_CLI_DIR", t.TempDir())
	t.Setenv("AGENTFLOW_MANAGED_CLI_ROOT", "")
	t.Setenv("TEST_OPENCODE_SETUP", filepath.Join(root, "setup.completed"))
	t.Setenv("TEST_OPENCODE_INSTALL", filepath.Join(root, "install.completed"))
	t.Setenv("TEST_OPENCODE_EARLY_PROBE", filepath.Join(root, "probe.before.setup"))
	script := `#!/bin/sh
set -eu
case " $* " in
  *" inspect "*) printf '%064d\n' 1 ;;
  *" id -u; id -g "*) printf '1000\n1000\n' ;;
  *" loopforge-cli-setup "*) touch "$TEST_OPENCODE_SETUP" ;;
  *" loopforge-cli-version "*)
    if ! test -f "$TEST_OPENCODE_SETUP"; then
      touch "$TEST_OPENCODE_EARLY_PROBE"
      exit 2
    fi
    case " $* " in
      *" /opt/loopforge/conversation-cli/opencode-2.4.6/node_modules/.bin/opencode "*)
        test -f "$TEST_OPENCODE_INSTALL"
        printf 'opencode v2.4.6\n' ;;
      *" /image/bin/opencode "*) printf '1.19.6\n' ;;
      *) exit 127 ;;
    esac ;;
  *" loopforge-opencode-path "*) printf '/image/bin/opencode\n' ;;
  *" loopforge-opencode-install "*)
    test -f "$TEST_OPENCODE_SETUP"
    case " $* " in
      *" /opt/loopforge/conversation-cli/opencode-2.4.6 @opencode/cli@2.4.6 "*) touch "$TEST_OPENCODE_INSTALL" ;;
      *) exit 2 ;;
    esac ;;
  *) exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(shimDir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sandbox := &dockerSandbox{name: "fixture"}
	path, err := sandbox.ensureDockerCLI(t.Context(), AgentCLIOpenCode, filepath.Join(root, "home"), root)
	const want = "/opt/loopforge/conversation-cli/opencode-2.4.6/node_modules/.bin/opencode"
	if err != nil || path != want {
		t.Fatalf("workspace binary = %q, %v, want %q", path, err, want)
	}
	if _, err := os.Stat(filepath.Join(root, "probe.before.setup")); !os.IsNotExist(err) {
		t.Fatalf("version probe ran before workspace prerequisites were ready: %v", err)
	}
}

func TestConversationOpenCodeCandidatesPreferActualHostResolution(t *testing.T) {
	dir := t.TempDir()
	mounted := filepath.Join(dir, "opencode/current/node_modules/.bin/opencode")
	explicit := filepath.Join(dir, "explicit-opencode")
	for _, binary := range []string{mounted, explicit} {
		if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binary, []byte("#!/bin/sh\necho 2.4.6\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AGENTFLOW_RUNTIME_CLI_DIR", dir)
	t.Setenv("AGENTFLOW_OPENCODE_BIN", explicit)
	candidates := conversationOpenCodeCandidates()
	if len(candidates) != 2 || candidates[0] != explicit || candidates[1] != mounted {
		t.Fatalf("expected actual host binary followed by the mounted fallback, got %v", candidates)
	}
}
