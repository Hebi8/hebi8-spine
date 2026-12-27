package spine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ConfigSettings exposes editable global hebi8-spine config.json fields while
// preserving all unknown keys losslessly during writes.
type ConfigSettings struct {
	Topology                  string              `json:"topology,omitempty"`
	SyncURL                   string              `json:"sync_url,omitempty"`
	Budgets                   PrismBudgets        `json:"budgets"`
	IgnoreApps                []string            `json:"ignore_apps"`
	ScopeVisibility           map[string][]string `json:"scope_visibility,omitempty"`
	ScopeVisibilityConfigured bool                `json:"scope_visibility_configured"`
}

// BudgetsPatch allows key-by-key merging into config.json budgets without clobbering unedited fields.
type BudgetsPatch struct {
	CompanionTotal *int `json:"companion_total,omitempty"`
	CraftTotal     *int `json:"craft_total,omitempty"`
	WorkerTotal    *int `json:"worker_total,omitempty"`
	RedlineMax     *int `json:"redline_max,omitempty"`
	Section1Max    *int `json:"section1_max,omitempty"`
	Section2Max    *int `json:"section2_max,omitempty"`
	Section3Max    *int `json:"section3_max,omitempty"`
}

// ConfigSettingsPatch contains optional fields to update in config.json.
type ConfigSettingsPatch struct {
	Topology        *string              `json:"topology,omitempty"`
	SyncURL         *string              `json:"sync_url,omitempty"`
	Budgets         *BudgetsPatch        `json:"budgets,omitempty"`
	IgnoreApps      *[]string            `json:"ignore_apps,omitempty"`
	ScopeVisibility *map[string][]string `json:"scope_visibility,omitempty"`
}

