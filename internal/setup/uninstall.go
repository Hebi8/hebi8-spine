package setup

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

type UninstallOptions struct {
	Bin                             string
	Purge, KeepConfigs, Yes, DryRun bool
}

type UninstallResult struct {
	Result
	Executable     string   `json:"executable"`
	RemovedPaths   []string `json:"removed_paths,omitempty"`
	PreservedPaths []string `json:"preserved_paths,omitempty"`
	Notes          []string `json:"notes,omitempty"`
}

type Uninstaller struct {
	ExecPath func() (string, error)
	GOOS     string
	IsTTY    func() bool
	in       io.Reader
	stderr   io.Writer
}

func NewUninstaller(in io.Reader, stderr io.Writer) *Uninstaller {
	isTTY := func() bool {
		f, ok := in.(*os.File)
		return ok && isTerminal(f.Fd())
	}
	return &Uninstaller{ExecPath: os.Executable, GOOS: runtime.GOOS, in: in, stderr: stderr, IsTTY: isTTY}
}

func (u *Uninstaller) executable(bin string) (string, error) {
	if bin != "" {
		return resolveBin(bin)
	}
	path, err := u.ExecPath()
	if err != nil {
		return "", err
	}
	return filepath.Abs(path)
}

func (u *Uninstaller) Run(paths config.Paths, opts UninstallOptions) (UninstallResult, error) {
	var res UninstallResult
	exe, err := u.executable(opts.Bin)
	if err != nil {
		return res, err
	}
	res.Executable = exe
	info, err := os.Lstat(exe)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, err
	}
	if info != nil && info.IsDir() {
		return res, fmt.Errorf("refusing to remove executable directory %q", exe)
	}

	// Plan all changes before prompting or writing even the first client backup.
	res.DryRun = opts.DryRun
	var pluginDirs []string
	if !opts.KeepConfigs {
		res.Result, err = planClients(Options{Action: Remove, Bin: exe, DryRun: opts.DryRun})
		if err != nil {
			return res, err
		}
		for _, client := range res.Clients {
			for _, file := range client.Files {
				if file.Action != "remove" {
					continue
				}
				if _, err := res.checkedDir(file.Path, true); err != nil {
					return res, err
				}
				pluginDirs = append(pluginDirs, file.Path)
			}
		}
	}
	home, err := res.planStorage(paths, opts.Purge)
	if err != nil {
		return res, err
	}
	if opts.Purge && !opts.DryRun && !opts.Yes {
		if err := u.confirm(append(pluginDirs, res.RemovedPaths...), home); err != nil {
			return res, err
		}
	}
	if !opts.DryRun {
		if err := res.applyClients(); err != nil {
			return res, err
		}
		for _, dir := range res.RemovedPaths {
			if err := os.RemoveAll(dir); err != nil {
				return res, err
			}
		}
	}
	if info == nil {
		res.Notes = append(res.Notes, "Executable already absent: "+exe)
	} else {
		if !opts.DryRun {
			if err := u.removeBinary(&res); err != nil {
				return res, err
			}
		}
		res.RemovedPaths = append(res.RemovedPaths, exe)
	}
	if home != "" {
		res.cleanHome(home)
	}
	res.Changed = res.Changed || len(res.RemovedPaths) != 0
	return res, nil
}

func (u *Uninstaller) confirm(dirs []string, home string) error {
	if !u.IsTTY() {
		return errors.New("uninstall --purge requires --yes when stdin is not a terminal")
	}
	fmt.Fprintln(u.stderr, "Permanently delete these h8s directories?")
	for _, dir := range dirs {
		fmt.Fprintln(u.stderr, " ", dir)
	}
	if home != "" {
		fmt.Fprintln(u.stderr, " ", home, "(only if empty)")
	}
	fmt.Fprint(u.stderr, "[y/N]: ")
	scanner := bufio.NewScanner(u.in)
	if scanner.Scan() {
		switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
		case "y", "yes":
			return nil
		}
	}
	return errors.New("uninstall cancelled")
}

func (u *Uninstaller) removeBinary(res *UninstallResult) error {
	if u.GOOS != "windows" {
		return os.Remove(res.Executable)
	}
	old := res.Executable + ".old"
	if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(res.Executable, old); err != nil {
		return err
	}
	if err := os.Remove(old); err != nil {
		res.Notes = append(res.Notes, "If still present after h8s exits, remove "+old)
	}
	return nil
}

