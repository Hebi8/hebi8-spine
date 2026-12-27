package spine

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ErrInvalidConfig marks validation errors from prism/config checks so HTTP handlers can return 400.
var ErrInvalidConfig = errors.New("invalid config")

func validateMergedConfigSettings(doc map[string]json.RawMessage, s ConfigSettings) error {
	if s.Budgets.RedlineMax <= 0 {
		return fmt.Errorf("budgets.redline_max must be positive")
	}
	if !s.ScopeVisibilityConfigured {
		return nil
	}
	allowed := map[string]bool{"work": true, "life": true}
	if rawDomains, ok := doc["domains"]; ok {
		var doms []string
		if json.Unmarshal(rawDomains, &doms) == nil && len(doms) > 0 {
			allowed = map[string]bool{}
			for _, d := range doms {
				if d = strings.TrimSpace(d); d != "" {
					allowed[d] = true
				}
			}
		}
	}
	for pat, doms := range s.ScopeVisibility {
		if strings.TrimSpace(pat) == "" {
			return fmt.Errorf("scope_visibility has empty pattern")
		}
		if len(doms) == 0 {
			return fmt.Errorf("scope_visibility for %q must list at least one domain", pat)
		}
		for _, d := range doms {
			if !allowed[strings.TrimSpace(d)] {
				return fmt.Errorf("scope_visibility domain %q for %q is not in configured domains", d, pat)
			}
		}
	}
	if rawWA, ok := doc["web_accounts"]; ok && len(rawWA) > 0 && strings.TrimSpace(string(rawWA)) != "null" {
		var accts []struct {
			Provider, AccountKey, Scope, Domain string
		}
		if json.Unmarshal(rawWA, &accts) == nil {
			probe := Settings{Domains: []string{}, ScopeVisibility: s.ScopeVisibility}
			for d := range allowed {
				probe.Domains = append(probe.Domains, d)
			}
			for _, a := range accts {
				if a.Domain == "" {
					continue
				}
				scope := strings.TrimSpace(a.Scope)
				if scope == "" {
					scope = "workspace:general"
				}
				vis := probe.VisibleDomains(scope)
				okDom := false
				for _, vd := range vis {
					if vd == a.Domain {
						okDom = true
						break
					}
				}
				if !okDom {
					return fmt.Errorf("web_account (%s, %s) domain %q conflicts with scope_visibility for %q", a.Provider, a.AccountKey, a.Domain, scope)
				}
			}
		}
	}
	return nil
}
