package tracker

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"agentflow/internal/domain"
)

type ciFixture struct {
	latestStatus                                                string
	head, base, merge, mergeParent                              string
	fork, rule, branchCheck, checkSHA                           string
	rulesForbidden                                              string
	status, conclusion, commitStatus, body, event               string
	app                                                         int64
	runAttempt, jobAttempt, patches                             int
	denied, conflict, pushDuringRead, editBeforePatch, newerRun bool
	unprotected, checksDenied                                   bool
	pullReads                                                   int
	defaultBranch                                               string
	draft, merged                                               bool
	readyCalls, mergeCalls                                      int
}

func newCIFixture(t *testing.T) (*ciFixture, *Service, domain.MRCIQuery) {
	t.Helper()
	f := &ciFixture{head: strings.Repeat("a", 40), base: strings.Repeat("b", 40), merge: strings.Repeat("c", 40), fork: "o/r", event: "pull_request", latestStatus: "completed", app: actionsAppID, status: "completed", conclusion: "success", runAttempt: 1, jobAttempt: 1, body: "Human notes\n"}
	f.mergeParent = f.head
	f.checkSHA = f.head
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	s := NewService()
	s.githubAPIBase = server.URL
	q := domain.MRCIQuery{IID: 4, BranchMRQuery: domain.BranchMRQuery{GitToken: "run-token", RemoteProject: "github:o/r", SourceBranch: "feat", TargetBranch: "main"}, HeadSHA: f.head, RequiredChecks: []string{"CI"}}
	return f, s, q
}

