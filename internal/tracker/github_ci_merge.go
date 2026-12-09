package tracker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"agentflow/internal/domain"
)

func (s *Service) VerifyMRDefaultBranch(ctx context.Context, q domain.BranchMRQuery) error {
	g, _, err := s.githubClientForRun(q.RemoteProject, q.ProjectID, q.GitToken)
	if err != nil {
		return errors.New("无法定位 GitHub 仓库的默认分支")
	}
	return g.verifyMRDefaultBranch(ctx, q.TargetBranch)
}

func (g *githubClient) verifyMRDefaultBranch(ctx context.Context, target string) error {
	var repo struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := g.ciGet(ctx, "", &repo); err != nil || !domain.ValidNewWorkBranchName(repo.DefaultBranch) {
		return errors.New("无法读取 GitHub 默认分支，请核对仓库凭据")
	}
	if repo.DefaultBranch != target {
		return fmt.Errorf("%w: GitHub 默认分支是 %s，本次目标是 %s", domain.ErrMRCIChanged, repo.DefaultBranch, target)
	}
	return nil
}

// MergeApprovedMR handles only a pre-existing, explicitly approved PR. The
// approved base, head and candidate are immutable, including across retries.
func (s *Service) MergeApprovedMR(ctx context.Context, q domain.MRCIQuery, approved domain.MRCIEvidence) (string, error) {
	if !strings.HasPrefix(q.RemoteProject, "github:") || q.HeadSHA != approved.HeadSHA || approved.State != "passed" ||
		approved.Repository != q.RemoteProject || approved.IID != q.IID || approved.SourceBranch != q.SourceBranch ||
		approved.TargetBranch != q.TargetBranch || !fullCommit.MatchString(approved.BaseSHA) || len(q.RequiredChecks) == 0 {
		return "", errors.New("没有适用于此 PR 的合并授权")
	}
	g, err := s.ciClient(q)
	if err != nil {
		return "", err
	}
	if g.token == "" {
		return "", errors.New("系统合并需要本轮 GitHub 写入凭据")
	}
	p, err := g.deliveryCIPull(ctx, q)
	if err != nil {
		return "", err
	}
	if p.Merged {
		return g.verifyMRMergeCommit(ctx, p.MergeSHA, approved)
	}
	if p.State != "open" || p.Base.SHA != approved.BaseSHA || p.MergeSHA != approved.CandidateSHA {
		return "", domain.ErrMRCIChanged
	}
	current, err := s.InspectMRCI(ctx, q)
	if err != nil {
		return "", err
	}
	if current.BaseSHA != approved.BaseSHA || current.CandidateSHA != approved.CandidateSHA {
		return "", domain.ErrMRCIChanged
	}
	if current.State == "pending" {
		return "", domain.ErrMRCIMergePending
	}
	if current.State != "passed" {
		return "", domain.ErrMRCIChanged
	}
	if err := g.verifyMRDefaultBranch(ctx, q.TargetBranch); err != nil {
		return "", err
	}
	p, err = g.ciPull(ctx, q)
	if err != nil {
		return "", err
	}
	if p.Base.SHA != approved.BaseSHA || p.MergeSHA != approved.CandidateSHA {
		return "", domain.ErrMRCIChanged
	}
	if p.Draft {
		if err := g.readyDeliveryPR(ctx, p.NodeID); err != nil {
			return "", err
		}
		// A repository may run checks on ready_for_review or require a review.
		// Let the next poll re-read the candidate and its current checks.
		return "", domain.ErrMRCIMergePending
	}
	var result struct {
		SHA    string
		Merged bool
	}
	err = g.requestContext(ctx, "PUT", "/pulls/"+strconv.Itoa(q.IID)+"/merge", map[string]string{
		"sha": q.HeadSHA, "merge_method": "merge",
	}, &result)
	if err != nil {
		var apiErr *githubHTTPError
		if errors.As(err, &apiErr) && apiErr.status == 409 {
			return "", domain.ErrMRCIChanged
		}
		return "", err
	}
	if !result.Merged {
		return "", errors.New("GitHub 未确认合并，请检查 PR 的审核和分支规则")
	}
	return g.verifyMRMergeCommit(ctx, result.SHA, approved)
}

func (g *githubClient) verifyMRMergeCommit(ctx context.Context, sha string, approved domain.MRCIEvidence) (string, error) {
	var commit struct {
		SHA     string
		Parents []struct{ SHA string }
	}
	if !fullCommit.MatchString(sha) {
		return "", errors.New("无法读取 GitHub 已合并的提交")
	}
	if err := g.ciGet(ctx, "/git/commits/"+sha, &commit); err != nil {
		return "", err
	}
	// GitHub's merge endpoint guards the head SHA. Verify the actual parents
	// to detect a base advance between the final read and GitHub's mutation.
	if commit.SHA != sha || len(commit.Parents) != 2 || commit.Parents[0].SHA != approved.BaseSHA || commit.Parents[1].SHA != approved.HeadSHA {
		return "", errors.New("PR 已合并，但合并提交的父提交与批准的版本不一致，需要人工核对")
	}
	return sha, nil
}

func (g *githubClient) readyDeliveryPR(ctx context.Context, nodeID string) error {
	if nodeID == "" {
		return errors.New("GitHub 未返回草稿 PR 的节点 ID")
	}
	const query = `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`
	var result struct {
		Errors []struct{ Message string }
		Data   struct {
			MarkPullRequestReadyForReview struct {
				PullRequest *struct{ IsDraft bool }
			}
		}
	}
	err := g.requestURL(ctx, "POST", g.base+"/graphql", map[string]any{"query": query, "variables": map[string]string{"id": nodeID}}, &result)
	if err != nil {
		return err
	}
	pr := result.Data.MarkPullRequestReadyForReview.PullRequest
	if len(result.Errors) != 0 || pr == nil || pr.IsDraft {
		return errors.New("GitHub 未能将该草稿 PR 标记为就绪，请检查凭据和权限")
	}
	return nil
}
