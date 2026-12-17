package guard

import (
	"crypto/sha256"
	"fmt"
)

// RuleHistoryDigest identifies a previous statement whose same-domain
// provenance the writer actually observed. Legacy rows have no such proof.
func RuleHistoryDigest(domain, statement string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(domain+"\x00"+statement)))
}
