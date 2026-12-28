package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/hook"
	launch "github.com/Hebi8/hebi8-spine/internal/host"
	"github.com/Hebi8/hebi8-spine/internal/importer"
	"github.com/Hebi8/hebi8-spine/internal/mcp"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/store"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func main() {
	ctx := context.Background()
	// A read-only opening can use default signal handling without installing
	// a signal watcher and cancellation callbacks for every snapshot query.
	if len(os.Args) < 2 || os.Args[1] != "open" {
		var cancel context.CancelFunc
		ctx, cancel = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer cancel()
	}

	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "h8s: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage(stdout)
		return nil
	}

	if args[0] == "version" {
		return runVersion(args[1:], stdout)
	}

	if args[0] == "serve-mcp" {
		return runServeMCP(ctx, args[1:], stdout)
	}

	paths, err := config.ResolvePaths()
	if err != nil {
		return err
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "setup", "enable", "disable":
		return runSetup(cmd, rest, stdout)
	case "uninstall":
		return runUninstall(paths, rest, stdin, stdout, stderr)
	case "update":
		return runUpdate(ctx, paths, rest, stdout)
	case "init":
		return runInit(ctx, paths, rest, stdout)
	case "open":
		return runOpen(ctx, paths, rest, stdout)
	case "hook":
		return runHook(ctx, paths, rest, stdin, stdout)
	case "recall":
		return runRecall(ctx, paths, rest, stdout)
	case "record":
		return runRecord(ctx, paths, rest, stdout)
	case "core":
		return runCore(ctx, paths, rest, stdout)
	case "import":
		return runImport(ctx, paths, rest, stdout)
	case "compile":
		return runCompile(ctx, paths, rest, stdout)
	case "sync":
		return runSync(ctx, paths, rest, stdout)
	case "serve-sync":
		return runServeSync(ctx, paths, rest, stdout)
	case "stdio-sync":
		return runStdioSync(ctx, paths, rest, stdin, stdout)
	case "mcp":
		return runMCP(ctx, paths, rest, stdin, stdout)
	case "status":
		return runStatus(ctx, paths, rest, stdout)
	default:
		return fmt.Errorf("unknown command %q (run 'h8s --help')", cmd)
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `h8s - hebi8/spine universal subject and continuity structure layer

Usage:
  h8s init     [--type companion|craft|custom] [--preset explorer|sparring|craftsman] [--list-presets] [--root TEXT] [--root-file PATH] [--default-domain D] [--timezone TZ]
  h8s open     [--scope S] [--domain D] [--mode interactive|worker] [--tier full|static|delta] [--query TEXT] [--mark-synced] [--format xml|json] [--cwd DIR]
  h8s hook     <claude|codex|antigravity> [--subagent] [--cwd DIR] [--scope S]
  h8s recall   [query] [--scope S] [--domain <slug>|all] [--include-superseded] [--include-retracted] [--json] [--cwd DIR]
  h8s record   <rule|note|handoff|retract|proposal> [flags...] [--apply]
  h8s core     <export|edit> [--target self.md|counterpart.md] [--file PATH] [--out DIR] [--apply]
  h8s import     <jsonl_file> [--dry-run]
  h8s compile    [--stage0-only] [--dry-run] [--ignore-quiet-window] [--json]
  h8s sync       [--quiet] [--remote-only]
  h8s serve-sync [--listen ADDR] [--token-file PATH]
  h8s serve-mcp  [--listen 127.0.0.1:17881] --db PATH --public-url URL --state-dir DIR [--h8c-sock PATH]
  h8s stdio-sync
  h8s mcp        [--scope S] [--domain D] [--session-key K] [--cwd DIR]
  h8s status     [--json]
  h8s setup      [claude|codex|antigravity|all] [--uninstall] [--dry-run] [--bin PATH] [--json]
  h8s enable     [claude|codex|antigravity|all] [--dry-run] [--bin PATH] [--json]
  h8s disable    [claude|codex|antigravity|all] [--dry-run] [--bin PATH] [--json]
  h8s uninstall  [--purge] [--keep-configs] [--yes] [--dry-run] [--bin PATH] [--json]
  h8s update     [--check] [--version TAG] [--force] [--codesign IDENTITY] [--json]
  h8s version    [--json]`)
}

func loadConfigOrDefault(paths config.Paths) (*config.Config, error) {
	cfg, err := config.Load(paths.ConfigFile())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return config.DefaultConfig(config.ProfileCompanion), nil
		}
		return nil, err
	}
	return cfg, nil
}

func printRootPresets(w io.Writer) {
	fmt.Fprintln(w, "Built-in neutral root.md presets:")
	for _, p := range config.ListRootPresets() {
		fmt.Fprintf(w, "\n- %s (recommended --type %s)\n  定位: %s\n  root.md:\n    %s\n",
			p.Slug, p.RecommendedProfile, p.Summary, p.RootContent)
	}
}

