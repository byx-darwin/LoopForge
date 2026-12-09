package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Keep the version with the private conversation state on its execution host.
// OpenCode 1.x and 2.x cannot safely open the same session database.
const conversationOpenCodeVersionFile = ".loopforge-opencode-version"

func conversationOpenCodeVersion(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, conversationOpenCodeVersionFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	version := NormalizeCLIVersion(string(data))
	if version == "" {
		return "", fmt.Errorf("OpenCode 会话版本记录无效")
	}
	return version, nil
}

func checkConversationOpenCodeVersion(root, version string) error {
	expected, err := conversationOpenCodeVersion(root)
	if err != nil {
		return err
	}
	if expected == "" {
		if version == "" {
			return nil
		}
		return os.WriteFile(filepath.Join(root, conversationOpenCodeVersionFile), []byte(version+"\n"), 0o600)
	}
	return requireConversationOpenCodeVersion(expected, version)
}

func requireConversationOpenCodeVersion(expected, actual string) error {
	wantMajor, _, _ := strings.Cut(expected, ".")
	gotMajor, _, _ := strings.Cut(actual, ".")
	if expected == "" || wantMajor == gotMajor {
		return nil
	}
	if actual == "" {
		return fmt.Errorf("无法确认 OpenCode 版本，会话需要与 %s 同一主版本的 CLI", expected)
	}
	return fmt.Errorf("OpenCode 会话使用 %s，当前 CLI 为 %s，需要同一主版本才能打开会话", expected, actual)
}

func conversationOpenCodeCandidates() []string {
	binary, _ := resolveNativeConversationBinary(AgentCLIOpenCode)
	shared, _ := OnDemandCLIPath(AgentCLIOpenCode)
	var candidates []string
	if binary != "" {
		candidates = append(candidates, binary)
	}
	if shared != "" && shared != binary {
		candidates = append(candidates, shared)
	}
	return candidates
}

func hostConversationOpenCodeVersion(ctx context.Context, sandbox Sandbox, binary string) string {
	if version, _ := cliInstallationVersion(AgentCLIOpenCode, binary); version != "" {
		return version
	}
	native, _ := unwrapSandbox(sandbox).(*processSandbox)
	return probeHostCLIVersion(ctx, native, CommandSpec{Provider: AgentCLIOpenCode, Argv: []string{binary}})
}

func (s *dockerSandbox) prepareConversationOpenCode(ctx context.Context, root string, setupArgs []string) (string, error) {
	expected, err := conversationOpenCodeVersion(root)
	if err != nil {
		return "", err
	}
	candidates := conversationOpenCodeCandidates()
	if expected == "" && len(candidates) > 0 {
		// Existing conversations predate the version file. Use the platform's
		// actual resolver as their initial compatibility requirement.
		expected = hostConversationOpenCodeVersion(ctx, nil, candidates[0])
	}
	for _, candidate := range candidates {
		version := s.probeCLIVersion(ctx, AgentCLIOpenCode, candidate)
		if version != "" && requireConversationOpenCodeVersion(expected, version) == nil {
			return candidate, checkConversationOpenCodeVersion(root, version)
		}
	}
	args := []string{"exec", "--workdir", "/"}
	args = append(args, s.toolchainExecEnv()...)
	args = append(args, s.name, "sh", "-lc", dockerCLISharedPathSetup+toolchainPathSetup+dockerCLIProbe, "loopforge-opencode-path", "opencode")
	if output, err := exec.CommandContext(ctx, "docker", args...).Output(); err == nil {
		candidate := strings.TrimSpace(string(output))
		if filepath.IsAbs(candidate) && !strings.ContainsAny(candidate, "\r\n\x00") {
			version := s.probeCLIVersion(ctx, AgentCLIOpenCode, candidate)
			if version != "" && requireConversationOpenCodeVersion(expected, version) == nil {
				return candidate, checkConversationOpenCodeVersion(root, version)
			}
		}
	} else if !isDockerCLIMissing(err) {
		return "", fmt.Errorf("探测工作区 OpenCode 失败：%w", err)
	}

	// Use a version-specific installation so other workflows sharing the
	// container keep their existing CLI. Only official npm packages are used.
	pkg := onDemandCLICatalog()[AgentCLIOpenCode].Package
	dir := "/opt/loopforge/conversation-cli/opencode"
	if expected != "" {
		major, _, _ := strings.Cut(expected, ".")
		if major != "1" {
			pkg = "@opencode/cli"
		}
		pkg += "@" + expected
		dir += "-" + expected
	}
	candidate := dir + "/node_modules/.bin/opencode"
	version := s.probeCLIVersion(ctx, AgentCLIOpenCode, candidate)
	if version == "" || requireConversationOpenCodeVersion(expected, version) != nil {
		const install = `set -eu
npm install --no-audit --no-fund --prefix "$1" "$2"
`
		output, err := exec.CommandContext(ctx, "docker", append(setupArgs, install, "loopforge-opencode-install", dir, pkg)...).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("准备兼容的 OpenCode %s 失败：%w: %s", pkg, err, conversationSetupOutput(output))
		}
		version = s.probeCLIVersion(ctx, AgentCLIOpenCode, candidate)
	}
	if version == "" {
		return "", fmt.Errorf("无法确认工作区 OpenCode 版本")
	}
	if err := requireConversationOpenCodeVersion(expected, version); err != nil {
		return "", err
	}
	return candidate, checkConversationOpenCodeVersion(root, version)
}
