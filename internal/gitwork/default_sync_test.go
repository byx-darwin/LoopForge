package gitwork

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncDefaultCheckoutFastForwardsAndProtectsLocalChanges(t *testing.T) {
	remote := t.TempDir()
	checkout := filepath.Join(t.TempDir(), "checkout")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := C(t.Context(), dir, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.test"}, args...)...)
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(out)
	}
	git(remote, "init", "-qb", "dev")
	git(remote, "commit", "--allow-empty", "-qm", "initial")
	git(remote, "clone", "-q", remote, checkout)
	git(remote, "commit", "--allow-empty", "-qm", "merged")
	landed := git(remote, "rev-parse", "HEAD")
	if err := SyncDefaultCheckout(t.Context(), checkout, remote, "dev", landed); err != nil {
		t.Fatal(err)
	}
	if got := git(checkout, "rev-parse", "HEAD"); got != landed {
		t.Fatalf("local HEAD %s, want %s", got, landed)
	}
	if err := os.WriteFile(filepath.Join(checkout, "untracked"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	git(remote, "commit", "--allow-empty", "-qm", "next")
	if err := SyncDefaultCheckout(t.Context(), checkout, remote, "dev", git(remote, "rev-parse", "HEAD")); err == nil {
		t.Fatal("sync accepted a dirty checkout")
	}
	if got := git(checkout, "rev-parse", "HEAD"); got != landed {
		t.Fatalf("sync changed dirty checkout to %s", got)
	}
}