func runInit(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	profile := fs.String("type", config.ProfileCompanion, "profile: companion|craft|custom")
	presetFlag := fs.String("preset", "", "built-in neutral root.md preset: explorer|sparring|craftsman")
	listPresets := fs.Bool("list-presets", false, "list built-in neutral root.md presets and exit")
	rootText := fs.String("root", "", "immutable root.md text")
	rootFile := fs.String("root-file", "", "path to file containing immutable root.md text")
	defaultDomain := fs.String("default-domain", "", "default domain slug")
	timezone := fs.String("timezone", "UTC", "IANA timezone")
	topology := fs.String("topology", config.TopologyLocal, "topology: local|hub-edge")
	nodeID := fs.String("node-id", "", "node_id fallback when h8c node.json is absent")
	nodeName := fs.String("node-name", "", "node_name fallback when h8c node.json is absent")
	syncTransport := fs.String("sync-transport", "", "sync transport: local|http|ssh|none")
	if err := fs.Parse(args); err != nil {
		return err
	}

	setFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		setFlags[f.Name] = true
	})

	if *listPresets {
		printRootPresets(stdout)
		return nil
	}

	var rootContent string
	var selectedPreset *config.RootPreset
	if setFlags["preset"] {
		if setFlags["root"] || setFlags["root-file"] {
			return fmt.Errorf("specify only one of --preset, --root, or --root-file")
		}
		rp, ok := config.LookupRootPreset(*presetFlag)
		if !ok {
			return fmt.Errorf("unknown --preset %q (available: %s)", *presetFlag, strings.Join(config.RootPresetSlugs(), ", "))
		}
		rootContent = rp.RootContent
		selectedPreset = &rp
	} else {
		rootContent = strings.TrimSpace(*rootText)
		if *rootFile != "" {
			if rootContent != "" {
				return fmt.Errorf("specify either --root or --root-file, not both")
			}
			b, err := os.ReadFile(*rootFile)
			if err != nil {
				return fmt.Errorf("read --root-file: %w", err)
			}
			rootContent = strings.TrimSpace(string(b))
		}
	}

	effectiveProfile := *profile
	applyProfileSwitches := setFlags["type"]
	if selectedPreset != nil && !setFlags["type"] {
		effectiveProfile = selectedPreset.RecommendedProfile
		applyProfileSwitches = true
	}

	var cfg *config.Config
	if _, statErr := os.Stat(paths.ConfigFile()); statErr == nil {
		// Preserve existing config.json and apply ONLY explicitly passed flags.
		loaded, err := config.Load(paths.ConfigFile())
		if err != nil {
			return err
		}
		cfg = loaded
		if applyProfileSwitches {
			preset := config.DefaultConfig(effectiveProfile)
			cfg.Profile = preset.Profile
			cfg.PersonaCore = preset.PersonaCore
			cfg.EnableTrunk = preset.EnableTrunk
			cfg.EnableMarks = preset.EnableMarks
			cfg.EnableSelfIteration = preset.EnableSelfIteration
			if preset.Profile == config.ProfileCompanion && cfg.CounterpartHeading == "" {
				cfg.CounterpartHeading = config.DefaultCounterpartHeading
			} else if preset.Profile == config.ProfileCraft {
				cfg.CounterpartHeading = ""
			}
		}
		if setFlags["topology"] {
			cfg.Topology = *topology
		}
		if setFlags["timezone"] {
			cfg.Timezone = *timezone
		}
		if setFlags["default-domain"] && *defaultDomain != "" {
			cfg.DefaultDomain = *defaultDomain
			if !cfg.HasDomain(*defaultDomain) {
				cfg.Domains = append(cfg.Domains, *defaultDomain)
			}
		}
		if setFlags["node-id"] {
			cfg.NodeID = *nodeID
		}
		if setFlags["node-name"] {
			cfg.NodeName = *nodeName
		}
		if setFlags["sync-transport"] {
			cfg.Sync.Transport = *syncTransport
		}
	} else if errors.Is(statErr, os.ErrNotExist) {
		cfg = config.DefaultConfig(effectiveProfile)
		cfg.Topology = *topology
		cfg.Timezone = *timezone
		if *defaultDomain != "" {
			cfg.DefaultDomain = *defaultDomain
			if !cfg.HasDomain(*defaultDomain) {
				cfg.Domains = append(cfg.Domains, *defaultDomain)
			}
		}
		if *nodeID != "" {
			cfg.NodeID = *nodeID
		}
		if *nodeName != "" {
			cfg.NodeName = *nodeName
		}
		if *syncTransport != "" {
			cfg.Sync.Transport = *syncTransport
		} else if cfg.Topology == config.TopologyHubEdge {
			cfg.Sync.Transport = config.SyncTransportNone
		}
	} else {
		return fmt.Errorf("stat config.json: %w", statErr)
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	if err := paths.EnsureDirs(); err != nil {
		return err
	}

	// Validate and apply DB init (including immutable root.md triggers) BEFORE persisting config.json.
	nowMs := time.Now().UnixMilli()
	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		return err
	}
	defer w.Close()

	if err := w.Init(ctx, cfg, rootContent, nowMs); err != nil {
		return err
	}
	meta, err := w.ExportSnapshot(ctx)
	if err != nil {
		return err
	}

	if err := config.Save(paths.ConfigFile(), cfg); err != nil {
		return err
	}
	_ = syncer.WriteState(paths.SyncStateFile(), syncer.SyncState{
		SchemaVersion:   meta.SchemaVersion,
		Epoch:           meta.Epoch,
		Rev:             meta.Rev,
		SHA256:          meta.SHA256,
		LastSyncedAt:    nowMs,
		LastAttemptedAt: nowMs,
	})

	fmt.Fprintf(stdout, "initialized h8s (%s, topology=%s, epoch=%s, rev=%d)\n", cfg.Profile, cfg.Topology, meta.Epoch, meta.Rev)
	return nil
}

