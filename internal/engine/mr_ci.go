package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
	"agentflow/internal/runtime"
)

const ciPoll = 30 * time.Second
const ciTimeout = 2 * time.Hour

func workflowHasMRCI(wf domain.WorkflowDefinition) bool {
	for _, n := range wf.Nodes {
		if n.DeliveryGate == domain.DeliveryGateMRCI {
			return true
		}
	}
	return false
}

func ciMustPass(r domain.Run, id string) bool {
	for _, n := range r.WorkflowSnapshot.Nodes {
		if n.ID == id && n.DeliveryGate == domain.DeliveryGateMRCI {
			nr := r.Nodes[id]
			return nr == nil || nr.MRCI == nil || !nr.MRCI.Passed
		}
	}
	return false
}

func (e *Engine) freezeMRCIPolicies(wf domain.WorkflowDefinition, repositories []domain.RepositoryContext, projectID string) {
	enabled := workflowHasMRCI(wf)
	for i := range repositories {
		rc := &repositories[i]
		rc.MRCIPolicy = nil
		if enabled {
			rc.MRCIPolicy = e.repositoryMRCIPolicy(*rc, projectID)
		}
	}
}

func (e *Engine) repositoryMRCIPolicy(rc domain.RepositoryContext, projectID string) *domain.MRBranchCIPolicy {
	item, ok := e.repo.Repository(rc.RepositoryID)
	if !ok || item.ProjectID != projectID || item.GongfengProjectID != rc.GongfengProjectID {
		return nil
	}
	if policy, ok := item.MRCIPolicies[repositoryBaseBranch(rc)]; ok {
		return &policy
	}
	return nil
}

func (e *Engine) newNodeMRCI(r domain.Run, manual string) *domain.NodeMRCI {
	ci := &domain.NodeMRCI{ManualGate: manual, Deadline: time.Now().UTC().Add(ciTimeout), Repositories: []domain.RepositoryMRCI{}}
	for _, rc := range r.RepositoryContexts() {
		if rc.ReadOnly || rc.AlignOnly {
			continue
		}
		row := domain.RepositoryMRCI{RepositoryID: rc.RepositoryID, Repository: rc.Name, Project: rc.GongfengProjectID, SourceBranch: writableWorkBranch(rc), TargetBranch: repositoryBaseBranch(rc), State: "pending"}
		if policy := rc.MRCIPolicy; policy != nil {
			row.RequiredChecks, row.NoCIReason = policy.RequiredChecks, policy.NoCIReason
			row.MergeAfterApproval = policy.MergeAfterApproval && !r.ExecutionContext.IsEvolutionReplay()
		}
		ci.Repositories = append(ci.Repositories, row)
	}
	return ci
}

// RecheckMRCI schedules a fresh inspection without repeating the role that
// produced the delivery. A revision guard keeps cancellation or rework intact
// when the API and lease owner run in separate processes.
func (e *Engine) RecheckMRCI(runID, nodeID string) error {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	r, ok := e.repo.RunState(runID)
	if !ok {
		return errors.New("run not found")
	}
	n := r.Nodes[nodeID]
	if !isLiveStatus(r.Status) || r.PauseRequested || r.CancelRequested || n == nil || n.Status != "waiting_ci" || n.MRCI == nil {
		return errors.New("该节点当前不可重查 CI")
	}
	// A manual recheck may add required checks to an already waiting gate
	// that started with no policy. It cannot replace checks or add exemptions.
	for i := range n.MRCI.Repositories {
		row := &n.MRCI.Repositories[i]
		if len(row.RequiredChecks) > 0 || row.NoCIReason != "" {
			continue
		}
		rc := ciRepositoryContext(r, *row)
		if rc == nil || rc.ReadOnly || rc.AlignOnly || rc.MRCIPolicy != nil {
			continue
		}
		if policy := e.repositoryMRCIPolicy(*rc, r.ExecutionContext.ProjectID); policy != nil && policy.NoCIReason == "" && len(policy.RequiredChecks) > 0 {
			row.RequiredChecks = policy.RequiredChecks
			row.State, row.Detail = "pending", "已补充仓库必需检查，等待重新核验"
			row.Evidence, row.Writeback = nil, ""
		}
	}
	n.MRCI.PollRetries = 0
	n.MRCI.Revision++
	n.MRCI.Blocked, n.MRCI.Confirm = false, true
	n.MRCI.NextCheckAt, n.MRCI.Deadline = time.Time{}, time.Now().UTC().Add(ciTimeout)
	n.Activity, n.Error = "正在重查 MR CI", ""
	r.Status = "running"
	e.event(&r, nodeID, "gate.ci.recheck", n.Activity)
	if err := e.repo.PutRunAtRevision(r, r.Revision); err != nil {
		return err
	}
	e.publish(runID)
	if e.executes() && !e.isRunSchedulerActive(runID) && !e.workspaceBlocked(r) {
		if _, err := e.acquireLease(r); err == nil {
			e.resume(runID)
		}
	}
	return nil
}

