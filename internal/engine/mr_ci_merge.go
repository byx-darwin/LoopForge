package engine

import (
	"context"
	"errors"
	"slices"
	"time"

	"agentflow/internal/domain"
	"agentflow/internal/gitwork"
)

func (e *Engine) advanceApprovedMRMerge(ctx context.Context, run domain.Run, nodeID string, ci *domain.NodeMRCI, token string) string {
	for i := range ci.Repositories {
		row := &ci.Repositories[i]
		if !row.MergeAfterApproval || row.State == "unchanged" || row.DefaultSynced {
			continue
		}
		if ctx.Err() != nil || !e.currentCIWrite(run, nodeID, ci.Revision) {
			return "等待执行已授权的 PR 合并与同步"
		}
		rc := ciRepositoryContext(run, *row)
		if rc == nil || rc.ReadOnly || rc.AlignOnly || e.MergeApprovedMR == nil || run.ExecutionContext.IsEvolutionReplay() {
			ci.Blocked = true
			return "该运行无法执行已授权的合并"
		}
		if row.MergedSHA != "" {
			if err := e.syncMergedDefault(ctx, run, nodeID, *rc, *row, token); err != nil {
				row.Detail, ci.Blocked = err.Error(), true
				return "PR 已合并，默认分支同步待重试"
			}
			row.Detail, row.DefaultSynced = "PR 已合并，默认分支已同步", true
			ci.NextCheckAt = time.Time{}
			return row.Detail
		}
		item, ok := e.repo.Repository(row.RepositoryID)
		policy := item.MRCIPolicies[row.TargetBranch]
		if !ok || item.ProjectID != run.ExecutionContext.ProjectID || item.GongfengProjectID != row.Project ||
			item.DefaultBranch != row.TargetBranch || item.CloneURL != rc.CloneURL ||
			!policy.MergeAfterApproval || !slices.Equal(policy.RequiredChecks, row.RequiredChecks) {
			row.Detail, ci.Blocked = "仓库的默认分支或合并策略已变更，需要以当前配置重新运行", true
			return row.Detail
		}
		if row.State != "passed" || row.Evidence == nil || row.Writeback != "written" {
			ci.Blocked = true
			return "合并缺少已回填并通过的 CI 证据"
		}
		sha, err := e.MergeApprovedMR(ctx, ciQuery(run, *row, token), *row.Evidence)
		switch {
		case errors.Is(err, domain.ErrMRCIChanged):
			ci.MergeApproved, ci.Confirm, ci.NextCheckAt = false, true, time.Time{}
			invalidateCIEvidence(row)
			return "目标分支或提交已变化，重新核验后需要再次确认合并"
		case errors.Is(err, domain.ErrMRCIMergePending):
			row.Detail = err.Error()
			return "等待 GitHub 完成合并前核验"
		case err != nil:
			row.Detail, ci.Blocked = err.Error(), true
			return "GitHub 合并未确认，请查看仓库交付详情"
		case !ciSHA(sha):
			ci.Blocked = true
			return "GitHub 未返回有效的合并提交"
		}
		// Persist the remote action separately from the local sync. After a
		// restart the provider also recognizes the exact already-merged PR.
		row.MergedSHA, row.Detail = sha, "PR 已合并，等待同步默认分支"
		ci.NextCheckAt = time.Time{}
		return row.Detail
	}
	ci.Passed = true
	return "已完成授权的 PR 合并与默认分支同步"
}

func (e *Engine) syncMergedDefault(ctx context.Context, run domain.Run, nodeID string, rc domain.RepositoryContext, row domain.RepositoryMRCI, token string) error {
	if row.TargetBranch != repositoryBaseBranch(rc) || !domain.ValidNewWorkBranchName(row.TargetBranch) || !ciSHA(row.MergedSHA) || rc.CloneURL == "" {
		return errors.New("缺少已核验的默认分支或合并提交")
	}
	command := bindExecutionTarget(`set -eu
remote=`+shellSingleQuote(rc.CloneURL)+`
branch=`+shellSingleQuote(row.TargetBranch)+`
landed=`+shellSingleQuote(row.MergedSHA)+`
src="refs/heads/$branch"
dst="refs/remotes/origin/$branch"
expected=$(printf 'ref: %s\tHEAD' "$src")
heads=$(git ls-remote --symref -- "$remote" HEAD)
printf '%s\n' "$heads" | grep -Fqx "$expected"
test "$(git rev-parse --show-prefix)" = ""
git fetch --no-tags -- "$remote" "$src:$dst"
git merge-base --is-ancestor "$landed" "$dst"
git symbolic-ref refs/remotes/origin/HEAD "$dst"
`, executionTarget{Scope: domain.ExecutionScopeRepositories, Repository: &rc})
	if _, err := e.runCIRepositoryCommand(ctx, run, nodeID, command); err != nil {
		return errors.New("托管工作区未能拉取包含合并提交的远端默认分支")
	}
	// LocalPath is platform-admin controlled. Use its live registration rather
	// than accepting a host path supplied in a dispatch payload.
	item, ok := e.repo.Repository(rc.RepositoryID)
	if !ok || item.ProjectID != run.ExecutionContext.ProjectID || item.GongfengProjectID != rc.GongfengProjectID || item.LocalPath == "" {
		return nil
	}
	if item.LocalPath != rc.LocalPath || item.CloneURL != rc.CloneURL || item.DefaultBranch != row.TargetBranch {
		return errors.New("本地工作区的仓库配置已变化，无法同步")
	}
	ctx = gitwork.WithHTTPCredentials(ctx, map[string]gitwork.HTTPCredential{"github.com": {Token: token, Username: "x-access-token"}})
	return gitwork.SyncDefaultCheckout(ctx, item.LocalPath, rc.CloneURL, row.TargetBranch, row.MergedSHA)
}

func (e *Engine) verifyMergeDefaultsAtStart(ctx context.Context, repositories []domain.RepositoryContext, ec domain.TelemetryContext) error {
	if ec.IsEvolutionReplay() {
		return nil
	}
	for _, rc := range repositories {
		if rc.ReadOnly || rc.AlignOnly || rc.MRCIPolicy == nil || !rc.MRCIPolicy.MergeAfterApproval {
			continue
		}
		item, ok := e.repo.Repository(rc.RepositoryID)
		if !ok || item.CloneURL != rc.CloneURL || item.DefaultBranch != repositoryBaseBranch(rc) || e.VerifyMRDefaultBranch == nil {
			return errors.New("启用确认后合并的仓库必须绑定 GitHub 默认分支")
		}
		credential, _ := e.repo.GitHTTPCredentialForHost(ctx, ec.ResponsibleUserID, "github.com")
		q := domain.BranchMRQuery{ProjectID: ec.ProjectID, ResponsibleUserID: ec.ResponsibleUserID, GitToken: credential.Token,
			RemoteProject: rc.GongfengProjectID, TargetBranch: repositoryBaseBranch(rc)}
		if err := e.VerifyMRDefaultBranch(ctx, q); err != nil {
			return err
		}
	}
	return nil
}

func mergeDeliveryEnabled(repositories []domain.RepositoryContext) bool {
	return slices.ContainsFunc(repositories, func(rc domain.RepositoryContext) bool {
		return !rc.ReadOnly && !rc.AlignOnly && rc.MRCIPolicy != nil && rc.MRCIPolicy.MergeAfterApproval
	})
}
