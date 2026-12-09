package tracker

import (
	"agentflow/internal/domain"
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

type ciObservation struct {
	Name, State, SHA, URL, Conclusion string
	AppID, ID                         int64
}

func ciCheckState(status, conclusion string) string {
	switch status {
	case "queued", "in_progress", "pending", "waiting", "requested":
		return "pending"
	case "completed":
		switch conclusion {
		case "success":
			return "passed"
		case "failure", "timed_out", "cancelled", "action_required":
			return "failed"
		}
	}
	return "unknown"
}

func (g *githubClient) ciObservations(ctx context.Context, sha string) ([]ciObservation, error) {
	var out []ciObservation
	total := -1
	for page := 1; page <= 100; page++ {
		var data struct {
			Total *int `json:"total_count"`
			Runs  []struct {
				ID                       int64
				Name, Status, Conclusion string
				SHA                      string `json:"head_sha"`
				App                      struct{ ID int64 }
			} `json:"check_runs"`
		}
		if err := g.ciGet(ctx, fmt.Sprintf("/commits/%s/check-runs?filter=latest&per_page=100&page=%d", sha, page), &data); err != nil {
			return nil, err
		}
		if data.Total == nil || data.Runs == nil || (total != -1 && total != *data.Total) {
			return nil, errors.New("incomplete or changing GitHub check run list")
		}
		total = *data.Total
		for _, r := range data.Runs {
			if r.SHA != sha || r.ID <= 0 || r.Name == "" || r.App.ID <= 0 {
				return nil, errors.New("cannot identify GitHub check run or its commit")
			}
			out = append(out, ciObservation{Name: r.Name, State: ciCheckState(r.Status, r.Conclusion), SHA: sha, ID: r.ID, AppID: r.App.ID, URL: fmt.Sprintf("https://github.com/%s/runs/%d", g.path, r.ID), Conclusion: r.Conclusion})
		}
		if len(out) == total {
			break
		}
		if len(data.Runs) < 100 || page == 100 {
			return nil, errors.New("incomplete GitHub check run list")
		}
	}
	// The combined status endpoint returns the current status per context; the
	// /statuses endpoint would also return superseded results from old attempts.
	count := 0
	total = -1
	for page := 1; page <= 100; page++ {
		var data struct {
			SHA      string
			Total    *int `json:"total_count"`
			Statuses []struct {
				Context, State string
				ID             int64
			}
		}
		if err := g.ciGet(ctx, fmt.Sprintf("/commits/%s/status?per_page=100&page=%d", sha, page), &data); err != nil {
			return nil, err
		}
		if data.SHA != sha || data.Total == nil || data.Statuses == nil || (total != -1 && total != *data.Total) {
			return nil, errors.New("incomplete or changing GitHub commit statuses")
		}
		total = *data.Total
		for _, s := range data.Statuses {
			if s.Context == "" || s.ID <= 0 {
				return nil, errors.New("unidentified GitHub commit status")
			}
			state := "unknown"
			switch s.State {
			case "success":
				state = "passed"
			case "failure", "error":
				state = "failed"
			case "pending":
				state = "pending"
			}
			out = append(out, ciObservation{Name: s.Context, State: state, SHA: sha, ID: s.ID, URL: "https://github.com/" + g.path + "/commit/" + sha + "/checks", Conclusion: s.State})
		}
		count += len(data.Statuses)
		if count == total {
			break
		}
		if len(data.Statuses) < 100 || page == 100 {
			return nil, errors.New("incomplete GitHub status list")
		}
	}
	return out, nil
}

type ciActionRun struct {
	WorkflowID    int64 `json:"workflow_id"`
	Number        int   `json:"run_number"`
	ID            int64
	Attempt       int `json:"run_attempt"`
	Status, Event string
	SHA           string `json:"head_sha"`
	HeadBranch    string `json:"head_branch"`
	Repository    struct {
		FullName string `json:"full_name"`
	}
	Pulls []struct {
		Number     int
		Head, Base ciRef
	} `json:"pull_requests"`
}

// A second invocation on the same commit can precede creation of its check
// runs. Accept only the newest invocation of this workflow for this PR.
type ciAttempts struct {
	runs   map[int64]ciActionRun
	latest map[string]ciActionRun
}

func (g *githubClient) latestCIWorkflow(ctx context.Context, p ciPull, run ciActionRun, attempts ciAttempts) (ciActionRun, error) {
	path := fmt.Sprintf("/actions/workflows/%d/runs?head_sha=%s&event=%s&per_page=100", run.WorkflowID, run.SHA, url.QueryEscape(run.Event))
	if cached, ok := attempts.latest[path]; ok {
		return cached, nil
	}
	var latest ciActionRun
	count := 0
	for page := 1; page <= 10; page++ {
		var list struct {
			Total *int          `json:"total_count"`
			Runs  []ciActionRun `json:"workflow_runs"`
		}
		if err := g.ciGet(ctx, path+"&page="+strconv.Itoa(page), &list); err != nil {
			return latest, err
		}
		if list.Total == nil || list.Runs == nil {
			return latest, errors.New("incomplete workflow run list")
		}
		for _, r := range list.Runs {
			if r.WorkflowID != run.WorkflowID || r.SHA != run.SHA || r.Event != run.Event || r.ID <= 0 || r.Number <= 0 || r.Attempt <= 0 {
				return latest, errors.New("unidentified workflow invocation")
			}
			// A queued PR workflow can temporarily have an empty pull_requests list.
			// Do not use an older green result while a newer one on that branch is pending.
			matches := r.HeadBranch == p.Head.Ref
			if r.Event == "pull_request" && len(r.Pulls) > 0 {
				matches = false
				for _, pr := range r.Pulls {
					if pr.Number == p.Number {
						matches = true
						break
					}
				}
			}
			if matches && r.Number > latest.Number {
				latest = r
			}
		}
		count += len(list.Runs)
		if count == *list.Total {
			if latest.ID == 0 {
				return latest, errors.New("current workflow invocation not found")
			}
			attempts.latest[path] = latest
			return latest, nil
		}
		if len(list.Runs) < 100 {
			break
		}
	}
	return latest, errors.New("incomplete workflow run list")
}

func (g *githubClient) ciCheck(ctx context.Context, p ciPull, o ciObservation, attempts ciAttempts, pullRequestOnly bool) (domain.MRCICheck, error) {
	c := domain.MRCICheck{Name: o.Name, State: o.State, SHA: o.SHA, URL: o.URL, Detail: o.Conclusion}
	if o.AppID != actionsAppID {
		return c, nil
	}
	// A rerun can already be queued while its previous job is still returned
	// as the latest check. Read the job and the live workflow attempt as well.
	var job struct {
		ID                       int64
		Name, Status, Conclusion string
		Attempt                  int    `json:"run_attempt"`
		RunID                    int64  `json:"run_id"`
		SHA                      string `json:"head_sha"`
		Steps                    []struct{ Name, Conclusion string }
	}
	if err := g.ciGet(ctx, "/actions/jobs/"+strconv.FormatInt(o.ID, 10), &job); err != nil {
		return c, err
	}
	if job.ID != o.ID || job.Name != o.Name || job.SHA != o.SHA || job.RunID <= 0 || job.Attempt <= 0 {
		return c, errors.New("GitHub Actions job identity could not be verified")
	}
	run, ok := attempts.runs[job.RunID]
	if !ok {
		if err := g.ciGet(ctx, "/actions/runs/"+strconv.FormatInt(job.RunID, 10), &run); err != nil {
			return c, err
		}
		attempts.runs[job.RunID] = run
	}
	if run.ID != job.RunID || run.WorkflowID <= 0 || run.Number <= 0 || run.SHA != o.SHA || run.Attempt <= 0 || !strings.EqualFold(run.Repository.FullName, g.path) {
		return c, errors.New("GitHub Actions run identity could not be verified")
	}
	c.JobID, c.RunID, c.Attempt = o.ID, job.RunID, run.Attempt
	c.URL = fmt.Sprintf("https://github.com/%s/actions/runs/%d/job/%d", g.path, c.RunID, c.JobID)
	switch run.Event {
	case "pull_request":
		matched := false
		for _, pr := range run.Pulls {
			if pr.Number == p.Number && pr.Base.Ref == p.Base.Ref && pr.Base.SHA == p.Base.SHA && pr.Head.Ref == p.Head.Ref && pr.Head.SHA == p.Head.SHA {
				matched = true
				break
			}
		}
		if !matched {
			c.State = "unknown"
			c.Detail = "Workflow run does not match the current PR head and base"
			return c, nil
		}
	case "push", "workflow_dispatch":
		if pullRequestOnly {
			c.State = "unknown"
			c.Detail = "This CI policy requires a workflow run for the current PR"
			return c, nil
		}
		if run.HeadBranch != p.Head.Ref || run.SHA != p.Head.SHA {
			c.State = "unknown"
			c.Detail = "Workflow run does not match the delivery source branch"
			return c, nil
		}
	default:
		c.State = "unknown"
		c.Detail = "Cannot verify this workflow trigger for the current PR"
		return c, nil
	}
	latest, err := g.latestCIWorkflow(ctx, p, run, attempts)
	if err != nil {
		return c, err
	}
	if latest.Number > run.Number {
		c.State = "superseded"
		return c, nil
	}
	if latest.ID != run.ID {
		return c, errors.New("GitHub workflow runs changed during inspection")
	}
	if run.Attempt != job.Attempt || run.Attempt != latest.Attempt {
		c.State = "pending"
		c.Detail = "Waiting for the current workflow attempt"
		return c, nil
	}
	state := ciCheckState(job.Status, job.Conclusion)
	if state != o.State {
		c.State = "pending"
		c.Detail = "Job and check are changing"
		return c, nil
	}
	if (state == "passed" || state == "failed") && (run.Status != "completed" || latest.Status != "completed") {
		c.State = "pending"
		c.Detail = "Waiting for the workflow attempt to complete"
		return c, nil
	}
	if state == "failed" {
		for _, s := range job.Steps {
			if s.Conclusion == "failure" {
				c.Detail = "Failed step: " + s.Name
				break
			}
		}
	}
	return c, nil
}
