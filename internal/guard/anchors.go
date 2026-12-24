package guard

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// AnchorKind classifies validated provenance URI anchors.
type AnchorKind string

const (
	AnchorH8CMessage    AnchorKind = "h8c_message"
	AnchorH8CPendingMCP AnchorKind = "h8c_pending_mcp"
	AnchorCLI           AnchorKind = "cli"
	AnchorJSONL         AnchorKind = "jsonl"
	AnchorGit           AnchorKind = "git"
	AnchorNote          AnchorKind = "note"
	AnchorLegacy        AnchorKind = "legacy"
)

var (
	reAnchorEnvelope = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://[^\s\[\],]+$`)
	reH8CMessage     = regexp.MustCompile(`^h8c://[^/\s]+/[^:\s]+:[^@#\s]+(@r[1-9][0-9]*)?#id[1-9][0-9]*$`)
	reH8CPendingMCP  = regexp.MustCompile(`^h8c://[^/\s]+/[^:\s]+:[^@#\s]+@t[1-9][0-9]*$`)
	reCLIAnchor      = regexp.MustCompile(`^cli://[^/@\s]+@t[1-9][0-9]*$`)
	reGitAnchor      = regexp.MustCompile(`^git://[^@\s]+@[0-9a-f]{7,40}$`)
	reNoteAnchor     = regexp.MustCompile(`^note://n_[0-9]{8}_[a-z0-9]+$`)
	reLegacyOrJSONL  = regexp.MustCompile(`^(legacy|jsonl)://[^#\s]+#L[1-9][0-9]*$`)
	reNoteCitation   = regexp.MustCompile(`note://[^\s\[\],，。；）)]*`)
	reNoteDateInLine = regexp.MustCompile(`note://n_([0-9]{8})_[a-z0-9]+`)
	reSessionKey     = regexp.MustCompile(`^[^/:\s\[\],@#]+:[^/@#\s\[\],]+$`)
)