type ciWork struct {
	head, base string
	changed    bool
}

// Both refs come from the run's frozen remote. The worktree may contain
// LOOP-owned reports at the checkout root; use the existing delivery exclusions.
func ciInventoryCommand(rc domain.RepositoryContext) string {
	excluded := make([]string, 0, len(gitwork.ExcludePathspecs))
	for _, p := range gitwork.ExcludePathspecs {
		excluded = append(excluded, shellSingleQuote(p))
	}
	return bindExecutionTarget(`set -eu
remote=`+shellSingleQuote(rc.CloneURL)+`
[ -n "$remote" ] && [ -n "$AGENTFLOW_WORK_BRANCH" ] && [ -n "$AGENTFLOW_BASE_BRANCH" ] || { echo "缺少远端、源或目标分支"; exit 2; }
test "$(git rev-parse --show-prefix)" = "" || { echo "工作目录不是绑定的仓库根"; exit 2; }
dirty=$(git status --porcelain --untracked-files=all -- . `+strings.Join(excluded, " ")+`)
[ -z "$dirty" ] || { echo "有尚未交付的工作区改动"; exit 2; }
baseRef="refs/heads/$AGENTFLOW_BASE_BRANCH"
workRef="refs/heads/$AGENTFLOW_WORK_BRANCH"
refs=$(git ls-remote --refs -- "$remote" "$baseRef" "$workRef")
base=$(printf '%s\n' "$refs" | awk -v ref="$baseRef" '$2 == ref {print $1}')
head=$(printf '%s\n' "$refs" | awk -v ref="$workRef" '$2 == ref {print $1}')
[ -n "$base" ] || { echo "目标分支不存在"; exit 2; }
git cat-file -e "$base^{commit}" 2>/dev/null || git fetch --no-tags -q -- "$remote" "$baseRef"
if [ -n "$head" ]; then
  git cat-file -e "$head^{commit}" 2>/dev/null || git fetch --no-tags -q -- "$remote" "$workRef"
  ahead=$(git rev-list --count "$head" --not "$base")
  [ "$ahead" = 0 ] || [ "$(git rev-parse HEAD)" = "$head" ] || { echo "工作区提交与远端工作分支头不一致"; exit 2; }
else
  ahead=0
fi
git merge-base --is-ancestor HEAD "${head:-$base}" || git merge-base --is-ancestor HEAD "$base" || { echo "存在尚未交付的本地提交"; exit 2; }
printf '%s %s %s\n' "${head:--}" "$base" "$ahead"`, executionTarget{Scope: domain.ExecutionScopeRepositories, Repository: &rc})
}

func ciRepositoryContext(r domain.Run, row domain.RepositoryMRCI) *domain.RepositoryContext {
	for _, c := range r.RepositoryContexts() {
		if c.RepositoryID == row.RepositoryID && c.GongfengProjectID == row.Project && writableWorkBranch(c) == row.SourceBranch && repositoryBaseBranch(c) == row.TargetBranch {
			return &c
		}
	}
	return nil
}

