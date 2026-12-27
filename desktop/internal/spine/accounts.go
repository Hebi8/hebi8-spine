package spine

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	rootcfg "github.com/Hebi8/hebi8-spine/internal/config"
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

func toRootWebAccount(a WebAccount) rootcfg.WebAccount {
	return rootcfg.WebAccount{
		Provider:      strings.TrimSpace(a.Provider),
		AccountKey:    strings.TrimSpace(a.AccountKey),
		Label:         strings.TrimSpace(a.Label),
		InjectMode:    strings.TrimSpace(a.InjectMode),
		Scope:         strings.TrimSpace(a.Scope),
		Domain:        strings.TrimSpace(a.Domain),
		CompilePolicy: strings.TrimSpace(a.CompilePolicy),
		Discovered:    a.Discovered,
	}
}

func fromRootWebAccount(a rootcfg.WebAccount) WebAccount {
	return WebAccount{
		Provider:      a.Provider,
		AccountKey:    a.AccountKey,
		Label:         a.Label,
		InjectMode:    a.InjectMode,
		Scope:         a.Scope,
		Domain:        a.Domain,
		CompilePolicy: a.CompilePolicy,
		Discovered:    a.Discovered,
	}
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

// UpsertAccount delegates directly to root internal/config.SaveWebAccount so explicit
// user edits (including renaming an already-discovered account) persist while keeping
// sibling web_accounts unknown JSON fields intact and acquiring config.json.lock once.
func (b *Bridge) UpsertAccount(acct WebAccount) (WebAccount, error) {
	in := toRootWebAccount(acct)
	if in.Discovered {
		in.Scope, in.Domain, in.InjectMode, in.CompilePolicy = "", "", "", ""
	}

	b.editMu.Lock()
	defer b.editMu.Unlock()

	cfg, err := rootcfg.SaveWebAccount(b.paths.H8SConfigFile(), in)
	if err != nil {
		if errors.Is(err, rootcfg.ErrInvalidWebAccount) {
			return WebAccount{}, fmt.Errorf("%w: %v", ErrInvalidAccount, err)
		}
		return WebAccount{}, err
	}
	for _, cur := range cfg.WebAccounts {
		if cur.Provider == in.Provider && cur.AccountKey == in.AccountKey {
			return fromRootWebAccount(cur), nil
		}
	}
	return fromRootWebAccount(in), nil
}

// DeleteAccount delegates directly to root internal/config.DeleteWebAccount so sibling
// web_accounts entries keep unknown JSON fields intact and config.json.lock is acquired once.
func (b *Bridge) DeleteAccount(provider, accountKey string) error {
	b.editMu.Lock()
	defer b.editMu.Unlock()

	_, err := rootcfg.DeleteWebAccount(b.paths.H8SConfigFile(), provider, accountKey)
	if errors.Is(err, rootcfg.ErrInvalidWebAccount) {
		return fmt.Errorf("%w: %v", ErrInvalidAccount, err)
	}
	return err
}
