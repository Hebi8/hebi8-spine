package spine

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// ErrInvalidAccount marks validation errors from web_accounts mutations so HTTP handlers return 400.
var ErrInvalidAccount = errors.New("invalid account")

func withFileLock(lockPath string, fn func() error) error {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			if err != nil {
				return fmt.Errorf("flock %s: %w", lockPath, err)
			}
			break
		}
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (b *Bridge) withH8SConfigLock(fn func() error) error {
	return withFileLock(b.paths.H8SConfigFile()+".lock", fn)
}

func atomicWriteFile(dst string, payload []byte) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+filepath.Base(dst)+"."+rand.Text()+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	_, werr := f.Write(payload)
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	return os.Rename(tmp, dst)
}

// ListAccounts reads web_accounts directly from h8s config.json under config.json.lock.
func (b *Bridge) ListAccounts() ([]WebAccount, error) {
	var list []WebAccount
	err := b.withH8SConfigLock(func() error {
		cfg, err := b.LoadSettings()
		if err != nil {
			return err
		}
		list = nonNil(cfg.WebAccounts)
		return nil
	})
	return list, err
}

// ResolveWebRoute resolves effective routing for a (provider, account_key) from h8s config.json.
func (b *Bridge) ResolveWebRoute(provider, accountKey string) (WebAccount, error) {
	cfg, err := b.LoadSettings()
	if err != nil {
		return WebAccount{}, err
	}
	return cfg.ResolveWebRoute(strings.TrimSpace(provider), strings.TrimSpace(accountKey)), nil
}

// UpsertAccount writes a single web_accounts entry directly into h8s config.json under config.json.lock,
// preserving all unrelated keys losslessly.
func (b *Bridge) UpsertAccount(acct WebAccount) (WebAccount, error) {
	acct.Provider = strings.TrimSpace(acct.Provider)
	acct.AccountKey = strings.TrimSpace(acct.AccountKey)
	acct.Label = strings.TrimSpace(acct.Label)
	acct.Scope = strings.TrimSpace(acct.Scope)
	acct.Domain = strings.TrimSpace(acct.Domain)
	acct.InjectMode = strings.TrimSpace(acct.InjectMode)
	acct.CompilePolicy = strings.TrimSpace(acct.CompilePolicy)
	if acct.Discovered {
		acct.Scope, acct.Domain, acct.InjectMode, acct.CompilePolicy = "", "", "", ""
	}

	b.editMu.Lock()
	defer b.editMu.Unlock()

	var saved WebAccount
	err := b.withH8SConfigLock(func() error {
		cfg, err := b.LoadSettings()
		if err != nil {
			return err
		}
		if err := cfg.ValidateAccountLens(acct); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidAccount, err)
		}
		doc, err := b.readRawConfig()
		if err != nil {
			return err
		}
		var existing []WebAccount
		if raw, ok := doc["web_accounts"]; ok && len(raw) > 0 && strings.TrimSpace(string(raw)) != "null" {
			if err := json.Unmarshal(raw, &existing); err != nil {
				return err
			}
		}
		idx := -1
		for i, cur := range existing {
			if cur.Provider == acct.Provider && cur.AccountKey == acct.AccountKey {
				idx = i
				break
			}
		}
		if idx >= 0 {
			if acct.Label == "" && existing[idx].Label != "" {
				acct.Label = existing[idx].Label
			}
			existing[idx] = acct
		} else {
			existing = append(existing, acct)
		}
		encoded, err := json.Marshal(existing)
		if err != nil {
			return err
		}
		doc["web_accounts"] = encoded
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		if err := atomicWriteFile(b.paths.H8SConfigFile(), append(out, '\n')); err != nil {
			return err
		}
		saved = acct
		return nil
	})
	return saved, err
}

// DeleteAccount removes a single (provider, account_key) route directly from h8s config.json
// under config.json.lock, preserving all unrelated keys losslessly.
func (b *Bridge) DeleteAccount(provider, accountKey string) error {
	provider = strings.TrimSpace(provider)
	accountKey = strings.TrimSpace(accountKey)
	if err := validateWebIdentity(provider, accountKey, true); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAccount, err)
	}

	b.editMu.Lock()
	defer b.editMu.Unlock()

	return b.withH8SConfigLock(func() error {
		if _, err := os.Stat(b.paths.H8SConfigFile()); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		doc, err := b.readRawConfig()
		if err != nil {
			return err
		}
		raw, ok := doc["web_accounts"]
		if !ok || len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
			return nil
		}
		var existing []WebAccount
		if err := json.Unmarshal(raw, &existing); err != nil {
			return err
		}
		kept := make([]WebAccount, 0, len(existing))
		removed := false
		for _, cur := range existing {
			if cur.Provider == provider && cur.AccountKey == accountKey {
				removed = true
				continue
			}
			kept = append(kept, cur)
		}
		if !removed {
			return nil
		}
		encoded, err := json.Marshal(kept)
		if err != nil {
			return err
		}
		doc["web_accounts"] = encoded
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		return atomicWriteFile(b.paths.H8SConfigFile(), append(out, '\n'))
	})
}
