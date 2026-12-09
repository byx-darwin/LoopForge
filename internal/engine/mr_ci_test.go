package engine

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/repo"
	"agentflow/internal/runtime"
)

func ciTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestMRCIGateRecoveryAndWriteback(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	wf := domain.WorkflowDefinition{ID: "ci-workflow", Name: "ci", SandboxProfileID: "test-native", Nodes: []domain.WorkflowNode{{ID: "delivery", Type: "script", Name: "deliver", Script: "echo delivered", ScriptLanguage: "shell", DeliveryGate: "mr-ci", MaxAttempts: 1}}}
	if err := s.PutWorkflow(wf); err != nil {
		t.Fatal(err)
	}
	var repos []domain.RepositoryContext
	var head, base string
	for _, name := range []string{"service", "unchanged"} {
		dir := t.TempDir()
		ciTestGit(t, dir, "init", "-qb", "main")
		ciTestGit(t, dir, "commit", "--allow-empty", "-qm", "base")
		if name == "service" {
			base = ciTestGit(t, dir, "rev-parse", "HEAD")
			ciTestGit(t, dir, "checkout", "-qb", "work")
			ciTestGit(t, dir, "commit", "--allow-empty", "-qm", "preexisting work")
			head = ciTestGit(t, dir, "rev-parse", "HEAD")
			ciTestGit(t, dir, "checkout", "-q", "main")
		}
		repos = append(repos, domain.RepositoryContext{RepositoryID: name, Name: name, CloneURL: dir, WorkBranch: "work", BaseBranch: "main", GongfengProjectID: "github:org/" + name, RequireExistingWorkBranch: name == "service"})
	}
	var state atomic.Value
	state.Store("pending")
	var failWrite atomic.Bool
	var writes atomic.Int32
	workspace := filepath.Join(t.TempDir(), "worker")
	newWorker := func(id string) *Engine {
		e := New(s, runtime.NewManager(workspace))
		e.ConfigureExecution(id, "test-host", 30*time.Second, true)
		e.FindBranchMRsInto = func(q domain.BranchMRQuery) ([]domain.DeliveryMR, error) {
			if q.RemoteProject != "github:org/service" {
				t.Errorf("lookup for %s", q.RemoteProject)
			}
			return []domain.DeliveryMR{{Project: q.RemoteProject, IID: 12, State: "opened", HeadSHA: head, TargetBranch: "main"}}, nil
		}
		e.InspectMRCI = func(ctx context.Context, q domain.MRCIQuery) (domain.MRCIEvidence, error) {
			st := state.Load().(string)
			return domain.MRCIEvidence{Repository: q.RemoteProject, IID: q.IID, HeadSHA: head, BaseSHA: base, SourceBranch: "work", TargetBranch: "main", State: st, CheckedAt: time.Now().UTC(), Checks: []domain.MRCICheck{{Name: "unit", State: st, SHA: head, Required: true}}}, nil
		}
		e.WriteMRCI = func(_ context.Context, q domain.MRCIQuery, ev domain.MRCIEvidence) error {
			if q.IID != 12 || q.HeadSHA != head || ev.HeadSHA != head {
				t.Errorf("incorrect write target: %+v", q)
			}
			writes.Add(1)
			if failWrite.Load() {
				return errors.New("transport unavailable")
			}
			return nil
		}
		return e
	}
	e := newWorker("one")
	r, err := e.StartWithRepositoriesContext(wf.ID, "", repos, domain.TelemetryContext{})
	if err != nil {
		t.Fatal(err)
	}
	wait := func(want string) domain.Run {
		t.Helper()
		var got domain.Run
		for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); {
			got, _ = s.RunState(r.ID)
			n := got.Nodes["delivery"]
			if n != nil && n.Activity == want {
				return got
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("want %q got %+v; ci=%+v", want, got.Nodes["delivery"], got.Nodes["delivery"].MRCI)
		return got
	}
	wait("等待远端 CI 完成")
	if err := e.Pause(r.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s, r.ID, "waiting")
	if err := e.ResumePaused(r.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := e.Drain(context.Background()); err != nil {
		t.Fatal(err)
	}
	e = newWorker("two")
	if ids := e.ResumeInterruptedRuns(); len(ids) != 1 {
		t.Fatalf("recovered %v", ids)
	}
	state.Store("failed")
	if err := e.RecheckMRCI(r.ID, "delivery"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s, r.ID, "waiting")
	failed, _ := s.RunState(r.ID)
	if m := failed.Nodes["delivery"].MRCI; !m.Blocked || m.Repositories[0].State != "failed" || m.Repositories[1].State != "unchanged" {
		t.Fatalf("%+v", m)
	}
	if err := e.Approve(r.ID, "delivery", ""); err == nil {
		t.Fatal("approved failed CI")
	}
	state.Store("passed")
	failWrite.Store(true)
	if err := e.RecheckMRCI(r.ID, "delivery"); err != nil {
		t.Fatal(err)
	}
	wait("CI 证据回填失败，等待重试")
	failWrite.Store(false)
	if err := e.RecheckMRCI(r.ID, "delivery"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s, r.ID, "succeeded")
	final, _ := s.RunState(r.ID)
	n := final.Nodes["delivery"]
	if n.Attempt != 1 || !n.MRCI.Passed || n.MRCI.Repositories[0].Writeback != "written" || writes.Load() != 5 {
		t.Fatalf("attempt=%d ci=%+v writes=%d", n.Attempt, n.MRCI, writes.Load())
	}
	archived := false
	for _, art := range final.Artifacts {
		if art.Name == "mr-ci-evidence" && strings.Contains(art.Content, `"state": "failed"`) {
			archived = true
		}
	}
	if !archived {
		t.Fatal("lost prior failure evidence after recheck")
	}
	got := e.deliveryMRsFromRun(final)
	if len(got) != 1 || got[0].IID != 12 || got[0].CI == nil || got[0].CI.State != "passed" {
		t.Fatalf("issue delivery %+v", got)
	}
}

func TestMRCIInventoryRequiresCurrentWorkAndBase(t *testing.T) {
	dir := t.TempDir()
	ciTestGit(t, dir, "init", "-qb", "main")
	ciTestGit(t, dir, "commit", "--allow-empty", "-qm", "base")
	checkout := filepath.Join(t.TempDir(), "checkout")
	ciTestGit(t, dir, "clone", "-q", dir, checkout)
	rc := domain.RepositoryContext{CloneURL: dir, WorkBranch: "work", BaseBranch: "main"}
	cmd := func() (string, error) {
		c := exec.Command("sh", "-c", ciInventoryCommand(rc))
		c.Dir = checkout
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := cmd(); err != nil || !strings.HasSuffix(out, " 0") {
		t.Fatalf("unchanged %s %v", out, err)
	}
	ciTestGit(t, checkout, "checkout", "-qb", "work")
	ciTestGit(t, checkout, "commit", "--allow-empty", "-qm", "unpushed")
	if _, err := cmd(); err == nil {
		t.Fatal("local commit treated as no change")
	}
	ciTestGit(t, checkout, "push", "-q", "origin", "work")
	if out, err := cmd(); err != nil || !strings.HasSuffix(out, " 1") {
		t.Fatalf("pushed %s %v", out, err)
	}
	ciTestGit(t, dir, "merge", "--ff-only", "work")
	if out, err := cmd(); err != nil || !strings.HasSuffix(out, " 0") {
		t.Fatalf("fresh base %s %v", out, err)
	}
}

func TestMRCIEvidenceIsBoundToActualDelivery(t *testing.T) {
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	ev := domain.MRCIEvidence{State: "passed", Repository: "github:org/r", IID: 8, SourceBranch: "fix", TargetBranch: "release", HeadSHA: head, BaseSHA: base, PolicySource: "verified host rules"}
	e := &Engine{InspectMRCI: func(context.Context, domain.MRCIQuery) (domain.MRCIEvidence, error) { return ev, nil }}
	inspect := func(required []string, reason string) domain.RepositoryMRCI {
		row := domain.RepositoryMRCI{Project: "github:org/r", IID: 8, HeadSHA: head, BaseSHA: base, SourceBranch: "fix", TargetBranch: "release", RequiredChecks: required, NoCIReason: reason}
		e.inspectCIRepository(context.Background(), domain.Run{}, "delivery", "", &row, false)
		return row
	}
	if got := inspect(nil, ""); got.State != "unknown" {
		t.Fatalf("accepted zero checks: %+v", got)
	}
	ev.Checks = []domain.MRCICheck{{Name: "unit", State: "passed", Required: true, SHA: strings.Repeat("c", 40)}}
	if got := inspect([]string{"unit"}, ""); got.State != "unknown" {
		t.Fatalf("accepted stale check: %+v", got)
	}
	ev.Checks[0].SHA = head
	if got := inspect([]string{"unit", "lint"}, ""); got.State != "unknown" {
		t.Fatalf("accepted missing check: %+v", got)
	}
	ev.State, ev.Checks = "no_ci", nil
	if got := inspect(nil, ""); got.State != "unknown" || got.Evidence.State != "unknown" || got.Writeback != "pending" {
		t.Fatalf("accepted unconfigured waiver: %+v", got)
	}
	if got := inspect(nil, "docs repository"); got.State != "no_ci" || !strings.Contains(got.Evidence.Summary, "docs repository") {
		t.Fatalf("lost explicit waiver: %+v", got)
	}
	ev.IID = 9
	if got := inspect(nil, "docs repository"); got.State != "unknown" || got.Evidence != nil || got.Writeback != "" {
		t.Fatalf("accepted different PR: %+v", got)
	}
}

func TestMRCIDeadlineAndCancellation(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s, runtime.NewManager(t.TempDir()))
	wf := domain.WorkflowDefinition{ID: "ci-cancel", Name: "ci", Nodes: []domain.WorkflowNode{{ID: "mr", Type: "script", Name: "MR", DeliveryGate: "mr-ci", Script: "false"}}}
	r := domain.Run{ID: "waiting-ci-expired", Status: "running", WorkflowID: wf.ID, WorkflowSnapshot: wf, Nodes: map[string]*domain.NodeRun{"mr": {NodeID: "mr", Status: "waiting_ci", Attempt: 1, MRCI: &domain.NodeMRCI{Deadline: time.Now().UTC().Add(-time.Second)}}}}
	if err := s.PutRun(r); err != nil {
		t.Fatal(err)
	}
	acquired, err := e.acquireLease(r)
	if err != nil {
		t.Fatal(err)
	}
	e.checkNodeMRCI(context.Background(), r.ID, wf.Nodes[0], acquired.Generation)
	r, _ = s.RunState(r.ID)
	if !r.Nodes["mr"].MRCI.Blocked || !strings.Contains(r.Nodes["mr"].Error, "超时") {
		t.Fatalf("%+v", r.Nodes["mr"])
	}
	if err := e.Cancel(r.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, s, r.ID, "cancelled")
	final, _ := s.RunState(r.ID)
	if n := final.Nodes["mr"]; n.Status != "cancelled" || n.Attempt != 1 {
		t.Fatalf("%+v", n)
	}
	if err := e.RecheckMRCI(r.ID, "mr"); err == nil {
		t.Fatal("cancelled gate reactivated")
	}
}

func TestMRCIPolicySnapshotIsTrustedAndBranchScoped(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.PutProject(domain.Project{ID: "p", Name: "p"}); err != nil {
		t.Fatal(err)
	}
	item := domain.Repository{ID: "r", Name: "r", ProjectID: "p", Provider: "github", GongfengProjectID: "github:acme/r", DefaultBranch: "main", MRCIPolicies: map[string]domain.MRBranchCIPolicy{"main": {RequiredChecks: []string{"lint"}}}}
	if err := s.PutRepository(item); err != nil {
		t.Fatal(err)
	}
	e := New(s, runtime.NewManager(t.TempDir()))
	wf := domain.WorkflowDefinition{Nodes: []domain.WorkflowNode{{ID: "mr", Type: "agent", DeliveryGate: "mr-ci"}}}
	repos := []domain.RepositoryContext{{RepositoryID: "r", GongfengProjectID: item.GongfengProjectID, WorkBranch: "work", BaseBranch: "main", MRCIPolicy: &domain.MRBranchCIPolicy{NoCIReason: "untrusted"}}}
	e.freezeMRCIPolicies(wf, repos, "p")
	item.MRCIPolicies["main"] = domain.MRBranchCIPolicy{NoCIReason: "after admission"}
	if err := s.PutRepository(item); err != nil {
		t.Fatal(err)
	}
	row := e.newNodeMRCI(domain.Run{Repositories: repos}, "").Repositories[0]
	if len(row.RequiredChecks) != 1 || row.RequiredChecks[0] != "lint" || row.NoCIReason != "" {
		t.Fatalf("%+v", row)
	}
	repos[0].BaseBranch = "release"
	e.freezeMRCIPolicies(wf, repos, "p")
	if repos[0].MRCIPolicy != nil {
		t.Fatal("main's policy leaked into release")
	}
}

func TestMRCIRecheckAdoptsOnlyNewRequiredChecksForMatchingDelivery(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s, runtime.NewManager(t.TempDir()))
	e.ConfigureExecution("api", "host", time.Minute, false)
	if err := s.PutProject(domain.Project{ID: "p", Name: "p"}); err != nil {
		t.Fatal(err)
	}
	const remote = "github:acme/r"
	if err := s.PutRepository(domain.Repository{ID: "r", Name: "r", ProjectID: "p", Provider: "github", GongfengProjectID: remote, DefaultBranch: "main", MRCIPolicies: map[string]domain.MRBranchCIPolicy{
		"main": {RequiredChecks: []string{"build", "msrv"}}, "dev": {NoCIReason: "configured later"},
	}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, project, target, rowSource string
		frozen                           *domain.MRBranchCIPolicy
		want                             []string
	}{
		{name: "existing run", project: "p", target: "main", rowSource: "work", want: []string{"build", "msrv"}},
		{name: "frozen checks", project: "p", target: "main", rowSource: "work", frozen: &domain.MRBranchCIPolicy{RequiredChecks: []string{"lint"}}, want: []string{"lint"}},
		{name: "missing repository project", project: "other", target: "main", rowSource: "work"},
		{name: "wrong source", project: "p", target: "main", rowSource: "other"},
		{name: "new exemption", project: "p", target: "dev", rowSource: "work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := domain.Run{ID: "recheck-" + tc.name, Status: "waiting",
				ExecutionContext: domain.TelemetryContext{ProjectID: tc.project},
				Repositories:     []domain.RepositoryContext{{RepositoryID: "r", GongfengProjectID: remote, WorkBranch: "work", BaseBranch: tc.target, MRCIPolicy: tc.frozen}},
			}
			ci := e.newNodeMRCI(r, "")
			ci.Blocked, ci.Revision = true, 3
			ci.Repositories[0].SourceBranch = tc.rowSource
			r.Nodes = map[string]*domain.NodeRun{"mr": {NodeID: "mr", Status: "waiting_ci", Attempt: 2, MRCI: ci}}
			if err := s.PutRun(r); err != nil {
				t.Fatal(err)
			}
			if err := e.RecheckMRCI(r.ID, "mr"); err != nil {
				t.Fatal(err)
			}
			got, _ := s.RunState(r.ID)
			n := got.Nodes["mr"]
			row := n.MRCI.Repositories[0]
			if !slices.Equal(row.RequiredChecks, tc.want) || row.NoCIReason != "" || n.Attempt != 2 || n.MRCI.Revision != 4 {
				t.Fatalf("node=%+v, row=%+v", n, row)
			}
		})
	}
}

