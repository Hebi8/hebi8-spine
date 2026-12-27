package stack

import (
	"context"
	"fmt"
	"strings"
)

const (
	AppCodeSignIdentifier = "com.hebi8.spine-client"
	devIDAuthorityPrefix  = "Developer ID Application:"
)

// CodeSignSummary summarizes macOS codesign metadata for a binary or .app bundle.
type CodeSignSummary struct {
	Signed     bool   `json:"signed"`
	AdHoc      bool   `json:"adhoc"`
	Identifier string `json:"identifier,omitempty"`
	Authority  string `json:"authority,omitempty"`
	TeamID     string `json:"team_id,omitempty"`
}

// IsDeveloperID reports whether the signature is a real Apple Developer ID Application signature
// with a non-empty Apple TeamIdentifier (not ad-hoc and not an arbitrary local self-signed cert).
func (c CodeSignSummary) IsDeveloperID() bool {
	return c.Signed && !c.AdHoc && c.TeamID != "" && strings.HasPrefix(c.Authority, devIDAuthorityPrefix)
}

func developerIDRequirement(identifier, teamID string) string {
	req := fmt.Sprintf(
		`anchor apple generic and identifier "%s" and certificate 1[field.1.2.840.113635.100.6.2.6] /* exists */ and certificate leaf[field.1.2.840.113635.100.6.1.13] /* exists */`,
		identifier,
	)
	if t := strings.TrimSpace(teamID); t != "" {
		req += fmt.Sprintf(` and certificate leaf[subject.OU] = "%s"`, t)
	}
	return req
}

// ParseCodeSignOutput parses `codesign -dvvv` stderr/combined output.
func ParseCodeSignOutput(output string) CodeSignSummary {
	var info CodeSignSummary
	for line := range strings.SplitSeq(output, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "Signature":
			if strings.EqualFold(value, "adhoc") {
				info.AdHoc = true
				info.Signed = true
			}
		case "Identifier":
			info.Identifier = value
		case "Authority": // Leaf certificate appears first.
			if info.Authority == "" && value != "" {
				info.Authority = value
				info.Signed = true
			}
		case "TeamIdentifier":
			if value != "" && !strings.EqualFold(value, "not set") {
				info.TeamID = value
			}
		}
	}
	if info.Authority != "" {
		info.AdHoc = false
		info.Signed = true
	}
	return info
}

func (m *Manager) inspectCodeSign(ctx context.Context, target string) (CodeSignSummary, error) {
	if m.goos != "darwin" || strings.TrimSpace(target) == "" {
		return CodeSignSummary{}, nil
	}
	out, err := m.runCmd(ctx, nil, "codesign", "-dvvv", target)
	if err != nil {
		lower := strings.ToLower(string(out))
		if strings.Contains(lower, "not signed") {
			return CodeSignSummary{}, nil
		}
		return CodeSignSummary{}, fmt.Errorf("codesign inspect %s: %w (%s)", target, err, strings.TrimSpace(string(out)))
	}
	return ParseCodeSignOutput(string(out)), nil
}

// prepareStagedBinarySignature validates a downloaded CLI binary on macOS while strictly
// preserving any valid Apple Developer ID Application signature (never overwriting with ad-hoc),
// enforcing component identifier and TeamIdentifier continuity, and rejecting inspection errors
// or untrusted non-Developer-ID certificate authorities.
func (m *Manager) prepareStagedBinarySignature(ctx context.Context, existingPath, stagedPath, expectedIdentifier string) (CodeSignSummary, error) {
	if m.goos != "darwin" {
		return CodeSignSummary{}, nil
	}
	var existingInfo CodeSignSummary
	if existingPath != "" && isExecutableFile(existingPath) {
		info, err := m.inspectCodeSign(ctx, existingPath)
		if err != nil {
			return CodeSignSummary{}, fmt.Errorf("inspect existing binary signature: %w", err)
		}
		existingInfo = info
	}

	stagedInfo, err := m.inspectCodeSign(ctx, stagedPath)
	if err != nil {
		return CodeSignSummary{}, err
	}

	if stagedInfo.IsDeveloperID() {
		if expectedIdentifier != "" && stagedInfo.Identifier != expectedIdentifier {
			return CodeSignSummary{}, fmt.Errorf("staged binary identifier %q does not match expected %q", stagedInfo.Identifier, expectedIdentifier)
		}
		if existingInfo.TeamID != "" && stagedInfo.TeamID != existingInfo.TeamID {
			return CodeSignSummary{}, fmt.Errorf("refusing signature team mismatch: existing=%q staged=%q", existingInfo.TeamID, stagedInfo.TeamID)
		}
		req := developerIDRequirement(expectedIdentifier, existingInfo.TeamID)
		if out, verr := m.runCmd(ctx, nil, "codesign", "--verify", "--strict", "-R="+req, stagedPath); verr != nil {
			return CodeSignSummary{}, fmt.Errorf("verify Developer ID signature: %w (%s)", verr, strings.TrimSpace(string(out)))
		}
		return stagedInfo, nil
	}

	if existingInfo.IsDeveloperID() || existingInfo.TeamID != "" {
		return CodeSignSummary{}, fmt.Errorf("refusing to replace Developer ID binary (team %s) with non-Developer-ID binary", existingInfo.TeamID)
	}

	if stagedInfo.Signed && !stagedInfo.AdHoc {
		return CodeSignSummary{}, fmt.Errorf("rejecting untrusted non-Developer-ID signature authority %q (team=%q)", stagedInfo.Authority, stagedInfo.TeamID)
	}

	if stagedInfo.Signed && stagedInfo.AdHoc {
		if expectedIdentifier != "" && stagedInfo.Identifier != "" && stagedInfo.Identifier != expectedIdentifier {
			return CodeSignSummary{}, fmt.Errorf("staged ad-hoc binary identifier %q does not match expected %q", stagedInfo.Identifier, expectedIdentifier)
		}
		if out, verr := m.runCmd(ctx, nil, "codesign", "--verify", "--strict", stagedPath); verr != nil {
			return CodeSignSummary{}, fmt.Errorf("verify ad-hoc binary signature: %w (%s)", verr, strings.TrimSpace(string(out)))
		}
		return stagedInfo, nil
	}

	// Completely unsigned binary in release archive -> ad-hoc sign locally.
	args := []string{"--force", "--sign", "-"}
	if expectedIdentifier != "" {
		args = append(args, "--identifier", expectedIdentifier)
	}
	args = append(args, stagedPath)
	if out, serr := m.runCmd(ctx, nil, "codesign", args...); serr != nil {
		return CodeSignSummary{}, fmt.Errorf("ad-hoc codesign %s: %w (%s)", stagedPath, serr, strings.TrimSpace(string(out)))
	}
	if out, verr := m.runCmd(ctx, nil, "codesign", "--verify", "--strict", stagedPath); verr != nil {
		return CodeSignSummary{}, fmt.Errorf("verify ad-hoc codesign %s: %w (%s)", stagedPath, verr, strings.TrimSpace(string(out)))
	}
	return m.inspectCodeSign(ctx, stagedPath)
}

