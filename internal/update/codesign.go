package update

import (
	"context"
	"fmt"
	"strings"
)

const DefaultCodeSignIdentifier = "io.github.hebi8.h8s"

type CodeSignInfo struct {
	AdHoc                 bool
	Identifier, Authority string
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

func (u *Updater) sign(ctx context.Context, path, staged, identity string) (string, error) {
	out, err := u.codesign(ctx, "-dvvv", path)
	if err != nil && !strings.Contains(strings.ToLower(string(out)), "not signed") {
		return "", fmt.Errorf("inspect existing signature: %w: %s", err, out)
	}
	info := ParseCodeSignOutput(string(out))
	identifier := DefaultCodeSignIdentifier
	verify := []string{"--verify", staged}
	args := []string{"-s", "-", "-f"}
	if !info.AdHoc && info.Authority != "" {
		if info.Identifier != "" {
			identifier = info.Identifier
		}
		if identity == "" {
			identity = info.Authority
			out, err = u.codesign(ctx, "-d", "-r-", path)
			if req := designatedRequirement(string(out)); err == nil && req != "" {
				verify = []string{"--verify", "-R=" + req, staged}
				if _, err := u.codesign(ctx, verify...); err == nil {
					return identity, nil
				}
			}
		}
	}
	if identity != "" {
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