func runOpen(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("open", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scopeFlag := fs.String("scope", "", "explicit scope override")
	modeFlag := fs.String("mode", "", "persona mode: interactive|worker|off")
	domainFlag := fs.String("domain", os.Getenv("H8S_DOMAIN"), "restrict opening to one visible domain")
	tier := fs.String("tier", opening.TierFull, "opening tier: full|static|delta")
	queryFlag := fs.String("query", "", "optional intent query for relevance ranking")
	mark := fs.Bool("mark-synced", false, "remember the exported static instructions")
	formatFlag := fs.String("format", "xml", "output format: xml|json")
	cwdFlag := fs.String("cwd", "", "workspace directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *tier == "" || !opening.ValidTier(*tier) {
		return fmt.Errorf("invalid --tier %q (expected full|static|delta)", *tier)
	}
	if *mark && *tier != opening.TierStatic {
		return fmt.Errorf("--mark-synced requires --tier static")
	}

	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}

	mode := strings.TrimSpace(*modeFlag)
	if mode == "" {
		mode = strings.TrimSpace(os.Getenv("H8S_MODE"))
	}
	if mode == "" {
		mode = "interactive"
	}
	if mode == "off" {
		return nil
	}

	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	scopeInfo := spine.ResolveScope(cfg, cwd, *scopeFlag, os.Getenv("H8S_SCOPE"), "")
	explicitDomain := strings.TrimSpace(*domainFlag)
	domain, err := cfg.ResolveDomain(scopeInfo.Scope, explicitDomain)
	if err != nil {
		return err
	}
	lens := *cfg
	if explicitDomain != "" {
		lens.ScopeVisibility = map[string][]string{scopeInfo.Scope: {domain}}
	}

	reader := spine.NewReader(paths, &lens)
	defer reader.Close()

	now := time.Now()
	st, err := reader.LoadOpeningState(ctx, now.UnixMilli(), scopeInfo.Scope)
	if err != nil {
		return err
	}

	node := config.ResolveNodeIdentity(&lens)
	opts := opening.Options{
		Tier:         *tier,
		Mode:         mode,
		Scope:        scopeInfo.Scope,
		Domain:       domain,
		Query:        strings.TrimSpace(*queryFlag),
		StackTokens:  scopeInfo.StackTokens,
		MatchedFiles: scopeInfo.MatchedFiles,
		NodeName:     node.NodeName,
		OnlineStatus: syncer.OnlineStatus(paths, &lens, now.UnixMilli()),
		Now:          now,
	}
	opts.LoadStaticSync(paths.SnapshotDB(), st)
	rendered := opening.Render(&lens, st, opts)

	switch *formatFlag {
	case "xml":
		_, err = fmt.Fprintln(stdout, rendered.XML)
	case "json":
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(rendered)
	default:
		return fmt.Errorf("invalid --format %q (expected xml|json)", *formatFlag)
	}
	if err == nil {
		syncer.MaybeSpawnRemoteReadSync(paths, cfg, os.Getenv("H8S_SYNC_URL"), now.UnixMilli())
		if *mark {
			return rendered.StaticSync.Save(paths.SnapshotDB())
		}
	}
	return err
}

func runHook(ctx context.Context, paths config.Paths, args []string, stdin io.Reader, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: h8s hook <claude|codex|antigravity> [--subagent] [--cwd DIR]")
	}
	host := args[0]
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	subagent := fs.Bool("subagent", false, "treat invocation as subagent worker")
	cwdFlag := fs.String("cwd", "", "explicit workspace directory override")
	scopeFlag := fs.String("scope", "", "explicit scope override")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	_, err = hook.Run(ctx, paths, cfg, reader, hook.Options{
		LauncherID: launch.Launcher(),
		Host:       host,
		Subagent:   *subagent,
		CwdFlag:    *cwdFlag,
		ScopeFlag:  *scopeFlag,
		Stdin:      stdin,
		Stdout:     stdout,
	})
	return err
}