func (f *ciFixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer run-token" {
		http.Error(w, "credential missing", 401)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/repos/o/r")
	ref := func(name, sha, repo string) map[string]any {
		return map[string]any{"ref": name, "sha": sha, "repo": map[string]string{"full_name": repo}}
	}
	enc := json.NewEncoder(w)
	switch {
	case p == "/graphql":
		f.readyCalls++
		f.draft = false
		_ = enc.Encode(map[string]any{"data": map[string]any{"markPullRequestReadyForReview": map[string]any{"pullRequest": map[string]bool{"isDraft": false}}}})
	case p == "":
		_ = enc.Encode(map[string]string{"default_branch": f.defaultBranch})
	case p == "/pulls/4/merge" && r.Method == http.MethodPut:
		var in struct {
			SHA    string
			Method string `json:"merge_method"`
		}
		if json.NewDecoder(r.Body).Decode(&in) != nil || in.SHA != f.head || in.Method != "merge" || f.draft {
			http.Error(w, "unpinned merge", http.StatusConflict)
			return
		}
		f.mergeCalls++
		f.merged = true
		_ = enc.Encode(map[string]any{"sha": f.merge, "merged": true})
	case p == "/pulls/4":
		if r.Method == "PATCH" {
			if r.Header.Get("If-Match") != "" {
				http.Error(w, "Bad Request", 400)
				return
			}
			if f.conflict {
				http.Error(w, "edited", 412)
				return
			}
			var in struct{ Body string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			f.body = in.Body
			f.patches++
		} else {
			f.pullReads++
			if f.editBeforePatch && f.pullReads == 2 {
				f.body += " concurrent edit"
			}
		}
		head := f.head
		if f.pushDuringRead && f.pullReads > 1 {
			head = strings.Repeat("d", 40)
		}
		w.Header().Set("ETag", `"rev"`)
		state := "open"
		if f.merged {
			state = "closed"
		}
		_ = enc.Encode(map[string]any{"number": 4, "node_id": "fixture", "state": state, "draft": f.draft, "merged": f.merged, "head": ref("feat", head, f.fork), "base": ref("main", f.base, "o/r"), "merge_commit_sha": f.merge, "mergeable": true, "body": f.body})
	case p == "/git/commits/"+f.merge:
		_ = enc.Encode(map[string]any{"sha": f.merge, "parents": []map[string]string{{"sha": f.base}, {"sha": f.mergeParent}}})
	case p == "/branches/main":
		checks := []map[string]any{}
		contexts := []string{}
		if f.branchCheck != "" {
			contexts = append(contexts, f.branchCheck)
			checks = append(checks, map[string]any{"context": f.branchCheck, "app_id": nil})
		}
		_ = enc.Encode(map[string]any{"name": "main", "commit": map[string]string{"sha": f.base}, "protected": f.branchCheck != "" && !f.unprotected, "protection": map[string]any{"required_status_checks": map[string]any{"enforcement_level": "off", "checks": checks, "contexts": contexts}}})
	case p == "/rules/branches/main":
		if f.rulesForbidden != "" {
			w.WriteHeader(http.StatusForbidden)
			_ = enc.Encode(map[string]string{"message": f.rulesForbidden})
			return
		}
		if f.denied {
			http.Error(w, "not permitted", 403)
			return
		}
		rules := []map[string]any{}
		if f.rule != "" {
			rules = append(rules, map[string]any{"type": "required_status_checks", "parameters": map[string]any{"required_status_checks": []map[string]any{{"context": f.rule, "integration_id": actionsAppID}}}})
		}
		_ = enc.Encode(rules)
	case strings.HasSuffix(p, "/check-runs"):
		if f.checksDenied {
			http.Error(w, "Resource not accessible by personal access token", http.StatusForbidden)
			return
		}
		sha := strings.Split(p, "/")[2]
		runs := []map[string]any{}
		if sha == f.checkSHA {
			runs = append(runs, map[string]any{"id": 45, "name": "CI", "head_sha": sha, "status": f.status, "conclusion": f.conclusion, "app": map[string]int64{"id": f.app}})
		}
		_ = enc.Encode(map[string]any{"check_runs": runs, "total_count": len(runs)})
	case strings.HasSuffix(p, "/status"):
		sha := strings.Split(p, "/")[2]
		statuses := []map[string]any{}
		if sha == f.head && f.commitStatus != "" {
			statuses = append(statuses, map[string]any{"id": 33, "state": f.commitStatus, "context": "CI"})
		}
		_ = enc.Encode(map[string]any{"sha": sha, "statuses": statuses, "total_count": len(statuses)})
	case p == "/actions/jobs/45" || p == "/actions/runs/89/attempts/1/jobs":
		job := map[string]any{"id": 45, "name": "CI", "status": f.status, "conclusion": f.conclusion, "head_sha": f.checkSHA, "run_id": 89, "run_attempt": f.jobAttempt, "steps": []map[string]string{{"name": "Verify build", "conclusion": f.conclusion}}}
		if p == "/actions/jobs/45" {
			_ = enc.Encode(job)
		} else {
			_ = enc.Encode(map[string]any{"total_count": 1, "jobs": []map[string]any{job}})
		}
	case p == "/actions/runs":
		runs := []map[string]any{}
		if r.URL.Query().Get("head_sha") == f.checkSHA {
			runs = append(runs, map[string]any{"id": 89, "run_number": 2, "workflow_id": 77, "head_sha": f.checkSHA, "head_branch": "feat", "run_attempt": f.runAttempt, "event": f.event, "status": f.latestStatus, "repository": map[string]string{"full_name": "o/r"}, "pull_requests": []map[string]any{{"number": 4, "head": ref("feat", f.head, "o/r"), "base": ref("main", f.base, "o/r")}}})
		}
		_ = enc.Encode(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	case p == "/actions/runs/89":
		_ = enc.Encode(map[string]any{"id": 89, "run_number": 2, "workflow_id": 77, "head_sha": f.checkSHA, "head_branch": "feat", "run_attempt": f.runAttempt, "event": f.event, "status": "completed", "repository": map[string]string{"full_name": "o/r"}, "pull_requests": []map[string]any{{"number": 4, "head": ref("feat", f.head, "o/r"), "base": ref("main", f.base, "o/r")}}})
	case p == "/actions/workflows/77/runs":
		runs := []map[string]any{{"id": 89, "workflow_id": 77, "status": f.latestStatus, "run_number": 2, "run_attempt": f.runAttempt, "head_sha": f.checkSHA, "event": f.event, "head_branch": "feat", "pull_requests": []map[string]any{{"number": 4}}}}
		if f.newerRun {
			runs = append(runs, map[string]any{"id": 90, "workflow_id": 77, "run_number": 3, "run_attempt": 1, "head_sha": f.checkSHA, "head_branch": "feat", "event": f.event, "pull_requests": []map[string]any{{"number": 4}}})
		}
		_ = enc.Encode(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	default:
		http.Error(w, "missing route "+p, 404)
	}
}

func TestMRCIInspectsBoundChecksAndPolicies(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		setup      func(*ciFixture, *domain.MRCIQuery)
		wantErr    bool
	}{
		{"fresh head", "passed", func(*ciFixture, *domain.MRCIQuery) {}, false},
		{"base-context checks cannot attest PR code", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { f.event = "pull_request_target" }, false},
		{"fresh candidate", "passed", func(f *ciFixture, q *domain.MRCIQuery) { f.checkSHA = f.merge }, false},
		{"failed step", "failed", func(f *ciFixture, q *domain.MRCIQuery) { f.conclusion = "failure" }, false},
		{"old head", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { q.HeadSHA = f.base }, true},
		{"wrong fork", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { f.fork = "fork/r" }, true},
		{"wrong branch", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { q.TargetBranch = "release" }, true},
		{"merge parent changed", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { f.mergeParent = f.base }, true},
		{"permissions", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { f.denied = true }, true},
		{"absent configured check", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.checkSHA = "" }, false},
		{"another app", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.app = 999 }, false},
		{"spoof via commit status", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.checkSHA = ""; f.commitStatus = "success" }, false},
		{"legacy required status", "passed", func(f *ciFixture, q *domain.MRCIQuery) {
			q.RequiredChecks = nil
			f.branchCheck = "CI"
			f.checkSHA = ""
			f.commitStatus = "success"
		}, false},
		{"same name job and status required", "failed", func(f *ciFixture, q *domain.MRCIQuery) {
			q.RequiredChecks = nil
			f.branchCheck = "CI"
			f.commitStatus = "failure"
		}, false},
		{"new run has not reported jobs", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.newerRun = true }, false},
		{"rerun beginning between job reads", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.latestStatus = "queued" }, false},
		{"new attempt has not reported", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.runAttempt++ }, false},
		{"skipped", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { f.conclusion = "skipped" }, false},
		{"no policy or checks", "no_ci", func(f *ciFixture, q *domain.MRCIQuery) { q.RequiredChecks = nil; f.checkSHA = "" }, false},
		{"optional success only", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { q.RequiredChecks = nil }, false},
		{"ruleset check missing", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.rule = "Other required" }, false},
		{"classic check missing", "pending", func(f *ciFixture, q *domain.MRCIQuery) { f.branchCheck = "Other required" }, false},
		{"push during inspection", "unknown", func(f *ciFixture, q *domain.MRCIQuery) { f.pushDuringRead = true }, true},
		{"unsupported host", "unsupported", func(f *ciFixture, q *domain.MRCIQuery) { q.RemoteProject = "gitlab:gitlab.example.com/o/r" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, q := newCIFixture(t)
			tc.setup(f, &q)
			e, err := s.InspectMRCI(t.Context(), q)
			if e.State != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("state=%s evidence=%+v, err=%v", e.State, e, err)
			}
			if tc.name == "failed step" && (len(e.Checks) != 1 || !strings.Contains(e.Checks[0].Detail, "Verify build") || e.Checks[0].Attempt != 1 || e.Checks[0].URL != "https://github.com/o/r/actions/runs/89/job/45") {
				t.Fatalf("missing failure evidence: %+v", e.Checks)
			}
		})
	}
}