func (e *Engine) ciInventory(ctx context.Context, r domain.Run, nodeID string, row domain.RepositoryMRCI) (ciWork, error) {
	rc := ciRepositoryContext(r, row)
	if rc == nil || rc.CloneURL == "" || row.SourceBranch == "" || row.TargetBranch == "" || row.SourceBranch == row.TargetBranch {
		return ciWork{}, errors.New("仓库缺少可核验的远端或独立工作分支")
	}
	out, err := e.runCIRepositoryCommand(ctx, r, nodeID, ciInventoryCommand(*rc))
	if err != nil {
		return ciWork{}, errors.New(ciInventoryFailure(out))
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(f) != 3 {
		return ciWork{}, errors.New("远端分支核验结果无效")
	}
	p, err := parseMRPending(f[0] + " " + f[2])
	if err != nil || p.Ahead < 0 || !ciSHA(f[1]) || (p.Tip != "-" && !ciSHA(p.Tip)) || (p.Tip == "-" && p.Ahead > 0) {
		return ciWork{}, errors.New("远端分支提交无效")
	}
	return ciWork{p.Tip, f[1], p.Ahead > 0}, nil
}

func (e *Engine) runCIRepositoryCommand(ctx context.Context, r domain.Run, nodeID, command string) (string, error) {
	var out string
	var err error
	if runner := e.defaultExecutionRunner(r); runner != "" {
		out, err = e.dispatchRunnerCommand(ctx, runner, r.ID, nodeID, runnerWorkspaceRel(r, nodeID), command, nil)
	} else {
		var profile domain.SandboxProfile
		if sn := r.WorkflowSnapshot.SandboxSnapshot; sn != nil {
			profile = sn.Profile
		} else {
			var ok bool
			if profile, ok = e.repo.WorkflowSandbox(r.WorkflowSnapshot.SandboxProfileID); !ok {
				return "", errors.New("找不到交付工作区配置")
			}
		}
		req, err := workflowSandboxRequirements(e.repo, r.WorkflowSnapshot)
		if err != nil {
			return "", err
		}
		sb, _, err := e.acquireRunEnvironment(ctx, r, profile, req)
		if err != nil {
			return "", err
		}
		out, err = sb.Exec(ctx, runtime.CommandSpec{Argv: []string{"sh", "-c", command}, Provider: "verification", OwnProcessGroup: true, CredentialBindings: []runtime.CredentialBinding{runtime.BindGit}}, nil)
	}
	return out, err
}

func ciSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}
func ciInventoryFailure(out string) string {
	// Git errors can quote an authenticated remote. Only surface messages
	// emitted by the inventory program; leave transport diagnostics out.
	for _, msg := range []string{"缺少远端、源或目标分支", "工作目录不是绑定的仓库根", "有尚未交付的工作区改动", "目标分支不存在", "存在尚未交付的本地提交", "工作区提交与远端工作分支头不一致"} {
		if strings.Contains(out, msg) {
			return msg
		}
	}
	return "读取工作区或远端工作分支、目标分支失败"
}

func ciQuery(r domain.Run, row domain.RepositoryMRCI, token string) domain.MRCIQuery {
	return domain.MRCIQuery{BranchMRQuery: domain.BranchMRQuery{ProjectID: r.ExecutionContext.ProjectID, ResponsibleUserID: r.ExecutionContext.ResponsibleUserID, RemoteProject: row.Project, SourceBranch: row.SourceBranch, TargetBranch: row.TargetBranch, GitToken: token}, IID: row.IID, HeadSHA: row.HeadSHA, RequiredChecks: row.RequiredChecks}
}

