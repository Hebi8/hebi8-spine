package guard

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	reTrailingNoteRefs = regexp.MustCompile(`\s*\[note://n_[0-9]{8}_[a-z0-9]+(?:\s*,\s*note://n_[0-9]{8}_[a-z0-9]+)*\][。.\s]*$`)
	reSemver           = regexp.MustCompile(`\bv?\d+\.\d+\.\d+(-[a-z0-9.]+)?\b`)
	reHexCandidate     = regexp.MustCompile(`\b[0-9a-f]{7,40}\b`)
	reIPv4Port         = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b`)
	reMultiLevelPath   = regexp.MustCompile(`(/[a-zA-Z0-9._-]+){2,}`)
	reTransientStatus  = regexp.MustCompile(`未\s*push|待合并|待提交|正在运行|容器内存|PR\s*#\d+|(?i:\bunpushed\b|\bpending\s+merge\b)`)
)

// StripTrailingNoteCitations strips trailing [note://...] citations from each line
// before running anti-staleness checks (doc 01 §III.2.A).
func StripTrailingNoteCitations(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = reTrailingNoteRefs.ReplaceAllString(line, "")
	}
	return strings.Join(lines, "\n")
}

// HasMixedHexSHA reports whether text contains a 7..40 char lowercase hex token that
// has at least one digit [0-9] AND at least one hex letter [a-f].
func HasMixedHexSHA(text string) bool {
	matches := reHexCandidate.FindAllString(text, -1)
	for _, m := range matches {
		hasDigit := false
		hasHexAlpha := false
		for i := 0; i < len(m); i++ {
			c := m[i]
			if c >= '0' && c <= '9' {
				hasDigit = true
			} else if c >= 'a' && c <= 'f' {
				hasHexAlpha = true
			}
		}
		if hasDigit && hasHexAlpha {
			return true
		}
	}
	return false
}

// ValidateCoreAntiStaleness applies all 5 anti-staleness classes to self.md / counterpart.md.
func ValidateCoreAntiStaleness(text string) error {
	cleaned := StripTrailingNoteCitations(text)
	if reSemver.MatchString(cleaned) {
		return fmt.Errorf("anti-staleness guard rejected core file: semantic version number detected")
	}
	if HasMixedHexSHA(cleaned) {
		return fmt.Errorf("anti-staleness guard rejected core file: git/hex commit SHA detected")
	}
	if reIPv4Port.MatchString(cleaned) {
		return fmt.Errorf("anti-staleness guard rejected core file: IPv4 address/port detected")
	}
	if reMultiLevelPath.MatchString(cleaned) {
		return fmt.Errorf("anti-staleness guard rejected core file: multi-level filesystem path detected")
	}
	if reTransientStatus.MatchString(cleaned) {
		return fmt.Errorf("anti-staleness guard rejected core file: transient ticket/work-in-progress status detected")
	}
	return nil
}

// ValidateSlotRuleAntiStaleness applies slot_rules anti-staleness rules:
// blocks secrets, mixed hex SHAs, and transient status words, while explicitly allowing
// paths, IPs, semver, and lexicon "<short>=<exp1>|<exp2>" syntax.
func ValidateSlotRuleAntiStaleness(category, statement, premise string) error {
	var errs []string
	if err := ValidateNoSecrets("slot_rules.statement", statement); err != nil {
		errs = append(errs, err.Error())
	}
	if err := ValidateNoSecrets("slot_rules.premise", premise); err != nil {
		errs = append(errs, err.Error())
	}
	combined := StripTrailingNoteCitations(statement + "\n" + premise)
	if HasMixedHexSHA(combined) {
		errs = append(errs, "anti-staleness guard rejected slot_rule: commit SHA detected")
	}
	if reTransientStatus.MatchString(combined) {
		errs = append(errs, "anti-staleness guard rejected slot_rule: transient ticket/work-in-progress status detected")
	}
	if category == "lexicon" {
		lhs, rhs, ok := strings.Cut(statement, "=")
		if !ok || strings.TrimSpace(lhs) == "" || strings.TrimSpace(rhs) == "" {
			errs = append(errs, "lexicon slot_rule statement must follow '<short>=<expansion1>|<expansion2>' format")
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}