func TestMRCIApprovalReturnsToFreshCICheckpoint(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	e := New(s, runtime.NewManager(t.TempDir()))
	e.ConfigureExecution("api", "host", time.Minute, false)
	wf := domain.WorkflowDefinition{ID: "approval-ci", Nodes: []domain.WorkflowNode{{ID: "mr", Type: "agent", DeliveryGate: "mr-ci"}}}
	r := domain.Run{ID: "manual-after-ci", Status: "waiting", WorkflowID: wf.ID, WorkflowSnapshot: wf, Nodes: map[string]*domain.NodeRun{"mr": {NodeID: "mr", Status: "waiting_approval", Attempt: 2, MRCI: &domain.NodeMRCI{ManualGate: "owner", Passed: true, Revision: 3}}}}
	if err := s.PutRun(r); err != nil {
		t.Fatal(err)
	}
	if err := e.Approve(r.ID, "mr", "reviewed"); err != nil {
		t.Fatal(err)
	}
	got, _ := s.RunState(r.ID)
	n := got.Nodes["mr"]
	if n.Status != "waiting_ci" || n.Attempt != 2 || n.MRCI.Passed || n.MRCI.ManualGate != "" || !n.MRCI.Confirm || n.MRCI.Revision != 4 {
		t.Fatalf("%+v %+v", n, n.MRCI)
	}
}