func (e *Engine) inspectCIRepository(ctx context.Context, r domain.Run, nodeID, token string, row *domain.RepositoryMRCI, confirm bool) {
	// Keep the digest for idempotency, but never display a previous commit's
	// evidence as the verdict of an unreadable or changed MR.
	row.Writeback, row.Evidence = "", nil
	checkedWork := row.BaseSHA == "" || confirm
	if checkedWork {
		work, err := e.ciInventory(ctx, r, nodeID, *row)
		if err != nil {
			row.State, row.Detail = "unknown", err.Error()
			return
		}
		row.HeadSHA, row.BaseSHA = work.head, work.base
		if !work.changed && row.IID == 0 {
			row.State, row.Detail, row.Evidence, row.Writeback = "unchanged", "远端工作分支相对当前目标分支无新增提交", nil, ""
			return
		}
	} else if row.State == "unchanged" {
		return
	}
	if row.MergeAfterApproval && e.VerifyMRDefaultBranch != nil {
		if err := e.VerifyMRDefaultBranch(ctx, ciQuery(r, *row, token).BranchMRQuery); err != nil {
			row.State, row.Detail = "unknown", err.Error()
			return
		}
	}
	if e.InspectMRCI == nil || !strings.HasPrefix(row.Project, "github:") {
		row.State, row.Detail = "unsupported", "托管平台未提供可核验的 MR CI 数据"
		return
	}
	q := ciQuery(r, *row, token)
	if row.IID == 0 {
		if e.FindBranchMRsInto == nil {
			row.State, row.Detail = "unsupported", "无法查询远端 MR"
			return
		}
		mrs, err := e.FindBranchMRsInto(q.BranchMRQuery)
		if err != nil {
			row.State, row.Detail = "unknown", "无法以本轮凭据查询交付 MR"
			return
		}
		for _, mr := range mrs {
			st := deliveryMRState(mr)
			if (st == "opened" || st == "merged") && mr.IID > 0 && mr.Project == row.Project && mr.TargetBranch == row.TargetBranch && mr.HeadSHA == row.HeadSHA {
				if row.IID != 0 && mr.IID != row.IID {
					row.IID, row.URL, row.State, row.Detail = 0, "", "unknown", "多个 MR 匹配本次交付"
					return
				}
				row.IID, row.URL = mr.IID, domain.GongfengMRURL(row.Project, mr.IID)
			}
		}
		if row.IID == 0 {
			row.State, row.Detail = "unknown", "未找到包含当前远端工作分支提交且目标分支匹配的 MR"
			return
		}
		q.IID = row.IID
	}
	ev, err := e.InspectMRCI(ctx, q)
	if err != nil {
		if errors.Is(err, domain.ErrMRCIChanged) && !checkedWork {
			invalidateCIEvidence(row)
			return
		}
		row.State, row.Detail = "unknown", "读取 MR CI 检查失败，请核对提交、凭据与托管平台连接后重查"
		if !ciSHA(ev.HeadSHA) || !ciSHA(ev.BaseSHA) {
			return
		}
		ev.State, ev.Summary = row.State, row.Detail
	}
	row.State, row.Detail = ev.State, ev.Summary
	if ev.Repository != row.Project || ev.IID != row.IID || ev.SourceBranch != row.SourceBranch || ev.TargetBranch != row.TargetBranch || !ciSHA(ev.HeadSHA) || ev.HeadSHA != row.HeadSHA || !ciSHA(ev.BaseSHA) || (confirm && ev.BaseSHA != row.BaseSHA) {
		row.State, row.Detail = "unknown", "当前 MR 身份、分支或提交与本次交付不一致，请重查"
		return
	}
	ev.State, ev.Summary = ciVerdict(ev, *row)
	row.State, row.Detail, row.Evidence = ev.State, ev.Summary, &ev
	if ciEvidenceDigest(ev) != row.WrittenDigest {
		row.Writeback = "pending"
	} else {
		row.Writeback = "written"
	}
}

// Apply the frozen policy to evidence already bound to the exact delivery.
func ciVerdict(ev domain.MRCIEvidence, row domain.RepositoryMRCI) (string, string) {
	switch ev.State {
	case "no_ci":
		if len(row.RequiredChecks) != 0 || strings.TrimSpace(row.NoCIReason) == "" || strings.TrimSpace(ev.PolicySource) == "" || len(ev.Checks) != 0 {
			return "unknown", "仓库与目标分支未配置适用的无 CI 豁免"
		}
		return ev.State, ev.Summary + "；无 CI 豁免：" + row.NoCIReason
	case "failed", "unknown", "pending", "unsupported":
		return ev.State, ev.Summary
	case "passed":
		required := map[string]bool{}
		for _, check := range ev.Checks {
			if !check.Required {
				continue
			}
			if check.State != "passed" || check.SHA == "" || (check.SHA != ev.HeadSHA && check.SHA != ev.CandidateSHA) {
				return "unknown", "必需检查缺少当前提交的通过证据"
			}
			required[check.Name] = true
		}
		for _, name := range row.RequiredChecks {
			if !required[name] {
				return "unknown", "缺少已配置的必需检查：" + name
			}
		}
		if len(required) == 0 {
			return "unknown", "缺少可核验的必需检查"
		}
		return ev.State, ev.Summary
	default:
		return "unknown", "无法识别检查状态"
	}
}