func runRecall(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	reordered := reorderFlags(args, map[string]bool{
		"include-superseded": true,
		"include-retracted":  true,
		"json":               true,
	})
	fs := flag.NewFlagSet("recall", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scopeFlag := fs.String("scope", "", "filter to explicit scope")
	domainFlag := fs.String("domain", "", "filter domain slug or 'all'")
	includeSuperseded := fs.Bool("include-superseded", false, "include notes superseded by decided notes")
	includeRetracted := fs.Bool("include-retracted", false, "include retracted notes")
	jsonOut := fs.Bool("json", false, "output JSON")
	cwdFlag := fs.String("cwd", "", "workspace directory for scope visibility")
	if err := fs.Parse(reordered); err != nil {
		return err
	}

	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	wsScope := spine.ResolveScope(cfg, cwd, "", os.Getenv("H8S_SCOPE"), "").Scope

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	nowMs := time.Now().UnixMilli()
	res, err := reader.Recall(ctx, spine.RecallRequest{
		Query:             query,
		WorkspaceScope:    wsScope,
		Scope:             *scopeFlag,
		Domain:            *domainFlag,
		IncludeSuperseded: *includeSuperseded,
		IncludeRetracted:  *includeRetracted,
		NowMs:             nowMs,
	})
	if err != nil {
		return err
	}
	syncer.MaybeSpawnRemoteReadSync(paths, cfg, os.Getenv("H8S_SYNC_URL"), nowMs)

	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}

	fmt.Fprintf(stdout, "recall query=%q domains=%v rev=%d\n", res.Query, res.VisibleDomains, res.SnapshotRev)
	if len(res.Rules) > 0 {
		fmt.Fprintln(stdout, "\n[slot_rules]")
		for _, r := range res.Rules {
			prev := ""
			if r.PreviousStatement != "" {
				prev = fmt.Sprintf(" (prev: %s)", r.PreviousStatement)
			}
			fmt.Fprintf(stdout, "- [%s · %s · %s] %s%s [%s]\n", r.SlotKey, r.Category, r.Domain, r.Statement, prev, r.AuthorityAnchor)
		}
	}
	if len(res.OpenWorks) > 0 {
		fmt.Fprintln(stdout, "\n[open_works]")
		for _, w := range res.OpenWorks {
			fmt.Fprintf(stdout, "- [%s · %s · %s] %s | next: %s [%s]\n", w.WorkKey, w.Scope, w.Domain, w.Summary, w.NextStep, w.Anchor)
		}
	}
	if len(res.Trunk) > 0 {
		fmt.Fprintln(stdout, "\n[trunk_nodes]")
		for _, t := range res.Trunk {
			fmt.Fprintf(stdout, "- [%s · %s · %s] %s [%s]\n", t.ID, t.DayLocal, t.Domain, t.SummaryText, strings.Join(t.Anchors, ", "))
		}
	}
	if len(res.Marks) > 0 {
		fmt.Fprintln(stdout, "\n[marks]")
		for _, m := range res.Marks {
			fmt.Fprintf(stdout, "- [%.2f · %s] %s [%s]\n", m.EffectiveW, m.TriggerKey, m.Lesson, strings.Join(m.Anchors, ", "))
		}
	}
	if len(res.Notes) > 0 {
		fmt.Fprintln(stdout, "\n[event_notes]")
		for _, n := range res.Notes {
			fmt.Fprintf(stdout, "- [%s · %s · %s · %s] %s: %s [%s]\n", n.ID, n.DayLocal, n.StatusTag, n.Domain, n.Title, n.Decision, strings.Join(n.Anchors, ", "))
		}
	}
	if len(res.Proposals) > 0 {
		fmt.Fprintln(stdout, "\n[proposals]")
		for _, p := range res.Proposals {
			fmt.Fprintf(stdout, "- [%s · %s · %s · expected_created_at=%d] %s (target=%s)\n", p.ID, p.Kind, p.Domain, p.CreatedAt, p.Summary, p.TargetKey)
		}
	}
	if len(res.Receipts) > 0 {
		fmt.Fprintln(stdout, "\n[receipts]")
		for _, rc := range res.Receipts {
			reason := ""
			if rc.Reason != "" {
				reason = " (" + rc.Reason + ")"
			}
			fmt.Fprintf(stdout, "- [%s · %s] status=%s%s\n", rc.OpID, rc.Kind, rc.Status, reason)
		}
	}
	if len(res.Rules)+len(res.OpenWorks)+len(res.Trunk)+len(res.Marks)+len(res.Notes)+len(res.Proposals)+len(res.Receipts) == 0 {
		fmt.Fprintln(stdout, "(no matches)")
	}
	return nil
}

