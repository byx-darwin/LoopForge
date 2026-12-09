package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// GitHub's Actions API can list jobs with a repository-scoped PAT even when
// its Checks API is unavailable. Only the explicitly configured Actions
// policy uses this path; other policies can also require non-Actions checks.
func (g *githubClient) ciPRActionObservations(ctx context.Context, p ciPull, shas []string) ([]ciObservation, error) {
	latest := make(map[int64]ciActionRun)
	for _, sha := range shas {
		if err := g.collectCIActionRuns(ctx, p, sha, latest); err != nil {
			return nil, err
		}
	}
	var runs []ciActionRun
	for _, run := range latest {
		runs = append(runs, run)
	}
	sort.Slice(runs, func(i, j int) bool { return runs[i].ID < runs[j].ID })
	var observations []ciObservation
	for _, run := range runs {
		jobs, err := g.ciActionJobObservations(ctx, run)
		if err != nil {
			return nil, err
		}
		observations = append(observations, jobs...)
	}
	return observations, nil
}

func (g *githubClient) collectCIActionRuns(ctx context.Context, p ciPull, sha string, latest map[int64]ciActionRun) error {
	query := url.Values{"head_sha": {sha}, "branch": {p.Head.Ref}, "event": {"pull_request"}, "per_page": {"100"}}
	count, total := 0, -1
	for page := 1; page <= 10; page++ {
		var list struct {
			Total *int          `json:"total_count"`
			Runs  []ciActionRun `json:"workflow_runs"`
		}
		if err := g.ciGet(ctx, fmt.Sprintf("/actions/runs?%s&page=%d", query.Encode(), page), &list); err != nil {
			return err
		}
		if list.Total == nil || list.Runs == nil || (total != -1 && total != *list.Total) {
			return errors.New("incomplete or changing GitHub pull request workflow runs")
		}
		total = *list.Total
		for _, run := range list.Runs {
			if run.ID <= 0 || run.WorkflowID <= 0 || run.Number <= 0 || run.Attempt <= 0 ||
				run.Event != "pull_request" || run.HeadBranch != p.Head.Ref || run.SHA != sha ||
				!strings.EqualFold(run.Repository.FullName, g.path) {
				return errors.New("could not identify a GitHub pull request workflow run")
			}
			// A queued workflow may not have its PR association yet. Keep
			// it when selecting the newest run so an old result cannot pass.
			matches := len(run.Pulls) == 0
			for _, pr := range run.Pulls {
				matches = matches || pr.Number == p.Number
			}
			if matches && latest[run.WorkflowID].Number < run.Number {
				latest[run.WorkflowID] = run
			}
		}
		count += len(list.Runs)
		if count == total {
			return nil
		}
		if len(list.Runs) < 100 || count > total {
			break
		}
	}
	return errors.New("incomplete GitHub pull request workflow runs")
}

func (g *githubClient) ciActionJobObservations(ctx context.Context, run ciActionRun) ([]ciObservation, error) {
	var observed []ciObservation
	total := -1
	for page := 1; page <= 100; page++ {
		var list struct {
			Total *int `json:"total_count"`
			Jobs  []struct {
				ID                       int64
				Name, Status, Conclusion string
				RunID                    int64  `json:"run_id"`
				Attempt                  int    `json:"run_attempt"`
				SHA                      string `json:"head_sha"`
			}
		}
		path := fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", run.ID, run.Attempt, page)
		if err := g.ciGet(ctx, path, &list); err != nil {
			return nil, err
		}
		if list.Total == nil || list.Jobs == nil || (total != -1 && total != *list.Total) {
			return nil, errors.New("incomplete or changing GitHub Actions job list")
		}
		total = *list.Total
		for _, job := range list.Jobs {
			if job.ID <= 0 || job.Name == "" || job.RunID != run.ID || job.Attempt != run.Attempt || job.SHA != run.SHA {
				return nil, errors.New("could not identify a GitHub Actions job for the current attempt")
			}
			observed = append(observed, ciObservation{
				Name: job.Name, ID: job.ID, SHA: job.SHA, AppID: actionsAppID,
				State: ciCheckState(job.Status, job.Conclusion), Conclusion: job.Conclusion,
			})
		}
		if len(observed) == total {
			return observed, nil
		}
		if len(list.Jobs) < 100 || len(observed) > total {
			break
		}
	}
	return nil, errors.New("incomplete GitHub Actions job list")
}
