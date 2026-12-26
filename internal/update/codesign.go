package update

import (
	"context"
	"fmt"
	"strings"
)

const (
	DefaultCodeSignIdentifier = "io.github.hebi8.h8s"
	developerIDRequirement    = `anchor apple generic and identifier "` + DefaultCodeSignIdentifier + `" and certificate 1[field.1.2.840.113635.100.6.2.6] and certificate leaf[field.1.2.840.113635.100.6.1.13]`
)

type CodeSignInfo struct {
	AdHoc                                 bool
	Identifier, Authority, TeamIdentifier string
}

func ParseCodeSignOutput(output string) CodeSignInfo {
	var info CodeSignInfo
	for line := range strings.SplitSeq(output, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch key {
		case "Signature":
			info.AdHoc = strings.EqualFold(value, "adhoc")
		case "Identifier":
			info.Identifier = value
		case "Authority": // Leaf certificate first.
			if info.Authority == "" {
				info.Authority = value
			}
		case "TeamIdentifier":
			if value != "" && !strings.EqualFold(value, "not set") {
				info.TeamIdentifier = value
			}
		}
	}
	return info
}

func designatedRequirement(output string) string {
	var implicit string
	for line := range strings.SplitSeq(output, "\n") {
		line = strings.TrimSpace(line)
		if req, ok := strings.CutPrefix(line, "designated => "); ok {
			return req
		}
		if req, ok := strings.CutPrefix(line, "# designated => "); ok {
			implicit = req
		}
	}
	return implicit
}

func (u *Updater) inspectSignature(ctx context.Context, target string) (CodeSignInfo, error) {
	out, err := u.codesign(ctx, "-dvvv", target)
	if err != nil {
		if strings.Contains(strings.ToLower(string(out)), "not signed") {
			return CodeSignInfo{}, nil
		}
		return CodeSignInfo{}, fmt.Errorf("inspect signature of %s: %w: %s", target, err, out)
	}
	return ParseCodeSignOutput(string(out)), nil
}

func (u *Updater) sign(ctx context.Context, path, staged, identity string) (string, error) {
	info, err := u.inspectSignature(ctx, path)
	if err != nil {
		return "", err
	}
	identifier := DefaultCodeSignIdentifier
	if !info.AdHoc && info.Authority != "" && info.Identifier != "" {
		identifier = info.Identifier
	}
	verify := []string{"--verify", staged}
	if identity == "" {
		if !info.AdHoc && info.Authority != "" {
			out, err := u.codesign(ctx, "-d", "-r-", path)
			if req := designatedRequirement(string(out)); err == nil && req != "" {
				verify = []string{"--verify", "-R=" + req, staged}
				if _, err := u.codesign(ctx, verify...); err == nil {
					return info.Authority, nil
				}
			}
		}
		stagedInfo, err := u.inspectSignature(ctx, staged)
		if err != nil {
			return "", err
		}
		if !stagedInfo.AdHoc && stagedInfo.Authority != "" {
			if info.TeamIdentifier != "" {
				return "", fmt.Errorf("staged binary does not satisfy installed signature requirement")
			}
			if out, err := u.codesign(ctx, "--verify", "--strict", "-R="+developerIDRequirement, staged); err != nil {
				return "", fmt.Errorf("verify pre-signed binary: %w: %s", err, out)
			}
			return stagedInfo.Authority, nil
		}
		if !info.AdHoc && info.Authority != "" {
			identity = info.Authority
		}
	}
	args := []string{"-s", "-", "-f"}
	if identity != "" && identity != "-" {
		args = []string{"--force", "--sign", identity}
	} else {
		identity = "-"
	}
	args = append(args, "--identifier", identifier, staged)
	if out, err := u.codesign(ctx, args...); err != nil {
		return "", fmt.Errorf("sign updated binary with %q: %w: %s", identity, err, out)
	}
	if out, err := u.codesign(ctx, verify...); err != nil {
		return "", fmt.Errorf("verify updated binary: %w: %s", err, out)
	}
	return identity, nil
}