func runRecord(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: h8s record <rule|note|handoff|retract|proposal> [flags...]")
	}
	action := args[0]
	reordered := reorderFlags(args[1:], map[string]bool{"apply": true, "json": true})

	fs := flag.NewFlagSet("record "+action, flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	scopeFlag := fs.String("scope", "", "target scope")
	domainFlag := fs.String("domain", "", "target domain")
	anchorFlag := fs.String("anchor", "", "explicit concrete authority anchor override for note|rule (e.g. h8c://<node>/<session_key>#id<N>)")
	cwdFlag := fs.String("cwd", "", "workspace directory")
	humanQuote := fs.String("human-quote", "", "verbatim human quote")
	applyNow := fs.Bool("apply", false, "run sync now and report any installed terminal receipt")
	jsonOut := fs.Bool("json", false, "output JSON")

	// rule flags
	slotKey := fs.String("slot-key", "", "rule slot key")
	category := fs.String("category", "", "rule category: redline|intentional|lexicon|preference")
	scopeFilter := fs.String("scope-filter", "*", "rule scope filter")
	statement := fs.String("statement", "", "rule statement")
	premise := fs.String("premise", "", "premise")

	// note flags
	noteKind := fs.String("kind", "decision", "note kind: decision|pitfall|exploration|milestone")
	statusTag := fs.String("status-tag", "decided", "note status tag")
	title := fs.String("title", "", "note title")
	decision := fs.String("decision", "", "note decision")
	techWhy := fs.String("tech-why", "", "note technical rationale")
	painSummary := fs.String("pain-summary", "", "note pain summary")
	supersedesID := fs.String("supersedes-id", "", "superseded note ID")

	// handoff flags
	workKey := fs.String("work-key", "", "handoff work key")
	summary := fs.String("summary", "", "handoff summary")
	nextStep := fs.String("next-step", "", "handoff next step")
	status := fs.String("status", "open", "handoff status: open|done")
	actor := fs.String("actor", "human", "handoff actor")

	// retract & proposal flags
	targetID := fs.String("target-id", "", "target note ID, slot:<key>, or proposal ID")
	reason := fs.String("reason", "", "retract/proposal reason")
	verdict := fs.String("verdict", "", "proposal verdict: approve|reject")
	expectedCreatedAt := fs.Int64("expected-created-at", 0, "expected proposal created_at unix ms")

	if err := fs.Parse(reordered); err != nil {
		return err
	}
	if *targetID == "" && fs.NArg() > 0 && (action == "retract" || action == "proposal") {
		*targetID = fs.Arg(0)
	}

	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	cwd := strings.TrimSpace(*cwdFlag)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	scope := spine.ResolveScope(cfg, cwd, *scopeFlag, os.Getenv("H8S_SCOPE"), "").Scope
	node := config.ResolveNodeIdentity(cfg)

	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	nowMs := time.Now().UnixMilli()
	explicitScope := strings.TrimSpace(*scopeFlag) != "" || strings.TrimSpace(os.Getenv("H8S_SCOPE")) != ""
	explicitDomain := strings.TrimSpace(*domainFlag) != ""
	res, err := record.Execute(ctx, paths, cfg, reader, record.Request{
		Action:            action,
		Origin:            outbox.OriginCLI,
		NodeID:            node.NodeID,
		NodeName:          node.NodeName,
		Scope:             scope,
		Domain:            *domainFlag,
		ScopeInferred:     !explicitScope,
		DomainInferred:    !explicitDomain,
		Anchor:            *anchorFlag,
		HumanQuote:        *humanQuote,
		SlotKey:           *slotKey,
		Category:          *category,
		ScopeFilter:       *scopeFilter,
		Statement:         *statement,
		Premise:           *premise,
		Kind:              *noteKind,
		StatusTag:         *statusTag,
		Title:             *title,
		Decision:          *decision,
		TechWhy:           *techWhy,
		PainSummary:       *painSummary,
		SupersedesID:      *supersedesID,
		WorkKey:           *workKey,
		Summary:           *summary,
		NextStep:          *nextStep,
		Status:            *status,
		Actor:             *actor,
		TargetID:          *targetID,
		Reason:            *reason,
		Verdict:           *verdict,
		ExpectedCreatedAt: *expectedCreatedAt,
		NowMs:             nowMs,
	})
	if err != nil {
		return err
	}

	if *applyNow {
		if _, err := syncer.Run(ctx, paths, cfg, os.Getenv("H8S_SYNC_URL")); err != nil {
			return err
		}
		st, err := reader.LoadOpeningStateWithReceipts(ctx, nowMs, scope, res.OpID)
		if err != nil {
			return err
		}
		if e, ok := st.ProcessedOps[res.OpID]; ok {
			res.Status, res.Reason = e.Status, e.Reason
		}
	} else if syncer.ShouldSpawnBackgroundSync(paths, cfg, os.Getenv("H8S_SYNC_URL"), true, nowMs) {
		_ = syncer.SpawnBackgroundSync()
	}

	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Fprintf(stdout, "%s %s op_id=%s anchor=%s domain=%s", res.Status, res.Action, res.OpID, res.Anchor, res.Domain)
	if res.Reason != "" {
		fmt.Fprintf(stdout, " reason=%q", res.Reason)
	}
	fmt.Fprintln(stdout)
	return nil
}