func TestMRCIDeliveryGateValidation(t *testing.T) {
	for _, tc := range []struct {
		id, typ, gate string
		valid         bool
	}{
		{"mr", "agent", "mr-ci", true}, {"mr", "script", "mr-ci", true}, {"mr", "command", "mr-ci", true},
		{"mr", "agent", "", true}, {"mr", "agent", "typo", false}, {"mr", "approval", "mr-ci", false},
		{domain.PreviewBuildNodeID, "agent", "mr-ci", false}, {domain.PreviewBuildNodeID, "script", "mr-ci", false},
	} {
		err := domain.ValidateDeliveryGates(domain.WorkflowDefinition{Nodes: []domain.WorkflowNode{{ID: tc.id, Type: tc.typ, DeliveryGate: tc.gate}}})
		if (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}

func TestMRCIChangedWritebackReturnsToInventory(t *testing.T) {
	r := domain.RepositoryMRCI{IID: 1, HeadSHA: "pinned", BaseSHA: "stale", Writeback: "pending", Evidence: &domain.MRCIEvidence{}}
	e := &Engine{WriteMRCI: func(context.Context, domain.MRCIQuery, domain.MRCIEvidence) error { return domain.ErrMRCIChanged }}
	if e.writeCIRepository(context.Background(), domain.Run{}, &r, "") || r.Writeback != "" || r.BaseSHA != "" || r.Evidence != nil || r.IID != 1 || r.State != "pending" {
		t.Fatalf("%+v", r)
	}
}

func TestMRCIMergeApprovalPinsEvidence(t *testing.T) {
	s, err := repo.OpenTest()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e := New(s, runtime.NewManager(t.TempDir()))
	head, base := strings.Repeat("a", 40), strings.Repeat("b", 40)
	wf := domain.WorkflowDefinition{ID: "merge-approved", Nodes: []domain.WorkflowNode{{ID: "mr", Type: "agent", DeliveryGate: "mr-ci"}}}
	run := domain.Run{ID: "approve-exact-merge", Status: "waiting", WorkflowID: wf.ID, WorkflowSnapshot: wf, Nodes: map[string]*domain.NodeRun{"mr": {
		NodeID: "mr", Status: "waiting_approval", MRCI: &domain.NodeMRCI{Passed: true, Revision: 4, ManualGate: domain.MRCIMergeApprovalGate, Repositories: []domain.RepositoryMRCI{{
			MergeAfterApproval: true, State: "passed", HeadSHA: head, BaseSHA: base, Evidence: &domain.MRCIEvidence{HeadSHA: head, BaseSHA: base, State: "passed"},
		}}},
	}}}
	if err := s.PutRun(run); err != nil {
		t.Fatal(err)
	}
	if err := e.Approve(run.ID, "mr", "generic approval"); err == nil {
		t.Fatal("generic approval must not authorize a remote merge")
	}
	revision := 3
	expected := NodeExpectation{NodeID: "mr", Status: "waiting_approval", MRCIRevision: &revision}
	if err := e.Approve(run.ID, "mr", "old approval", expected); err == nil {
		t.Fatal("stale approval must not authorize a remote merge")
	}
	revision = 4
	if err := e.Approve(run.ID, "mr", "confirm", expected); err != nil {
		t.Fatal(err)
	}
	stored, _ := s.RunState(run.ID)
	step := stored.Nodes["mr"]
	if step.Status != "waiting_ci" || !step.MRCI.MergeApproved || step.MRCI.Repositories[0].Evidence.HeadSHA != head {
		t.Fatalf("approval did not persist the merge and pin its exact evidence: %+v", step.MRCI)
	}
}
