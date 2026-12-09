package domain

import (
	"fmt"
	"time"
)

const DeliveryGateMRCI = "mr-ci"
const MRCIMergeApprovalGate = "merge-default-branch"

func ValidateDeliveryGates(wf WorkflowDefinition) error {
	for _, n := range wf.Nodes {
		if n.DeliveryGate == "" {
			continue
		}
		if n.DeliveryGate != DeliveryGateMRCI {
			return fmt.Errorf("node %s: unsupported deliveryGate %q", n.ID, n.DeliveryGate)
		}
		if IsPreviewBuildNode(n.ID) {
			return fmt.Errorf("node %s: preview build cannot run an MR CI gate", n.ID)
		}
		switch n.Type {
		case "agent", "script", "command":
		default:
			return fmt.Errorf("node %s: mr-ci requires an agent or script step", n.ID)
		}
	}
	return nil
}

// NodeMRCI lives in the existing run-node JSON, committed with the producing
// node's artifacts and route. No credential or agent session is needed to poll.
type NodeMRCI struct {
	MergeApproved bool             `json:"mergeApproved,omitempty"`
	PollRetries   int              `json:"pollRetries,omitempty"`
	Repositories  []RepositoryMRCI `json:"repositories"`
	ManualGate    string           `json:"manualGate,omitempty"`
	NextCheckAt   time.Time        `json:"nextCheckAt,omitzero"`
	Deadline      time.Time        `json:"deadline"`
	Revision      int              `json:"revision"`
	Blocked       bool             `json:"blocked,omitempty"`
	Passed        bool             `json:"passed,omitempty"`
	Confirm       bool             `json:"confirm,omitempty"` // repeat inventory and live evidence before release
}

type RepositoryMRCI struct {
	MergeAfterApproval bool          `json:"mergeAfterApproval,omitempty"`
	MergedSHA          string        `json:"mergedSha,omitempty"`
	DefaultSynced      bool          `json:"defaultSynced,omitempty"`
	RepositoryID       string        `json:"repositoryId"`
	Repository         string        `json:"repository"`
	Project            string        `json:"project"`
	SourceBranch       string        `json:"sourceBranch"`
	TargetBranch       string        `json:"targetBranch"`
	HeadSHA            string        `json:"headSha,omitempty"`
	BaseSHA            string        `json:"baseSha,omitempty"`
	IID                int           `json:"iid,omitempty"`
	URL                string        `json:"url,omitempty"`
	RequiredChecks     []string      `json:"requiredChecks,omitempty"`
	NoCIReason         string        `json:"noCIReason,omitempty"`
	State              string        `json:"state"`
	Detail             string        `json:"detail,omitempty"`
	Evidence           *MRCIEvidence `json:"evidence,omitempty"`
	Writeback          string        `json:"writeback,omitempty"`
	WrittenDigest      string        `json:"writtenDigest,omitempty"`
}