func TestMRCIGitHubRulesetPlanRestriction(t *testing.T) {
	const planRestriction = "Upgrade to GitHub Pro or make this repository public to enable this feature."
	for _, tc := range []struct {
		name, message, branchCheck, state                    string
		configured, stale, newer, push, unprotected, wantErr bool
	}{
		{name: "explicit checks", message: planRestriction, configured: true, state: "passed"},
		{name: "missing configured evidence", message: planRestriction, configured: true, stale: true, state: "pending"},
		{name: "a newer invocation supersedes old green evidence", message: planRestriction, configured: true, newer: true, state: "pending"},
		{name: "push is not PR evidence", message: planRestriction, configured: true, push: true, state: "unknown", wantErr: true},
		{name: "no explicit checks", message: planRestriction, state: "unknown", wantErr: true},
		{name: "protected branch", message: planRestriction, branchCheck: "other", configured: true, state: "unknown", wantErr: true},
		{name: "contradictory protection", message: planRestriction, branchCheck: "other", configured: true, unprotected: true, state: "unknown", wantErr: true},
		{name: "permission denied", message: "Resource not accessible by personal access token", configured: true, state: "unknown", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, s, q := newCIFixture(t)
			f.rulesForbidden, f.branchCheck, f.unprotected = tc.message, tc.branchCheck, tc.unprotected
			f.checksDenied = true
			f.newerRun = tc.newer
			if !tc.configured {
				q.RequiredChecks = nil
			}
			if tc.stale {
				f.checkSHA = strings.Repeat("d", 40)
			}
			if tc.push {
				f.event = "push"
			}
			e, err := s.InspectMRCI(t.Context(), q)
			if e.State != tc.state || (err != nil) != tc.wantErr {
				t.Fatalf("state = %s, evidence = %+v, err = %v", e.State, e, err)
			}
			if !tc.wantErr && !strings.Contains(e.PolicySource, "rulesets unavailable") {
				t.Fatalf("policy source does not identify fallback: %q", e.PolicySource)
			}
		})
	}
}

