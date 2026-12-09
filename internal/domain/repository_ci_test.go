package domain

import "testing"

func TestRepositoryMRCIPolicyRequiresExactBranchAndUnambiguousRule(t *testing.T) {
	for _, tc := range []struct {
		branch string
		policy MRBranchCIPolicy
		valid  bool
	}{
		{"release/next", MRBranchCIPolicy{RequiredChecks: []string{"Delivery fixture", "test (ios)"}}, true},
		{"main", MRBranchCIPolicy{NoCIReason: "Design assets only"}, true},
		{"main", MRBranchCIPolicy{}, false},
		{"main", MRBranchCIPolicy{RequiredChecks: []string{"ci"}, NoCIReason: "legacy"}, false},
		{"release/*", MRBranchCIPolicy{RequiredChecks: []string{"ci"}}, false},
		{"main", MRBranchCIPolicy{RequiredChecks: []string{"ci", "ci"}}, false},
		{"main", MRBranchCIPolicy{RequiredChecks: []string{"ci\npass"}}, false},
	} {
		err := ValidateMRCIPolicies(map[string]MRBranchCIPolicy{tc.branch: tc.policy})
		if (err == nil) != tc.valid {
			t.Errorf("branch=%q rule=%+v, err=%v", tc.branch, tc.policy, err)
		}
	}
}
