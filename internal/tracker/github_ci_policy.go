package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

type ciRequirement struct {
	Name  string `json:"context"`
	AppID int64  `json:"app_id"`
}

type ciPolicy struct {
	required        []ciRequirement
	source          string
	pullRequestOnly bool
}

func (g *githubClient) ciRequirements(ctx context.Context, p ciPull, configured []string) (ciPolicy, error) {
	path := url.PathEscape(p.Base.Ref)
	var branch struct {
		Name       string
		Commit     struct{ SHA string }
		Protected  *bool
		Protection struct {
			Required struct {
				Enforcement string `json:"enforcement_level"`
				Contexts    []string
				Checks      []ciRequirement
			} `json:"required_status_checks"`
		}
	}
	if err := g.ciGet(ctx, "/branches/"+path, &branch); err != nil {
		return ciPolicy{}, err
	}
	protection := branch.Protection.Required
	if branch.Name != p.Base.Ref || branch.Commit.SHA != p.Base.SHA || branch.Protected == nil || protection.Enforcement == "" || protection.Contexts == nil || protection.Checks == nil {
		return ciPolicy{}, errors.New("GitHub base commit or branch protection could not be verified")
	}
	var all []ciRequirement
	known := map[string]bool{}
	for _, c := range protection.Checks {
		all = append(all, c)
		known[c.Name] = true
	}
	for _, name := range protection.Contexts {
		if !known[name] {
			all = append(all, ciRequirement{Name: name})
		}
	}
	policy := ciPolicy{source: "GitHub branch protection and rulesets"}
	for page := 1; ; page++ {
		if page > 100 {
			return ciPolicy{}, errors.New("too many GitHub branch rules to verify")
		}
		var rules []struct {
			Type       string
			Parameters struct {
				Checks []struct {
					Name  string `json:"context"`
					AppID int64  `json:"integration_id"`
				} `json:"required_status_checks"`
			}
		}
		if err := g.ciGet(ctx, fmt.Sprintf("/rules/branches/%s?per_page=100&page=%d", path, page), &rules); err != nil {
			var apiErr *githubHTTPError
			// Only the explicit plan restriction on an unprotected branch permits
			// using configured checks. Other 403s can hide active rules.
			if page == 1 && !*branch.Protected && protection.Enforcement == "off" && len(all) == 0 && len(configured) > 0 &&
				errors.As(err, &apiErr) && apiErr.status == http.StatusForbidden &&
				apiErr.message == "Upgrade to GitHub Pro or make this repository public to enable this feature." {
				policy.source = "GitHub branch protection (rulesets unavailable on repository plan)"
				policy.pullRequestOnly = true
				break
			}
			return ciPolicy{}, err
		}
		if rules == nil {
			return ciPolicy{}, errors.New("GitHub did not return active branch rules")
		}
		for _, r := range rules {
			switch r.Type {
			case "required_status_checks":
				if len(r.Parameters.Checks) == 0 {
					return ciPolicy{}, errors.New("incomplete GitHub required status check rule")
				}
				for _, c := range r.Parameters.Checks {
					all = append(all, ciRequirement{Name: c.Name, AppID: c.AppID})
				}
			case "workflows", "code_scanning", "required_deployments":
				return ciPolicy{}, fmt.Errorf("cannot verify GitHub branch CI rule %s", r.Type)
			}
		}
		if len(rules) < 100 {
			break
		}
	}
	for _, name := range configured {
		all = append(all, ciRequirement{Name: name, AppID: actionsAppID})
	}
	if len(configured) > 0 {
		policy.source += " + LoopForge repository/base policy"
	}
	seen := map[ciRequirement]bool{}
	var required []ciRequirement
	for _, c := range all {
		if strings.TrimSpace(c.Name) == "" {
			return ciPolicy{}, errors.New("empty required check name")
		}
		if c.AppID < 0 {
			c.AppID = 0
		}
		if !seen[c] {
			required = append(required, c)
			seen[c] = true
		}
	}
	sort.Slice(required, func(i, j int) bool {
		if required[i].Name == required[j].Name {
			return required[i].AppID < required[j].AppID
		}
		return required[i].Name < required[j].Name
	})
	policy.required = required
	return policy, nil
}