// Timestamps change on each fetch, while a job rerun or a new candidate
// invalidates the previous writeback even when the overall verdict is unchanged.
func ciEvidenceDigest(e domain.MRCIEvidence) string {
	e.CheckedAt = time.Time{}
	e.Checks = append([]domain.MRCICheck(nil), e.Checks...)
	sort.SliceStable(e.Checks, func(i, j int) bool {
		a, b := e.Checks[i], e.Checks[j]
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.JobID < b.JobID
	})
	b, _ := json.Marshal(e)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

// A poll has one durable phase: observe all repositories, write the already
// observed verdicts, or confirm them all against the live branches. A worker
// can lose its lease between any two phases.
func (e *Engine) checkNodeMRCI(ctx context.Context, runID string, node domain.WorkflowNode, generation int) {
	unlock := e.lockNodeExec(runID, node.ID)
	defer unlock()
	r, ok := e.repo.RunProgress(runID)
	if !ok || !e.ownsRun(r) || r.Generation != generation || r.PauseRequested || r.CancelRequested {
		return
	}
	n := r.Nodes[node.ID]
	if n == nil || n.Status != "waiting_ci" || n.MRCI == nil || n.MRCI.Blocked {
		return
	}
	ci := n.MRCI
	version, attempt := ci.Revision, n.Attempt
	ctx, cancel := context.WithDeadline(ctx, ci.Deadline)
	defer cancel()
	var activity string
	if time.Now().Before(ci.Deadline) {
		token, _ := e.repo.GitHTTPCredentialForHost(ctx, r.ExecutionContext.ResponsibleUserID, "github.com")
		activity = e.advanceNodeMRCI(ctx, r, node.ID, ci, token.Token)
	}
	if time.Now().After(ci.Deadline) {
		ci.Blocked, ci.Passed = true, false
		activity = "CI 核验超时，等待重查"
	}
	ci.Revision++
	_, _ = e.updateRunAtErr(runID, true, func(live *domain.Run) {
		nr := live.Nodes[node.ID]
		if live.Generation != generation || !e.ownsRun(*live) || live.CancelRequested || live.PauseRequested || nr == nil || nr.Status != "waiting_ci" || nr.Attempt != attempt || nr.MRCI == nil || nr.MRCI.Revision != version {
			return
		}
		changed := activity != nr.Activity
		nr.MRCI, nr.Activity = ci, activity
		switch {
		case ci.Passed:
			nr.Error = ""
			nr.FinishedAt = time.Now().UTC()
			nr.Status = "succeeded"
			e.event(live, node.ID, "gate.ci.passed", activity)
			if ci.ManualGate != "" {
				nr.Status = "waiting_approval"
				if ci.ManualGate == domain.MRCIMergeApprovalGate {
					nr.Activity = "CI 已通过，等待确认合并 PR 并同步默认分支"
				}
				e.event(live, node.ID, "gate.waiting", nr.Activity)
			} else {
				e.event(live, node.ID, "node.succeeded", node.Name+" 已完成")
			}
		case ci.Blocked:
			// Rework and manual rechecks can replace the live checkpoint.
			// Retain the failed delivery evidence with this attempt's artifacts.
			if data, err := json.MarshalIndent(ci, "", "  "); err == nil {
				path := fmt.Sprintf("mr-ci-%d.json", ci.Revision)
				appendArtifact(live, node.ID, attempt, "mr-ci-evidence", path, "application/json", data)
			}
			nr.Error = activity
			e.event(live, node.ID, "gate.ci.blocked", activity)
		case changed:
			e.event(live, node.ID, "gate.ci.waiting", activity)
		}
	})
}

func invalidateCIEvidence(row *domain.RepositoryMRCI) {
	row.Writeback, row.BaseSHA, row.Evidence = "", "", nil
	row.State, row.Detail = "pending", "MR 或提交已变化，等待重新核验当前分支"
}

func (e *Engine) writeCIRepository(ctx context.Context, r domain.Run, row *domain.RepositoryMRCI, token string) bool {
	if ctx.Err() == nil && row.Evidence != nil && e.WriteMRCI != nil {
		err := e.WriteMRCI(ctx, ciQuery(r, *row, token), *row.Evidence)
		if err == nil {
			return true
		}
		if errors.Is(err, domain.ErrMRCIChanged) {
			invalidateCIEvidence(row)
			return false
		}
	}
	row.Writeback, row.Detail = "pending", "CI 证据回填失败，将重试回填"
	return false
}

func (e *Engine) currentCIWrite(run domain.Run, nodeID string, revision int) bool {
	current, err := e.repo.RunWithNodes(run.ID)
	if err != nil || !e.ownsRun(current) || current.Generation != run.Generation || current.CancelRequested || current.PauseRequested {
		return false
	}
	n := current.Nodes[nodeID]
	old := run.Nodes[nodeID]
	return n != nil && old != nil && n.Attempt == old.Attempt && n.Status == "waiting_ci" && n.MRCI != nil && n.MRCI.Revision == revision
}

func (e *Engine) advanceNodeMRCI(ctx context.Context, run domain.Run, nodeID string, ci *domain.NodeMRCI, token string) string {
	ci.NextCheckAt = time.Now().UTC().Add(ciPoll << min(ci.PollRetries, 2))
	if ci.NextCheckAt.After(ci.Deadline) {
		ci.NextCheckAt = ci.Deadline
	}
	if ci.MergeApproved {
		return e.advanceApprovedMRMerge(ctx, run, nodeID, ci, token)
	}
	writing := false
	writeFailed := false
	for i := range ci.Repositories {
		row := &ci.Repositories[i]
		if row.Writeback != "pending" {
			continue
		}
		writing = true
		if ctx.Err() != nil {
			return "等待回填 CI 证据"
		}
		// Recheck ownership immediately before a remote mutation. The host
		// also revalidates the MR identity and updates a single managed block.
		if !e.currentCIWrite(run, nodeID, ci.Revision) {
			return "等待回填 CI 证据"
		}
		if !e.writeCIRepository(ctx, run, row, token) {
			writeFailed = writeFailed || row.Writeback == "pending"
		} else {
			row.Writeback, row.WrittenDigest, row.Detail = "written", ciEvidenceDigest(*row.Evidence), row.Evidence.Summary
		}
	}
	if writing {
		if writeFailed {
			ci.PollRetries = min(ci.PollRetries+1, 2)
			return "CI 证据回填失败，等待重试"
		}
		ci.Confirm = true
		ci.NextCheckAt = time.Time{}
		return "正在确认回填后的仓库状态"
	}

	blocked, pending, needsWrite := false, false, false
	for i := range ci.Repositories {
		if ctx.Err() != nil {
			return "等待核验 CI"
		}
		row := &ci.Repositories[i]
		if row.MergedSHA != "" {
			continue
		}
		e.inspectCIRepository(ctx, run, nodeID, token, row, ci.Confirm)
		needsWrite = needsWrite || row.Writeback == "pending"
		switch row.State {
		case "unchanged", "passed", "no_ci":
		case "pending":
			pending = true
		default:
			blocked = true
		}
	}
	if needsWrite {
		ci.NextCheckAt = time.Time{}
		ci.Confirm = false
		return "等待回填 CI 证据"
	}
	if blocked {
		ci.Blocked = true
		return "CI 门禁未通过，请查看仓库检查详情后重查或退回修复"
	}
	if pending {
		ci.PollRetries = min(ci.PollRetries+1, 2)
		ci.Confirm = false
		return "等待远端 CI 完成"
	}
	if !ci.Confirm && len(ci.Repositories) > 0 {
		ci.Confirm = true
		ci.NextCheckAt = time.Time{}
		return "正在确认各仓库当前状态"
	}
	// The MR body could have changed independently of the CI digest. Check
	// the live managed block at release; a matching body needs no patch.
	for i := range ci.Repositories {
		row := &ci.Repositories[i]
		if row.State == "unchanged" || row.MergedSHA != "" {
			continue
		}
		if !e.currentCIWrite(run, nodeID, ci.Revision) {
			return "等待确认 CI 回填"
		}
		if !e.writeCIRepository(ctx, run, row, token) {
			if row.Writeback == "" {
				ci.NextCheckAt = time.Time{}
				return row.Detail
			}
			return "CI 证据回填失败，等待重试"
		}
	}
	for _, row := range ci.Repositories {
		if row.MergeAfterApproval && row.State == "passed" && row.MergedSHA == "" {
			ci.ManualGate = domain.MRCIMergeApprovalGate
			break
		}
	}
	ci.Passed = true
	return "交付仓库与当前目标分支的 CI 核验完成"
}
