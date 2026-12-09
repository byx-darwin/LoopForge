package domain

import (
	"errors"
	"time"
)

// ErrMRCIChanged invalidates a previously pinned source, target or merge candidate.
var ErrMRCIChanged = errors.New("MR identity or commit changed")

// ErrMRCIMergePending keeps a previously approved merge waiting for fresh checks.
var ErrMRCIMergePending = errors.New("waiting for current PR checks")

// MRCIQuery binds a live inspection to the delivery PR and its expected
// branches. RequiredChecks comes from the trusted repository/base policy;
// configured names identify checks produced by the GitHub Actions app.
type MRCIQuery struct {
	BranchMRQuery  `json:"-"`
	IID            int
	HeadSHA        string
	RequiredChecks []string
}

type MRCIEvidence struct {
	State        string      `json:"state"`
	Summary      string      `json:"summary"`
	Repository   string      `json:"repository"`
	IID          int         `json:"iid"`
	SourceBranch string      `json:"sourceBranch"`
	TargetBranch string      `json:"targetBranch"`
	HeadSHA      string      `json:"headSHA"`
	BaseSHA      string      `json:"baseSHA"`
	CandidateSHA string      `json:"candidateSHA,omitempty"`
	PolicySource string      `json:"policySource,omitempty"`
	Checks       []MRCICheck `json:"checks,omitempty"`
	CheckedAt    time.Time   `json:"checkedAt"`
}

type MRCICheck struct {
	Name     string `json:"name"`
	State    string `json:"state"`
	SHA      string `json:"sha,omitempty"`
	URL      string `json:"url,omitempty"`
	Required bool   `json:"required"`
	RunID    int64  `json:"runId,omitempty"`
	JobID    int64  `json:"jobId,omitempty"`
	Attempt  int    `json:"attempt,omitempty"`
	Detail   string `json:"detail,omitempty"`
}
