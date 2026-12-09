package tracker

import (
	"agentflow/internal/domain"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const actionsAppID int64 = 15368 // GitHub's Actions app on github.com
var fullCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

type ciRef struct {
	Ref  string
	SHA  string
	Repo struct {
		FullName string `json:"full_name"`
	}
}
type ciPull struct {
	NodeID        string `json:"node_id"`
	Draft, Merged bool
	Number        int
	State, Body   string
	Head, Base    ciRef
	MergeSHA      string `json:"merge_commit_sha"`
	Mergeable     *bool
}

func (s *Service) ciClient(q domain.MRCIQuery) (*githubClient, error) {
	if q.IID <= 0 || q.SourceBranch == "" || q.TargetBranch == "" || q.SourceBranch == q.TargetBranch || (q.HeadSHA != "" && !fullCommit.MatchString(q.HeadSHA)) {
		return nil, errors.New("CI query requires a PR number, distinct branches, and a full expected SHA when specified")
	}
	token := q.GitToken
	if token == "" && q.ResponsibleUserID > 0 {
		token = s.githubTokenForUser(q.ResponsibleUserID)
	}
	if token == "" && q.ResponsibleUserID == 0 && s.projectAuth != nil && q.ProjectID != "" {
		for _, r := range s.projectAuth.Repositories() {
			if r.ProjectID == q.ProjectID && r.Provider == "github" && strings.EqualFold(r.GongfengProjectID, q.RemoteProject) {
				if p, ok := s.projectAuth.Project(q.ProjectID); ok {
					token = s.githubTokenForUser(p.OwnerID)
				}
				break
			}
		}
	}
	return s.newGitHubClient(q.RemoteProject, token)
}

func (g *githubClient) ciPull(ctx context.Context, q domain.MRCIQuery) (ciPull, error) {
	p, err := g.deliveryCIPull(ctx, q)
	if err == nil && p.State != "open" {
		err = fmt.Errorf("%w: GitHub PR is no longer open", domain.ErrMRCIChanged)
	}
	return p, err
}

func (g *githubClient) deliveryCIPull(ctx context.Context, q domain.MRCIQuery) (ciPull, error) {
	var p ciPull
	err := g.requestContext(ctx, "GET", "/pulls/"+strconv.Itoa(q.IID), nil, &p)
	if err != nil {
		return p, err
	}
	if p.Number != q.IID || !strings.EqualFold(p.Head.Repo.FullName, g.path) || !strings.EqualFold(p.Base.Repo.FullName, g.path) || p.Head.Ref != q.SourceBranch || p.Base.Ref != q.TargetBranch || !fullCommit.MatchString(p.Head.SHA) || !fullCommit.MatchString(p.Base.SHA) || (q.HeadSHA != "" && q.HeadSHA != p.Head.SHA) {
		return p, fmt.Errorf("%w: open GitHub PR does not match the delivery repository, branches, and head", domain.ErrMRCIChanged)
	}
	return p, nil
}

func (g *githubClient) ciGet(ctx context.Context, path string, out any) error {
	return g.requestContext(ctx, "GET", path, nil, out)
}

func (s *Service) InspectMRCI(ctx context.Context, q domain.MRCIQuery) (e domain.MRCIEvidence, err error) {
	e = domain.MRCIEvidence{State: "unknown", Repository: q.RemoteProject, IID: q.IID, SourceBranch: q.SourceBranch, TargetBranch: q.TargetBranch, CheckedAt: time.Now().UTC()}
	defer func() {
		if err != nil {
			e.State = "unknown"
			e.Summary = err.Error()
		}
	}()
	if !strings.HasPrefix(q.RemoteProject, "github:") {
		e.State = "unsupported"
		e.Summary = "CI inspection supports github.com delivery PRs"
		return e, nil
	}
	g, err := s.ciClient(q)
	if err != nil {
		return e, err
	}
	p, err := g.ciPull(ctx, q)
	if err != nil {
		return e, err
	}
	e.HeadSHA, e.BaseSHA = p.Head.SHA, p.Base.SHA
	if p.Mergeable != nil && !*p.Mergeable {
		return e, errors.New("GitHub reports that the current branches cannot be merged")
	}
	shas := []string{e.HeadSHA}
	if p.MergeSHA != "" {
		if !fullCommit.MatchString(p.MergeSHA) {
			return e, errors.New("invalid GitHub merge candidate SHA")
		}
		var merge struct {
			SHA     string
			Parents []struct{ SHA string }
		}
		if err := g.ciGet(ctx, "/git/commits/"+p.MergeSHA, &merge); err != nil {
			return e, err
		}
		if merge.SHA != p.MergeSHA || len(merge.Parents) != 2 || merge.Parents[0].SHA != e.BaseSHA || merge.Parents[1].SHA != e.HeadSHA {
			return e, errors.New("GitHub merge candidate does not have the current base and head as parents")
		}
		e.CandidateSHA = merge.SHA
		shas = append(shas, merge.SHA)
	}
	policy, err := g.ciRequirements(ctx, p, q.RequiredChecks)
	if err != nil {
		return e, err
	}
	e.PolicySource = policy.source
	var observed []ciObservation
	if policy.pullRequestOnly {
		observed, err = g.ciPRActionObservations(ctx, p, shas)
		if err != nil {
			return e, err
		}
	} else {
		for _, sha := range shas {
			list, err := g.ciObservations(ctx, sha)
			if err != nil {
				return e, err
			}
			observed = append(observed, list...)
		}
	}
	attempts := ciAttempts{runs: make(map[int64]ciActionRun), latest: make(map[string]ciActionRun)}
	for _, rule := range policy.required {
		count := 0
		for _, o := range observed {
			if rule.Name != o.Name || (rule.AppID > 0 && rule.AppID != o.AppID) {
				continue
			}
			item, err := g.ciCheck(ctx, p, o, attempts, policy.pullRequestOnly)
			if err != nil {
				return e, err
			}
			if item.State == "superseded" {
				continue
			}
			item.Required = true
			e.Checks = append(e.Checks, item)
			count++
		}
		if count == 0 {
			e.Checks = append(e.Checks, domain.MRCICheck{Name: rule.Name, State: "pending", Required: true, Detail: "Waiting for a matching required check"})
		}
	}
	e.State, e.Summary = ciOutcome(e.Checks, len(observed))
	// A force push, retarget or base advance during a paginated inspection
	// invalidates every check and both original identities.
	now, err := g.ciPull(ctx, q)
	if err != nil {
		return e, err
	}
	if now.Head.SHA != p.Head.SHA || now.Base.SHA != p.Base.SHA || now.MergeSHA != p.MergeSHA {
		return e, fmt.Errorf("%w: GitHub PR changed during CI inspection", domain.ErrMRCIChanged)
	}
	return e, nil
}

func ciOutcome(checks []domain.MRCICheck, observed int) (string, string) {
	if len(checks) == 0 {
		if observed == 0 {
			return "no_ci", "No required CI policy or reported checks on the current commits"
		}
		return "unknown", "Checks exist, but the target branch has no trusted required check policy"
	}
	pending, unknown := false, false
	for _, c := range checks {
		switch c.State {
		case "failed":
			return "failed", "Required CI checks failed"
		case "pending":
			pending = true
		case "passed":
		default:
			unknown = true
		}
	}
	if unknown {
		return "unknown", "Required CI evidence is inconclusive"
	}
	if pending {
		return "pending", "Waiting for required CI checks"
	}
	return "passed", fmt.Sprintf("All %d required check results passed", len(checks))
}
