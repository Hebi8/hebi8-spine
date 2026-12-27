package spine

import (
	"slices"
	"strings"
)

func matchPrismScopeFilter(filter, scope string) bool {
	f := strings.TrimSpace(filter)
	if f == "" || f == "*" {
		return true
	}
	if strings.HasSuffix(f, "*") {
		return strings.HasPrefix(scope, strings.TrimSuffix(f, "*"))
	}
	return f == scope
}

func buildPrismItems(view View, visible []string, scope, xmlText string) []PrismItem {
	items := []PrismItem{}
	for _, r := range view.SlotRules {
		status := "included"
		isProtected := strings.EqualFold(r.Category, "redline") ||
			strings.EqualFold(r.Category, "intentional") ||
			strings.Contains(strings.ToLower(r.SlotKey), "redline")
		if !r.Active {
			status = "inactive"
		} else if r.Domain != "" && len(visible) > 0 && !slices.Contains(visible, r.Domain) {
			status = "domain_isolated"
		} else if !matchPrismScopeFilter(r.ScopeFilter, scope) {
			status = "scope_filtered"
		} else if isProtected {
			status = "pinned_never_clipped"
		} else if xmlText != "" && r.Statement != "" && !strings.Contains(xmlText, r.Statement) {
			status = "budget_folded"
		}
		items = append(items, PrismItem{ID: r.SlotKey, Kind: "rule", Title: r.SlotKey + ": " + r.Statement, Domain: r.Domain, Status: status})
	}
	for _, w := range view.OpenWorks {
		status := "included"
		if w.Status != "" && !strings.EqualFold(w.Status, "open") && !strings.EqualFold(w.Status, "active") {
			status = "inactive"
		} else if w.Domain != "" && len(visible) > 0 && !slices.Contains(visible, w.Domain) {
			status = "domain_isolated"
		} else if xmlText != "" && w.WorkKey != "" && !strings.Contains(xmlText, w.WorkKey) {
			status = "budget_folded"
		}
		items = append(items, PrismItem{ID: w.WorkKey, Kind: "open_work", Title: w.WorkKey + ": " + w.Summary, Domain: w.Domain, Status: status})
	}
	return items
}
