package guard

import (
	"fmt"
	"regexp"
)

const RedactedSecretPlaceholder = "[REDACTED_SECRET]"

// reSecret implements doc 01 §III.2.B with \b word boundaries so kebab-case tokens like
// "mech:disk-usage-monitoring-script" do not false-positive on "sk-".
var reSecret = regexp.MustCompile(
	`(?:\bsk-[A-Za-z0-9_-]{20,}|\bsk-ant-[A-Za-z0-9_-]{20,}|\bAIza[0-9A-Za-z_-]{35}|\bgh[pousr]_[A-Za-z0-9]{30,}|\bgithub_pat_[A-Za-z0-9_]{30,}|\bxox[baprs]-[A-Za-z0-9-]{10,}|\bAKIA[0-9A-Z]{16}|-----BEGIN [A-Z ]*PRIVATE KEY-----|\bBearer\s+[A-Za-z0-9._-]{24,})`,
)

// ContainsSecret reports whether text matches any credential or private key pattern.
func ContainsSecret(text string) bool {
	return reSecret.MatchString(text)
}

// ValidateNoSecrets rejects explicit writes containing secrets or credentials.
func ValidateNoSecrets(field, text string) error {
	if ContainsSecret(text) {
		return fmt.Errorf("secret guard rejected %s: potential credential or private key detected (redact before saving)", field)
	}
	return nil
}

// RedactSecrets replaces all secret matches with [REDACTED_SECRET] and returns the replacement count.
// Intended for background compilation pipelines (M2).
func RedactSecrets(text string) (string, int) {
	count := 0
	out := reSecret.ReplaceAllStringFunc(text, func(string) string {
		count++
		return RedactedSecretPlaceholder
	})
	return out, count
}