func (res *UninstallResult) planStorage(paths config.Paths, purge bool) (string, error) {
	home := config.ExpandHome(strings.TrimSpace(os.Getenv("H8S_HOME")))
	if !purge {
		res.PreservedPaths = []string{paths.ConfigDir, paths.DataDir}
		res.Notes = append(res.Notes, "Configuration and data are preserved. Use --purge to delete them permanently.")
		cache, err := res.checkedDir(paths.CacheDir, true)
		if err != nil || overlaps(paths.CacheDir, paths.ConfigDir) || overlaps(paths.CacheDir, paths.DataDir) ||
			(home != "" && containsDir(paths.CacheDir, home)) {
			res.PreservedPaths = append(res.PreservedPaths, paths.CacheDir)
			res.Notes = append(res.Notes, "Skipped unsafe or overlapping cache directory.")
		} else if cache != "" {
			res.RemovedPaths = append(res.RemovedPaths, cache)
		}
		return "", nil
	}

	// H8S_HOME may contain the executable. It is only removed when empty,
	// after the executable and all recursively managed directories are gone.
	if home != "" {
		var err error
		home, err = res.checkedDir(home, false)
		if err != nil {
			return "", err
		}
	}
	for _, path := range []string{paths.CacheDir, paths.DataDir, paths.ConfigDir} {
		dir, err := res.checkedDir(path, true)
		if err != nil {
			return "", err
		}
		if dir == "" || slices.Contains(res.RemovedPaths, dir) {
			continue
		}
		if home != "" && containsDir(dir, home) {
			return "", fmt.Errorf("refusing to recursively remove H8S_HOME via %q", dir)
		}
		res.RemovedPaths = append(res.RemovedPaths, dir)
	}
	return home, nil
}

// Only prune empty parents of entries removed by this uninstall. Never walk
// into an unrelated directory or use RemoveAll on H8S_HOME.
func (res *UninstallResult) cleanHome(home string) {
	for _, path := range res.RemovedPaths {
		for parent := filepath.Dir(path); parent != home && within(home, parent); parent = filepath.Dir(parent) {
			if _, err := res.checkedDir(parent, false); err != nil || !res.removeEmpty(parent) {
				break
			}
		}
	}
	if !res.removeEmpty(home) {
		res.PreservedPaths = append(res.PreservedPaths, home)
	}
}

func (res *UninstallResult) removeEmpty(dir string) bool {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !res.DryRun || !slices.Contains(res.RemovedPaths, filepath.Join(dir, entry.Name())) {
			return false
		}
	}
	if !res.DryRun && os.Remove(dir) != nil {
		return false
	}
	if !slices.Contains(res.RemovedPaths, dir) {
		res.RemovedPaths = append(res.RemovedPaths, dir)
	}
	return true
}

// checkedDir validates even absent paths. Return the absolute entry to
// remove, or an empty string if absent. Only resolve the executable's parent.
func (res *UninstallResult) checkedDir(path string, recursive bool) (string, error) {
	refuse := fmt.Errorf("refusing to remove unsafe directory %q", path)
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || filepath.Clean(trimmed) == "." {
		return "", refuse
	}
	dir, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if dir == res.Executable || (recursive && containsDir(dir, filepath.Dir(res.Executable))) {
		return "", refuse
	}
	if containsDir(dir, cwd) {
		return "", refuse
	}
	user, _ := os.UserHomeDir()
	cfg, _ := os.UserConfigDir()
	cache, _ := os.UserCacheDir()
	protected := []string{cfg, cache, os.TempDir()}
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		protected = append(protected, config.ExpandHome(strings.TrimSpace(os.Getenv(key))))
	}
	for _, home := range []string{os.Getenv("HOME"), user} {
		if home == "" {
			continue
		}
		for _, sub := range []string{"", ".config", ".local", ".local/share", ".cache", ".local/bin"} {
			protected = append(protected, filepath.Join(home, sub))
		}
	}
	info, err := os.Lstat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	real := dir
	if info != nil {
		real, err = filepath.EvalSymlinks(dir)
		switch {
		case recursive && info.Mode()&os.ModeSymlink != 0 && errors.Is(err, os.ErrNotExist):
			// RemoveAll unlinks a dangling entry. Check its location through
			// any parent symlinks even though the target no longer exists.
			real = dir
			if parent, err := filepath.EvalSymlinks(filepath.Dir(dir)); err == nil {
				real = filepath.Join(parent, filepath.Base(dir))
			}
		case err != nil:
			return "", err
		default:
			info, err = os.Stat(real)
			if err != nil {
				return "", err
			}
			if !info.IsDir() {
				return "", refuse
			}
		}
	}
	if filepath.Dir(dir) == dir || filepath.Dir(real) == real {
		return "", refuse
	}
	for _, p := range protected {
		if p == "" {
			continue
		}
		if containsDir(dir, p) || (real != dir && containsDir(real, p)) {
			return "", refuse
		}
	}
	if info == nil {
		return "", nil
	}
	return dir, nil
}

func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && filepath.IsLocal(rel)
}

func containsDir(dir, path string) bool {
	dir, _ = filepath.Abs(dir)
	path, _ = filepath.Abs(path)
	if within(dir, path) {
		return true
	}
	// Lexical paths alone miss symlinks and differently cased names on
	// case-insensitive volumes. Compare directory identities up the real tree.
	parent, err := os.Stat(dir)
	if err != nil {
		return false
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	for {
		if info, err := os.Stat(path); err == nil && os.SameFile(parent, info) {
			return true
		}
		next := filepath.Dir(path)
		if next == path {
			return false
		}
		path = next
	}
}

func overlaps(a, b string) bool {
	return containsDir(a, b) || containsDir(b, a)
}