func runCore(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: h8s core <export|edit> [--target self.md|counterpart.md] [--file PATH] [--out DIR]")
	}
	sub := args[0]
	fs := flag.NewFlagSet("core "+sub, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	target := fs.String("target", "", "core file name: root.md|self.md|counterpart.md")
	filePath := fs.String("file", "", "input file path for non-interactive edit")
	outDir := fs.String("out", "", "output directory for export")
	applyNow := fs.Bool("apply", false, "apply directly to spine.db and export snapshot")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}

	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}

	switch sub {
	case "export":
		reader := spine.NewReader(paths, cfg)
		defer reader.Close()
		st, err := reader.LoadState(ctx, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		if *target != "" {
			cf, ok := st.CoreFiles[*target]
			if !ok {
				return fmt.Errorf("core file %q not found", *target)
			}
			if *outDir != "" {
				if err := os.MkdirAll(*outDir, 0o700); err != nil {
					return err
				}
				return os.WriteFile(filepath.Join(*outDir, cf.Name), []byte(cf.Content+"\n"), 0o600)
			}
			fmt.Fprintln(stdout, cf.Content)
			return nil
		}
		if *outDir != "" {
			if err := os.MkdirAll(*outDir, 0o700); err != nil {
				return err
			}
			for _, name := range []string{"root.md", "self.md", "counterpart.md"} {
				if cf, ok := st.CoreFiles[name]; ok {
					if err := os.WriteFile(filepath.Join(*outDir, name), []byte(cf.Content+"\n"), 0o600); err != nil {
						return err
					}
				}
			}
			fmt.Fprintf(stdout, "exported core files to %s\n", *outDir)
			return nil
		}
		for _, name := range []string{"root.md", "self.md", "counterpart.md"} {
			if cf, ok := st.CoreFiles[name]; ok {
				fmt.Fprintf(stdout, "=== %s ===\n%s\n\n", name, cf.Content)
			}
		}
		return nil

	case "edit":
		if *target == "" {
			return fmt.Errorf("core edit requires --target self.md|counterpart.md")
		}
		if *target == "root.md" {
			return fmt.Errorf("root.md is immutable and cannot be edited")
		}
		if *target != "self.md" && *target != "counterpart.md" {
			return fmt.Errorf("invalid --target %q (expected self.md|counterpart.md)", *target)
		}

		var content string
		if *filePath != "" {
			b, err := os.ReadFile(*filePath)
			if err != nil {
				return fmt.Errorf("read --file %s: %w", *filePath, err)
			}
			content = strings.TrimSpace(string(b))
		} else {
			reader := spine.NewReader(paths, cfg)
			st, _ := reader.LoadState(ctx, time.Now().UnixMilli())
			_ = reader.Close()
			existing := ""
			if st != nil {
				existing = st.CoreFiles[*target].Content
			}
			edited, err := editInExternalEditor(*target, existing)
			if err != nil {
				return err
			}
			content = strings.TrimSpace(edited)
		}

		nowMs := time.Now().UnixMilli()
		node := config.ResolveNodeIdentity(cfg)
		if cfg.Topology == config.TopologyLocal || *applyNow {
			if err := guard.ValidateCoreFile(*target, content, cfg.Quotas); err != nil {
				return err
			}
			anchor := fmt.Sprintf("cli://%s@t%d", node.NodeName, nowMs)
			w, err := store.OpenWriter(ctx, paths)
			if err != nil {
				return err
			}
			defer w.Close()

			tx, err := w.DB().BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()

			changed, err := store.UpsertCoreFile(ctx, tx, cfg, *target, content, []string{anchor}, "human", nowMs)
			if err != nil {
				return err
			}
			if !changed {
				fmt.Fprintf(stdout, "%s unchanged\n", *target)
				return nil
			}
			rev, err := store.BumpRev(ctx, tx)
			if err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			if _, err := w.ExportSnapshot(ctx); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "updated %s (rev=%d, anchor=%s)\n", *target, rev, anchor)
			return nil
		}

		opID, err := record.QueueCoreEdit(paths, cfg, node, *target, content, nowMs)
		if err != nil {
			return err
		}
		if syncer.ShouldSpawnBackgroundSync(paths, cfg, os.Getenv("H8S_SYNC_URL"), true, nowMs) {
			_ = syncer.SpawnBackgroundSync()
		}
		fmt.Fprintf(stdout, "queued core_edit for %s (op_id=%s)\n", *target, opID)
		return nil

	default:
		return fmt.Errorf("unknown core subcommand %q (expected export|edit)", sub)
	}
}