func hasControlOrTraversal(s string) bool {
	if strings.ContainsFunc(s, unicode.IsControl) {
		return true
	}
	target := s
	if _, rest, ok := strings.Cut(target, "://"); ok {
		target = rest
	}
	if before, _, ok := strings.Cut(target, "#"); ok {
		target = before
	}
	if slash := strings.LastIndexByte(target, '/'); slash >= 0 {
		if at := strings.IndexByte(target[slash+1:], '@'); at >= 0 {
			target = target[:slash+1+at]
		}
	} else if before, _, ok := strings.Cut(target, "@"); ok {
		target = before
	}
	for _, seg := range strings.FieldsFunc(target, func(r rune) bool {
		return r == '/' || r == '\\' || r == ':'
	}) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// ValidateSessionKey validates a session key in <agent>:<id> format (including
// multi-colon keys like webchat:<provider>:<convID>) without whitespace,
// control characters, path traversal (".."), or URI delimiters (/, @, #, [, ], ,).
// Placeholder keys such as "mcp:default" are syntactically valid pending back-binding.
func ValidateSessionKey(sessionKey string) error {
	trimmed := strings.TrimSpace(sessionKey)
	if hasControlOrTraversal(trimmed) || !reSessionKey.MatchString(trimmed) {
		return fmt.Errorf("invalid session_key %q (expected <agent>:<id> without whitespace, control chars, '..', or URI delimiters)", sessionKey)
	}
	return nil
}

// ClassifyAnchor validates an anchor URI against all protocol RE2 regexes from doc 01 §II.
// It strictly rejects #id0, legacy @g<gen>, malformed schemes, control chars, '..', and whitespace.
func ClassifyAnchor(anchor string) (AnchorKind, error) {
	if hasControlOrTraversal(anchor) || !reAnchorEnvelope.MatchString(anchor) {
		return "", fmt.Errorf("invalid anchor format %q", anchor)
	}
	scheme, _, _ := strings.Cut(anchor, "://")
	switch scheme {
	case "h8c":
		if reH8CMessage.MatchString(anchor) {
			return AnchorH8CMessage, nil
		}
		if reH8CPendingMCP.MatchString(anchor) {
			return AnchorH8CPendingMCP, nil
		}
		return "", fmt.Errorf("invalid h8c anchor %q (expected h8c://<node>/<session_key>[@r<rev>]#id<pos_int> or @t<unix_ms>)", anchor)
	case "cli":
		if reCLIAnchor.MatchString(anchor) {
			return AnchorCLI, nil
		}
		return "", fmt.Errorf("invalid cli anchor %q (expected cli://<node>@t<unix_ms>)", anchor)
	case "git":
		if reGitAnchor.MatchString(anchor) {
			return AnchorGit, nil
		}
		return "", fmt.Errorf("invalid git anchor %q (expected git://<repo_slug>@<sha7..40>)", anchor)
	case "note":
		if reNoteAnchor.MatchString(anchor) {
			return AnchorNote, nil
		}
		return "", fmt.Errorf("invalid note anchor %q (expected note://n_YYYYMMDD_<alnum>)", anchor)
	case "legacy":
		if reLegacyOrJSONL.MatchString(anchor) {
			return AnchorLegacy, nil
		}
		return "", fmt.Errorf("invalid legacy anchor %q (expected legacy://<archive>#L<pos_int>)", anchor)
	case "jsonl":
		if reLegacyOrJSONL.MatchString(anchor) {
			return AnchorJSONL, nil
		}
		return "", fmt.Errorf("invalid jsonl anchor %q (expected jsonl://<locator>#L<pos_int>)", anchor)
	default:
		return "", fmt.Errorf("unsupported anchor scheme %q in %q", scheme, anchor)
	}
}

// IsPendingMCPAnchor reports whether anchor is a deferred-binding MCP @t<unix_ms> anchor.
func IsPendingMCPAnchor(anchor string) bool {
	return reH8CPendingMCP.MatchString(anchor)
}

// ValidateAnchor allows pending MCP @t anchors only while an operation is queued.
func ValidateAnchor(anchor string, allowPendingMCP bool) error {
	kind, err := ClassifyAnchor(anchor)
	if err != nil {
		return err
	}
	if kind == AnchorH8CPendingMCP && !allowPendingMCP {
		return fmt.Errorf("pending MCP @t anchor %q is forbidden in spine.db core tables; must back-bind to #id<msg_id>", anchor)
	}
	return nil
}

// ValidateAuthorityAnchor validates an anchor used as human authority_anchor on slot_rules or decided event_notes.
// git:// and note:// can never serve as sole human authority anchors.
func ValidateAuthorityAnchor(anchor string, allowPendingMCP bool) error {
	kind, err := ClassifyAnchor(anchor)
	if err != nil {
		return err
	}
	switch kind {
	case AnchorH8CMessage, AnchorCLI, AnchorLegacy, AnchorJSONL:
		return nil
	case AnchorH8CPendingMCP:
		if allowPendingMCP {
			return nil
		}
		return fmt.Errorf("pending MCP @t anchor %q cannot be written directly as spine.db authority_anchor", anchor)
	default:
		return fmt.Errorf("anchor %q (kind %s) cannot serve as human authority_anchor", anchor, kind)
	}
}

// ValidateTrunkAnchor validates anchors stored in trunk_nodes.anchors_json.
// L0/L1/L2 must reference leaf provenance anchors, never note://, pending MCP @t, or self IDs.
func ValidateTrunkAnchor(anchor string) error {
	kind, err := ClassifyAnchor(anchor)
	if err != nil {
		return err
	}
	switch kind {
	case AnchorH8CMessage, AnchorCLI, AnchorGit, AnchorLegacy, AnchorJSONL:
		return nil
	default:
		return fmt.Errorf("trunk anchor %q (kind %s) must be a leaf provenance anchor", anchor, kind)
	}
}

// NoteCitations includes malformed references so they cannot silently pass
// the existence check by sharing a prefix with a valid note ID.
func NoteCitations(text string) []string {
	return reNoteCitation.FindAllString(text, -1)
}

// ExtractNoteAnchorDates returns unique YYYYMMDD date prefixes from note:// citations in text.
func ExtractNoteAnchorDates(text string) []string {
	matches := reNoteDateInLine.FindAllStringSubmatch(text, -1)
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		d := m[1]
		if _, ok := seen[d]; ok {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out
}