func (b *Bridge) readRawConfig() (map[string]json.RawMessage, error) {
	raw, err := os.ReadFile(b.paths.H8SConfigFile())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, err
	}
	doc := map[string]json.RawMessage{}
	if len(raw) == 0 {
		return doc, nil
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func decodeConfigSettingsDoc(doc map[string]json.RawMessage) ConfigSettings {
	out := ConfigSettings{
		Budgets:    defaultPrismBudgets(),
		IgnoreApps: []string{},
	}
	if v, ok := doc["topology"]; ok {
		_ = json.Unmarshal(v, &out.Topology)
	}
	if v, ok := doc["sync"]; ok {
		var syncCfg struct {
			URL string `json:"url"`
		}
		if json.Unmarshal(v, &syncCfg) == nil {
			out.SyncURL = syncCfg.URL
		}
	}
	if v, ok := doc["budgets"]; ok {
		var bud PrismBudgets
		if json.Unmarshal(v, &bud) == nil {
			mergeBudgets(&out.Budgets, bud)
		}
	}
	if v, ok := doc["source"]; ok {
		var src struct {
			IgnoreApps []string `json:"ignore_apps"`
		}
		if json.Unmarshal(v, &src) == nil && src.IgnoreApps != nil {
			out.IgnoreApps = src.IgnoreApps
		}
	}
	if v, ok := doc["scope_visibility"]; ok && len(v) > 0 && string(v) != "null" {
		var sv map[string][]string
		if json.Unmarshal(v, &sv) == nil && sv != nil {
			out.ScopeVisibility = sv
			out.ScopeVisibilityConfigured = true
		}
	}
	return out
}

// LoadConfigSettings returns the structured global settings view from config.json.
func (b *Bridge) LoadConfigSettings() (ConfigSettings, error) {
	doc, err := b.readRawConfig()
	if err != nil {
		return ConfigSettings{}, err
	}
	return decodeConfigSettingsDoc(doc), nil
}

// SaveConfigSettings atomically merges patch fields into config.json under the shared
// editMu + config.json.lock critical section used by accounts_sync.go.
func (b *Bridge) SaveConfigSettings(patch ConfigSettingsPatch) (ConfigSettings, error) {
	if patch.Topology != nil {
		t := strings.TrimSpace(*patch.Topology)
		if t != "" && t != "local" && t != "hub-edge" {
			return ConfigSettings{}, fmt.Errorf("invalid topology %q (expected local or hub-edge)", t)
		}
	}
	b.editMu.Lock()
	defer b.editMu.Unlock()

	var result ConfigSettings
	err := b.withH8SConfigLock(func() error {
		doc, err := b.readRawConfig()
		if err != nil {
			return err
		}
		marshalSet := func(key string, val any) error {
			encoded, merr := json.Marshal(val)
			if merr != nil {
				return merr
			}
			doc[key] = encoded
			return nil
		}
		unmarshalMap := func(key string) map[string]json.RawMessage {
			m := map[string]json.RawMessage{}
			if existing, ok := doc[key]; ok && len(existing) > 0 && strings.TrimSpace(string(existing)) != "null" {
				_ = json.Unmarshal(existing, &m)
			}
			if m == nil {
				m = map[string]json.RawMessage{}
			}
			return m
		}
		if patch.Topology != nil {
			if err := marshalSet("topology", strings.TrimSpace(*patch.Topology)); err != nil {
				return err
			}
		}
		if patch.SyncURL != nil || patch.Topology != nil {
			syncMap := unmarshalMap("sync")
			if patch.SyncURL != nil {
				rawURL, merr := json.Marshal(strings.TrimSpace(*patch.SyncURL))
				if merr != nil {
					return merr
				}
				syncMap["url"] = rawURL
			}
			var curTopo, curURL, curTransport string
			if v, ok := doc["topology"]; ok {
				_ = json.Unmarshal(v, &curTopo)
			}
			if v, ok := syncMap["url"]; ok {
				_ = json.Unmarshal(v, &curURL)
			}
			if v, ok := syncMap["transport"]; ok {
				_ = json.Unmarshal(v, &curTransport)
			}
			curURL = strings.ToLower(strings.TrimSpace(curURL))
			if curTopo == "hub-edge" && (strings.HasPrefix(curURL, "http://") || strings.HasPrefix(curURL, "https://")) && (curTransport == "" || curTransport == "local") {
				syncMap["transport"] = json.RawMessage(`"http"`)
			}
			if patch.SyncURL != nil || len(syncMap) > 0 {
				if err := marshalSet("sync", syncMap); err != nil {
					return err
				}
			}
		}
		if patch.Budgets != nil {
			budMap := unmarshalMap("budgets")
			for k, ptr := range map[string]*int{
				"companion_total": patch.Budgets.CompanionTotal, "craft_total": patch.Budgets.CraftTotal,
				"worker_total": patch.Budgets.WorkerTotal, "redline_max": patch.Budgets.RedlineMax,
				"section1_max": patch.Budgets.Section1Max, "section2_max": patch.Budgets.Section2Max, "section3_max": patch.Budgets.Section3Max,
			} {
				if ptr == nil {
					continue
				}
				if *ptr <= 0 {
					return fmt.Errorf("budgets.%s must be positive (got %d)", k, *ptr)
				}
				enc, merr := json.Marshal(*ptr)
				if merr != nil {
					return merr
				}
				budMap[k] = enc
			}
			if err := marshalSet("budgets", budMap); err != nil {
				return err
			}
		}
		if patch.ScopeVisibility != nil {
			if err := marshalSet("scope_visibility", *patch.ScopeVisibility); err != nil {
				return err
			}
		}
		if patch.IgnoreApps != nil {
			srcMap := unmarshalMap("source")
			rawApps, merr := json.Marshal(*patch.IgnoreApps)
			if merr != nil {
				return merr
			}
			srcMap["ignore_apps"] = rawApps
			if err := marshalSet("source", srcMap); err != nil {
				return err
			}
		}
		merged := decodeConfigSettingsDoc(doc)
		if err := validateMergedConfigSettings(doc, merged); err != nil {
			return err
		}
		encoded, merr := json.MarshalIndent(doc, "", "  ")
		if merr != nil {
			return merr
		}
		if err := atomicWriteFile(b.paths.H8SConfigFile(), append(encoded, '\n')); err != nil {
			return err
		}
		result = merged
		return nil
	})
	return result, err
}
