package httpapi

import (
	"net/http"
	"testing"

	"agentflow/internal/domain"
)

func TestRepositoryCIPolicyFollowsRemoteIdentity(t *testing.T) {
	f := cvBNewHTTPFixture(t)
	if err := f.s.PutProject(domain.Project{ID: "ci-policy", Name: "Acceptance", OwnerID: f.user.ID}); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"id": "ci-repo", "projectId": "ci-policy", "repoUrl": "https://github.com/sample/first", "mrCiPolicies": map[string]any{"main": map[string]any{"noCIReason": "docs only"}}}
	save := func(want bool) {
		t.Helper()
		rec := cvBRequest(t, f, http.MethodPut, "/api/repositories", body, true)
		if rec.Code != 200 {
			t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
		}
		cfg, _ := f.s.Repository("ci-repo")
		if (len(cfg.MRCIPolicies) > 0) != want {
			t.Fatalf("unexpected policies for %s: %+v", cfg.GongfengProjectID, cfg.MRCIPolicies)
		}
	}
	save(true)
	delete(body, "mrCiPolicies")
	save(true)
	body["repoUrl"] = "https://github.com/sample/second"
	save(false)
}