func editInExternalEditor(name, initial string) (string, error) {
	editor := os.Getenv("VISUAL")
	if editor == "" {
		editor = os.Getenv("EDITOR")
	}
	if editor == "" {
		editor = "vi"
	}
	tmp, err := os.CreateTemp("", "h8s-core-*-"+name)
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if initial != "" {
		_, _ = tmp.WriteString(initial + "\n")
	}
	_ = tmp.Close()

	cmd := exec.Command(editor, tmpName)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("editor %q failed: %w", editor, err)
	}
	data, err := os.ReadFile(tmpName)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func runImport(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	reordered := reorderFlags(args, map[string]bool{"dry-run": true, "json": true})
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "validate all lines without committing or exporting snapshot")
	jsonOut := fs.Bool("json", false, "output JSON summary")
	if err := fs.Parse(reordered); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: h8s import <jsonl_file> [--dry-run]")
	}
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	sum, err := importer.ImportFile(ctx, paths, cfg, fs.Arg(0), *dryRun)
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(sum)
	}
	fmt.Fprintf(stdout, "imported core=%d rules=%d notes=%d trunk=%d handoff=%d marks=%d rev=%d dry_run=%v\n",
		sum.CoreImported, sum.RulesImported, sum.NotesImported, sum.TrunkImported, sum.HandoffImported, sum.MarksImported, sum.NewRev, sum.DryRun)
	return nil
}