// verifyStagedAppBundleSignature validates a staged Spine.app bundle and enforces
// Apple Developer ID Application requirements, bundle identifier, and TeamIdentifier continuity.
func (m *Manager) verifyStagedAppBundleSignature(ctx context.Context, existingAppPath, stagedAppPath string) (CodeSignSummary, error) {
	if m.goos != "darwin" {
		return CodeSignSummary{}, nil
	}
	var existingInfo CodeSignSummary
	if existingAppPath != "" && dirExists(existingAppPath) {
		info, err := m.inspectCodeSign(ctx, existingAppPath)
		if err != nil {
			return CodeSignSummary{}, fmt.Errorf("inspect existing Spine.app signature: %w", err)
		}
		existingInfo = info
	}

	stagedInfo, err := m.inspectCodeSign(ctx, stagedAppPath)
	if err != nil {
		return CodeSignSummary{}, err
	}

	if stagedInfo.IsDeveloperID() {
		if stagedInfo.Identifier != AppCodeSignIdentifier {
			return CodeSignSummary{}, fmt.Errorf("staged Spine.app identifier %q does not match expected %q", stagedInfo.Identifier, AppCodeSignIdentifier)
		}
		if existingInfo.TeamID != "" && stagedInfo.TeamID != existingInfo.TeamID {
			return CodeSignSummary{}, fmt.Errorf("staged Spine.app TeamIdentifier %q does not match installed %q", stagedInfo.TeamID, existingInfo.TeamID)
		}
		req := developerIDRequirement(AppCodeSignIdentifier, existingInfo.TeamID)
		if out, verr := m.runCmd(ctx, nil, "codesign", "--verify", "--deep", "--strict", "-R="+req, stagedAppPath); verr != nil {
			return CodeSignSummary{}, fmt.Errorf("verify staged Spine.app Developer ID signature: %w (%s)", verr, strings.TrimSpace(string(out)))
		}
		return stagedInfo, nil
	}

	if existingInfo.IsDeveloperID() || existingInfo.TeamID != "" {
		return CodeSignSummary{}, fmt.Errorf("refusing to replace Developer ID Spine.app (team %s) with non-Developer-ID bundle", existingInfo.TeamID)
	}

	if stagedInfo.Signed && !stagedInfo.AdHoc {
		return CodeSignSummary{}, fmt.Errorf("rejecting Spine.app with untrusted non-Developer-ID authority %q", stagedInfo.Authority)
	}

	if stagedInfo.Identifier != "" && stagedInfo.Identifier != AppCodeSignIdentifier {
		return CodeSignSummary{}, fmt.Errorf("staged Spine.app identifier %q does not match expected %q", stagedInfo.Identifier, AppCodeSignIdentifier)
	}
	if out, verr := m.runCmd(ctx, nil, "codesign", "--verify", "--deep", "--strict", stagedAppPath); verr != nil {
		return CodeSignSummary{}, fmt.Errorf("verify staged Spine.app signature: %w (%s)", verr, strings.TrimSpace(string(out)))
	}
	return stagedInfo, nil
}
