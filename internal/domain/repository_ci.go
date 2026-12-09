package domain

import (
	"fmt"
	"strings"
	"unicode"
)

// MRBranchCIPolicy supplements host rules for one exact base branch.
// Configured check names refer to jobs published by GitHub Actions.
type MRBranchCIPolicy struct {
	MergeAfterApproval bool     `json:"mergeAfterApproval,omitempty"`
	RequiredChecks     []string `json:"requiredChecks,omitempty"`
	NoCIReason         string   `json:"noCIReason,omitempty"`
}

func ValidateMRCIPolicies(policies map[string]MRBranchCIPolicy) error {
	for branch, rule := range policies {
		if !ValidNewWorkBranchName(branch) {
			return fmt.Errorf("MR CI 的目标分支 %q 无效", branch)
		}
		reason := strings.TrimSpace(rule.NoCIReason)
		if (reason == "") == (len(rule.RequiredChecks) == 0) {
			return fmt.Errorf("请为分支 %q 填写必需检查名称或无 CI 原因，二者选一", branch)
		}
		if rule.MergeAfterApproval && len(rule.RequiredChecks) == 0 {
			return fmt.Errorf("分支 %q 需要设置必需检查才能启用确认后合并", branch)
		}
		seen := map[string]bool{}
		for _, name := range rule.RequiredChecks {
			if name == "" || strings.TrimSpace(name) != name || strings.IndexFunc(name, unicode.IsControl) >= 0 || seen[name] {
				return fmt.Errorf("分支 %q 的检查名称为空、重复或含有无效字符", branch)
			}
			seen[name] = true
		}
	}
	return nil
}