func runCompile(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("compile", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	stage0Only := fs.Bool("stage0-only", false, "run Stage 0 only (0-LLM inbox/outbox apply and snapshot export)")
	dryRun := fs.Bool("dry-run", false, "inspect pending work without modifying DB or files")
	ignoreQuiet := fs.Bool("ignore-quiet-window", false, "compile active sessions without waiting for quiet window")
	jsonOut := fs.Bool("json", false, "output JSON summary")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	res, err := compile.Run(ctx, paths, cfg, compile.Options{
		Stage0Only:        *stage0Only,
		DryRun:            *dryRun,
		IgnoreQuietWindow: *ignoreQuiet,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Fprintf(stdout, "compile stage0(applied=%d rejected=%d deferred=%d rebound=%d backbound=%d) stage1(forgotten=%d scanned=%d compiled=%d skipped=%d retry=%d quarantined=%d notes=%d rules=%d marks=%d trunk=L0:%d/L1:%d/L2:%d) stage2(triggered=%v updated=%d opened=%d core_edits=%d marks=%d proposals=%d stripped=%d fail_streak=%d backoff_until=%d) rev=%d exported=%v dry_run=%v\n",
		res.Stage0Applied, res.Stage0Rejected, res.Stage0Deferred, res.Stage0Rebound, res.Stage0Backbound,
		res.ForgottenRedacted, res.EpisodesScanned, res.EpisodesCompiled, res.EpisodesSkipped, res.EpisodesRetry, res.EpisodesQuarantine,
		res.NotesInserted, res.RulesUpdated, res.MarksUpserted,
		res.TrunkL0Folded, res.TrunkL1Folded, res.TrunkL2Folded,
		res.Stage2Triggered, res.Stage2ThreadsUpdated, res.Stage2ThreadsOpened, res.Stage2CoreEdits, res.Stage2MarksUpgraded,
		res.Stage2ProposalsCreated, res.Stage2ItemsStripped, res.Stage2FailStreak, res.Stage2BackoffUntil,
		res.NewRev, res.SnapshotExported, res.DryRun)
	return nil
}

func runSync(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	quiet := fs.Bool("quiet", false, "suppress stdout summary and enforce 2m failure backoff")
	remoteOnly := fs.Bool("remote-only", false, "skip sync when effective transport is not remote (http|ssh)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	syncCtx, cancel := context.WithTimeout(ctx, syncer.SyncHardTimeout)
	defer cancel()
	res, err := syncer.RunWithOptions(syncCtx, paths, cfg, syncer.RunOptions{
		EnvSyncURL: os.Getenv("H8S_SYNC_URL"),
		Quiet:      *quiet,
		RemoteOnly: *remoteOnly,
	})
	if err != nil {
		return err
	}
	if !*quiet {
		fmt.Fprintf(stdout, "sync transport=%s applied=%d rejected=%d deferred=%d accepted=%d updated=%v pruned=%d remaining=%d rev=%d (%s)\n",
			res.Transport, res.Applied, res.Rejected, res.Deferred, res.AcceptedOps, res.Updated, res.Pruned, res.Remaining, res.Rev, res.Message)
	}
	return nil
}

func runServeSync(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("serve-sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", "127.0.0.1:8789", "TCP listen address (non-loopback requires non-empty sync token)")
	tokenFile := fs.String("token-file", "", "path to Bearer sync token file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "h8s serve-sync listening on %s\n", *listen)
	return syncer.ServeHTTP(ctx, paths, cfg, syncer.ServeHTTPOptions{
		ListenAddr: *listen,
		TokenFile:  *tokenFile,
	})
}

func runStdioSync(ctx context.Context, paths config.Paths, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("stdio-sync", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return err
	}
	return syncer.ServeStdio(ctx, paths, stdin, stdout)
}

func runMCP(ctx context.Context, paths config.Paths, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	scopeFlag := fs.String("scope", "", "explicit scope override")
	domainFlag := fs.String("domain", "", "explicit default domain")
	sessionKey := fs.String("session-key", "", "session key (<agent>:<id>) for h8s_record anchors")
	cwdFlag := fs.String("cwd", "", "workspace directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sessionKey != "" {
		if err := guard.ValidateSessionKey(*sessionKey); err != nil {
			return fmt.Errorf("invalid --session-key: %w", err)
		}
	}
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	srv := mcp.NewServer(paths, cfg, reader, mcp.Options{
		LauncherID: launch.Launcher(),
		Version:    buildinfo.Read(version, commit).Version,
		Scope:      *scopeFlag,
		Domain:     *domainFlag,
		SessionKey: strings.TrimSpace(*sessionKey),
		Cwd:        *cwdFlag,
	})
	return srv.Serve(ctx, stdin, stdout)
}

func runStatus(ctx context.Context, paths config.Paths, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfigOrDefault(paths)
	if err != nil {
		return err
	}
	reader := spine.NewReader(paths, cfg)
	defer reader.Close()

	rep, err := reader.Status(ctx)
	if err != nil {
		return err
	}
	syncSt, hasSync, _ := syncer.ReadState(paths.SyncStateFile())
	var internal *store.InternalStats
	if _, err := os.Stat(paths.SpineDB()); err == nil {
		internal, _ = store.ReadInternalStats(ctx, paths.SpineDB())
	}

	if *jsonOut {
		payload := map[string]any{
			"status":     rep,
			"sync_state": nil,
			"internal":   internal,
		}
		if hasSync {
			payload["sync_state"] = syncSt
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(payload)
	}

	fmt.Fprintf(stdout, "profile=%s topology=%s schema=%d epoch=%s rev=%d\n",
		rep.Profile, rep.Topology, rep.SchemaVersion, rep.Epoch, rep.Rev)
	fmt.Fprintf(stdout, "counts: core=%d rules=%d open_works=%d trunk=%d notes=%d marks=%d threads=%d proposals=%d (pending=%d)\n",
		rep.TableCounts["core_files"], rep.TableCounts["slot_rules"], rep.TableCounts["open_works"],
		rep.TableCounts["trunk_nodes"], rep.TableCounts["event_notes"], rep.TableCounts["marks"],
		rep.TableCounts["threads"], rep.TableCounts["proposals"], rep.PendingProposals)
	fmt.Fprintf(stdout, "outbox_pending=%d processed_ops=%d\n", rep.PendingOutboxCount, rep.TableCounts["processed_ops"])
	if hasSync {
		fmt.Fprintf(stdout, "last_synced_at=%d last_attempted_at=%d\n", syncSt.LastSyncedAt, syncSt.LastAttemptedAt)
	}
	if internal != nil {
		fmt.Fprintf(stdout, "internal: quarantined_episodes=%d session_bindings=%d last_iteration_at=%d\n",
			internal.QuarantinedEpisodes, internal.SessionBindings, internal.LastIterationAt)
		for _, w := range internal.CoreWarnings {
			fmt.Fprintf(stdout, "core_warning: %s\n", w)
		}
	}
	if len(rep.RecentRejectedOps) > 0 {
		fmt.Fprintln(stdout, "recent_rejected_ops:")
		for _, r := range rep.RecentRejectedOps {
			fmt.Fprintf(stdout, "  - %s (%s): %s\n", r.OpID, r.Kind, r.Reason)
		}
	}
	return nil
}

// reorderFlags moves flag tokens before positional arguments so callers can pass
// `h8s recall "query" --json` or `h8s import seed.jsonl --dry-run` in any order.
func reorderFlags(args []string, boolFlags map[string]bool) []string {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if strings.Contains(name, "=") {
				continue
			}
			if !boolFlags[name] && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			positional = append(positional, a)
		}
	}
	return append(flags, positional...)
}
