package config

import (
	"encoding/json"
	"fmt"
	"os"
)

// StaticSync describes the instructions actually exported for a host. Keep it
// beside the snapshot so a standalone MCP server needs no local CLI profile.
type StaticSync struct {
	Rev            int64                 `json:"static_synced_rev"`
	Epoch          string                `json:"epoch"`
	Scope          string                `json:"scope"`
	VisibleDomains []string              `json:"visible_domains"`
	Core           []string              `json:"core"`
	Rules          map[string]StaticRule `json:"rules"`
}

type StaticRule struct {
	Number  int    `json:"number"`
	Version string `json:"version"`
}

func (s StaticSync) Save(snapshotPath string) error {
	if s.Rev <= 0 {
		return fmt.Errorf("cannot mark static instructions synced without a snapshot")
	}
	return saveJSON(snapshotPath+".static.json", s)
}

// An absent or unusable marker cannot prove that any rules were pasted.
func ReadStaticSync(snapshotPath, epoch string, rev int64) StaticSync {
	var s StaticSync
	data, err := os.ReadFile(snapshotPath + ".static.json")
	if err != nil || json.Unmarshal(data, &s) != nil || s.Epoch != epoch || s.Rev <= 0 || s.Rev > rev {
		return StaticSync{}
	}
	return s
}