func TestMRCIBodyPreservesChangesAndIsIdempotent(t *testing.T) {
	f, s, q := newCIFixture(t)
	e, err := s.InspectMRCI(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	f.body += "edited during inspection"
	if err = s.WriteMRCI(t.Context(), q, e); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(f.body, "Human notes\nedited during inspection\n\n"+ciStart) || !strings.Contains(f.body, e.Checks[0].URL) {
		t.Fatal(f.body)
	}
	f.body += "\nFinal notes  \n"
	if err = s.WriteMRCI(t.Context(), q, e); err != nil || f.patches != 1 {
		t.Fatalf("idempotent: %v patches %d", err, f.patches)
	}
	e.Summary = "new summary"
	if err = s.WriteMRCI(t.Context(), q, e); err != nil || f.patches != 2 || !strings.HasSuffix(f.body, "\nFinal notes  \n") {
		t.Fatalf("replace: %v %s", err, f.body)
	}
	f.conflict = true
	e.Summary = "changed again"
	if err = s.WriteMRCI(t.Context(), q, e); err == nil || f.patches != 2 {
		t.Fatalf("conditional conflict: %v %s", err, f.body)
	}
	f.conflict = false
	f.body += ciStart
	if err = s.WriteMRCI(t.Context(), q, e); err == nil || f.patches != 2 {
		t.Fatalf("ambiguous markers: %v %s", err, f.body)
	}
	e.IID++
	if err = s.WriteMRCI(t.Context(), q, e); err == nil {
		t.Fatal("accepted evidence for PR " + strconv.Itoa(e.IID))
	}
}

func TestMRCIBodyDetectsConcurrentEditBeforePatch(t *testing.T) {
	f, s, q := newCIFixture(t)
	e, err := s.InspectMRCI(t.Context(), q)
	if err != nil {
		t.Fatal(err)
	}
	f.pullReads = 0
	f.editBeforePatch = true
	if err = s.WriteMRCI(t.Context(), q, e); err == nil || f.patches != 0 || !strings.Contains(f.body, "concurrent edit") {
		t.Fatalf("edit not preserved: %v %q", err, f.body)
	}
}

func TestMRCIUnrecognizedCheckStateBlocks(t *testing.T) {
	state, _ := ciOutcome([]domain.MRCICheck{{State: "new-provider-state"}}, 1)
	if state != "unknown" {
		t.Fatalf("unrecognized state reported as %s", state)
	}
}

func TestMergeApprovedMRChecksDefaultAndRecoversRemoteMutation(t *testing.T) {
	f, s, q := newCIFixture(t)
	f.defaultBranch, f.draft = "dev", true
	ev, err := s.InspectMRCI(t.Context(), q)
	if err != nil || ev.State != "passed" {
		t.Fatalf("fixture CI: %+v %v", ev, err)
	}
	if _, err := s.MergeApprovedMR(t.Context(), q, ev); !errors.Is(err, domain.ErrMRCIChanged) || f.readyCalls != 0 {
		t.Fatalf("changed remote default advanced delivery: %v", err)
	}
	f.defaultBranch = "main"
	if _, err := s.MergeApprovedMR(t.Context(), q, ev); !errors.Is(err, domain.ErrMRCIMergePending) || f.readyCalls != 1 || f.mergeCalls != 0 {
		t.Fatalf("expected draft transition followed by a fresh check: %v", err)
	}
	f.status, f.conclusion = "in_progress", ""
	if _, err := s.MergeApprovedMR(t.Context(), q, ev); !errors.Is(err, domain.ErrMRCIMergePending) || f.mergeCalls != 0 {
		t.Fatalf("merged while current CI was pending: %v", err)
	}
	f.status, f.conclusion = "completed", "success"
	got, err := s.MergeApprovedMR(t.Context(), q, ev)
	if err != nil || got != f.merge || f.mergeCalls != 1 {
		t.Fatalf("merge: %q %v (calls: %d)", got, err, f.mergeCalls)
	}
	got, err = s.MergeApprovedMR(t.Context(), q, ev)
	if err != nil || got != f.merge || f.mergeCalls != 1 {
		t.Fatalf("recover merge: %q %v (calls: %d)", got, err, f.mergeCalls)
	}
}
