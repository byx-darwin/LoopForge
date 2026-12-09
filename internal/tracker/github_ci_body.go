package tracker

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"

	"agentflow/internal/domain"
)

const ciStart = "<!-- loopforge:delivery-ci:start -->"
const ciEnd = "<!-- loopforge:delivery-ci:end -->"

func ciText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	return "<code>" + html.EscapeString(s) + "</code>"
}

// Keep every byte outside an existing block, including trailing whitespace.
// Ambiguous markers require a human edit; guessing could erase authored text.
func replaceCIBlock(body, block string) (string, error) {
	n, m := strings.Count(body, ciStart), strings.Count(body, ciEnd)
	if n == 0 && m == 0 {
		if body == "" {
			return block, nil
		}
		return body + "\n\n" + block, nil
	}
	start, end := strings.Index(body, ciStart), strings.Index(body, ciEnd)
	if n != 1 || m != 1 || end < start {
		return "", errors.New("ambiguous LoopForge CI block markers in PR body")
	}
	return body[:start] + block + body[end+len(ciEnd):], nil
}

func ciBlock(e domain.MRCIEvidence, path string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n### LoopForge CI\n\n%s · %s\n\n", ciStart, ciText(e.State), ciText(e.Summary))
	fmt.Fprintf(&b, "- Head %s %s\n- Base %s %s\n", ciText(e.SourceBranch), ciText(e.HeadSHA), ciText(e.TargetBranch), ciText(e.BaseSHA))
	if e.CandidateSHA != "" {
		fmt.Fprintf(&b, "- Merge candidate %s\n", ciText(e.CandidateSHA))
	}
	if e.PolicySource != "" {
		fmt.Fprintf(&b, "- Policy %s\n", ciText(e.PolicySource))
	}
	for _, c := range e.Checks {
		fmt.Fprintf(&b, "\n- %s · %s", ciText(c.Name), ciText(c.State))
		if c.Attempt > 0 {
			fmt.Fprintf(&b, " · attempt %d", c.Attempt)
		}
		if c.Detail != "" {
			fmt.Fprintf(&b, " · %s", ciText(c.Detail))
		}
		if u, err := url.Parse(c.URL); err == nil && u.Scheme == "https" && u.Host == "github.com" && u.User == nil && strings.HasPrefix(u.Path, "/"+path+"/") {
			fmt.Fprintf(&b, " · [GitHub](<%s>)", "https://github.com"+u.EscapedPath())
		}
	}
	return b.String() + "\n" + ciEnd
}

func (s *Service) WriteMRCI(ctx context.Context, q domain.MRCIQuery, e domain.MRCIEvidence) error {
	if !strings.HasPrefix(q.RemoteProject, "github:") {
		return errors.New("CI writeback is only supported for github.com PRs")
	}
	if e.Repository != q.RemoteProject || e.IID != q.IID || e.SourceBranch != q.SourceBranch || e.TargetBranch != q.TargetBranch || !fullCommit.MatchString(e.HeadSHA) || !fullCommit.MatchString(e.BaseSHA) {
		return errors.New("CI evidence does not identify this delivery PR and its commits")
	}
	g, err := s.ciClient(q)
	if err != nil {
		return err
	}
	// GitHub rejects If-Match on PR updates. Serialize our own writers, check
	// for a concurrent edit immediately before PATCH, and read back the result.
	// GitHub does not offer atomic compare-and-swap against a human writer.
	s.ciWriteMu.Lock()
	defer s.ciWriteMu.Unlock()
	readBody := func() (string, error) {
		p, err := g.ciPull(ctx, q)
		if err != nil {
			return "", err
		}
		if p.Head.SHA != e.HeadSHA || p.Base.SHA != e.BaseSHA || p.MergeSHA != e.CandidateSHA {
			return "", fmt.Errorf("%w: CI evidence no longer matches current GitHub PR commits", domain.ErrMRCIChanged)
		}
		return p.Body, nil
	}
	original, err := readBody()
	if err != nil {
		return err
	}
	body, err := replaceCIBlock(original, ciBlock(e, g.path))
	if err != nil {
		return err
	}
	if body == original {
		return nil
	}
	current, err := readBody()
	if err != nil {
		return err
	}
	if current != original {
		return errors.New("GitHub PR description changed before CI writeback; recheck to retain the edits")
	}
	if err := g.requestContext(ctx, "PATCH", "/pulls/"+strconv.Itoa(q.IID), map[string]string{"body": body}, nil); err != nil {
		return err
	}
	confirmed, err := readBody()
	if err != nil {
		return err
	}
	if confirmed != body {
		return errors.New("GitHub PR description changed during CI writeback; recheck required")
	}
	return nil
}
