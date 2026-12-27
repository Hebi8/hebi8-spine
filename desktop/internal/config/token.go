package config

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnsureToken loads or atomically publishes a completed 0600 loopback pairing token.
// Using temp write + os.Link ensures concurrent callers never observe an empty file or overwrite a winner.
func EnsureToken(tokenFile string) (string, error) {
	dir := filepath.Dir(tokenFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	readExisting := func() (string, error) {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", err
		}
		tok := strings.TrimSpace(string(raw))
		if tok == "" {
			return "", fmt.Errorf("empty token file %s", tokenFile)
		}
		_ = os.Chmod(tokenFile, 0o600)
		return tok, nil
	}
	if tok, err := readExisting(); err == nil || !errors.Is(err, os.ErrNotExist) {
		return tok, err
	}
	tok := rand.Text() + rand.Text()
	tmp := filepath.Join(dir, "."+filepath.Base(tokenFile)+"."+rand.Text()+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	_, werr := f.WriteString(tok + "\n")
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if werr != nil {
		return "", werr
	}
	if cerr != nil {
		return "", cerr
	}
	if err := os.Link(tmp, tokenFile); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readExisting()
		}
		return "", err
	}
	return tok, nil
}
