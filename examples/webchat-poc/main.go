package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const (
	at        = int64(1796400000000)
	decision  = "最后决定了，保留这份星图草稿。"
	finalText = "星图已导出，回执编号 SKY-42。"
)

func sample() []Event {
	rows := []struct{ kind, origin, text string }{
		{"user", "web", decision},
		{"step", "native", "校对图例"},
		{"permission", "web", "请求导出草稿"},
		{"denied", "web", "拒绝外部分享"},
		{"tool", "web", "渲染本地预览"},
		{"error", "web", "字体不可用"},
		{"retry", "native", "改用系统字体"},
		{"result", "web", "预览生成成功"},
		{"artifact", "web", "chart.svg"},
		{"gap", "native", "离线期间的步骤无法确认"},
		{"receipt", "agent", "任务已完成"},
		{"assistant", "native", finalText},
		{"artifact", "verified", "独立核对预览尺寸 640 × 480（模拟）"},
	}
	var events []Event
	for i, r := range rows {
		e := Event{
			Account: "demo", Thread: "chart", Task: "export", ID: fmt.Sprintf("e%d", i),
			Version: 1, Order: int64(i), Kind: r.kind, Origin: r.origin,
			Text: r.text, Observed: at + int64(i)*1000,
		}
		if e.turn() {
			e.Task = ""
			e.Occurred = e.Observed
		}
		events = append(events, e)
	}
	return events
}

// Model-free fixture. The generator only responds to the known sample.
// The compiler, authority checks, snapshot and recall are the real ones.
type fixtureModel struct{ anchor string }

func (g fixtureModel) GenerateJSON(_ context.Context, r llm.Request) (llm.Response, error) {
	switch r.TaskName {
	case "extract_episode":
		if !strings.Contains(r.Prompt, decision) || !strings.Contains(r.Prompt, g.anchor) ||
			!strings.Contains(r.Prompt, finalText) || strings.Contains(r.Prompt, "拒绝外部分享") ||
			strings.Contains(r.Prompt, "Allow for this chat") {
			return llm.Response{}, errors.New("unexpected transcript or missing final reply")
		}
		return llm.Response{RawJSON: fmt.Appendf(nil, `{"rule_updates":[],"marks":[],"notes":[{"title":"星图草稿","decision":%q,"domain":"work","status_tag":"decided","authority_anchor":%q,"human_quote":%q}]}`, decision, g.anchor, decision)}, nil
	case "fold_trunk":
		return llm.Response{RawJSON: []byte(`{"nodes":[{"summary_text":"保留星图草稿"}]}`)}, nil
	}
	return llm.Response{}, fmt.Errorf("unexpected call %s", r.TaskName)
}

func pathsAt(dir string) config.Paths {
	return config.Paths{DataDir: filepath.Join(dir, "data"), ConfigDir: filepath.Join(dir, "config"), CacheDir: filepath.Join(dir, "cache")}
}

func (j *journal) compile(dir string, gen llm.Generator) (compile.Result, error) {
	paths := pathsAt(dir)
	if err := paths.EnsureDirs(); err != nil {
		return compile.Result{}, err
	}
	s, err := j.snapshot()
	if err != nil {
		return compile.Result{}, err
	}
	reader, closeServer, err := s.serve(dir)
	if err != nil {
		return compile.Result{}, err
	}
	defer closeServer()
	res, err := compile.Run(context.Background(), paths, j.cfg, compile.Options{Reader: reader, Generator: gen, NowMs: at + 3600000})
	if err == nil && (res.EpisodesRetry != 0 || res.EpisodesQuarantine != 0) {
		err = fmt.Errorf("compile incomplete: %v", res.Warnings)
	}
	return res, err
}

func (j *journal) recall(dir string) (spine.RecallResult, error) {
	r := spine.NewReader(pathsAt(dir), j.cfg)
	defer r.Close()
	return r.Recall(context.Background(), spine.RecallRequest{Query: "星图", Scope: "repo:sample/chart", Domain: "work", NowMs: at + 3600000})
}

func demoConfig() *config.Config {
	cfg := config.DefaultConfig(config.ProfileCompanion)
	cfg.Timezone = "UTC"
	cfg.WebAccounts = []config.WebAccount{
		{Provider: "gemini", AccountKey: "demo", Scope: "repo:sample/chart", Domain: "work", CompilePolicy: "compile"},
		{Provider: "*", AccountKey: "*", CompilePolicy: "archive_only"},
	}
	return cfg
}

// Run only in a fresh scratch directory. The old browser and second device
// don't have to be online together.
func demo(dir string, out io.Writer) error {
	cfg := demoConfig()
	hub, err := openJournal(filepath.Join(dir, "archive.db"), cfg)
	if err != nil {
		return err
	}
	defer hub.Close()
	events := sample()
	path := filepath.Join(dir, "edge.db")
	edge, err := openJournal(path, cfg)
	if err != nil {
		return err
	}
	defer edge.Close()
	for _, e := range events[:9] {
		if err = edge.accept(e); err != nil {
			return err
		}
	}
	lost := errors.New("lost receipt")
	err = edge.flush(func(e Event) error {
		if err := hub.accept(e); err != nil {
			return err
		}
		return lost
	})
	if !errors.Is(err, lost) {
		return fmt.Errorf("expected lost receipt, got %v", err)
	}
	if err = edge.Close(); err != nil {
		return err
	}
	fmt.Fprintln(out, "合成演示 · 收端已提交，回执丢失。关闭采集端，再从磁盘恢复。")
	edge, err = openJournal(path, cfg)
	if err != nil {
		return err
	}
	defer edge.Close()
	if err = edge.flush(hub.accept); err != nil {
		return err
	}
	second, err := openJournal(filepath.Join(dir, "second.db"), cfg)
	if err != nil {
		return err
	}
	defer second.Close()
	for _, e := range events {
		if err = second.accept(e); err != nil {
			return err
		}
	}
	if err = second.flush(hub.accept); err != nil {
		return err
	}
	items, err := hub.timeline()
	if err != nil {
		return err
	}
	if len(items) != len(events) {
		return fmt.Errorf("expected %d events, got %d", len(events), len(items))
	}
	for _, it := range items {
		fmt.Fprintf(out, "%02d  %-10s %-9s %s\n", it.Order, it.Kind, it.Origin, it.Text)
	}
	model := fixtureModel{source.FormatH8CAnchor("archive", "archive", items[0].key(), items[0].AnchorID)}
	first, err := hub.compile(dir, model)
	if err != nil {
		return err
	}
	replay, err := hub.compile(dir, model)
	if err != nil {
		return err
	}
	found, err := hub.recall(dir)
	if err != nil {
		return err
	}
	if first.EpisodesCompiled != 1 || replay.EpisodesScanned != 0 || len(found.Notes) != 1 ||
		found.Notes[0].AuthorityAnchor != model.anchor || found.Notes[0].StatusTag != "decided" {
		return fmt.Errorf("unexpected compilation: compiled=%d replay=%d notes=%d", first.EpisodesCompiled, replay.EpisodesScanned, len(found.Notes))
	}
	fmt.Fprintf(out, "编译 %d 次，重放扫描 %d 次，离线检索命中 %d 条 · %s\n模拟原片锚点 %s\n", first.EpisodesCompiled, replay.EpisodesScanned, len(found.Notes), found.Notes[0].Decision, model.anchor)
	return nil
}

// replay accepts only synthetic, normalized observations from the browser
// fixture. It never gives arbitrary input to the compiler or a model.
func replay(dir string, offline bool, in io.Reader, out io.Writer) error {
	cfg := demoConfig()
	j, err := openJournal(filepath.Join(dir, "poc-edge.db"), cfg)
	if err != nil {
		return err
	}
	defer j.Close()
	d := json.NewDecoder(in)
	d.DisallowUnknownFields()
	for {
		var e Event
		if err = d.Decode(&e); errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if err = j.accept(e); err != nil {
			return err
		}
	}
	hub, err := openJournal(filepath.Join(dir, "poc-receiver.db"), cfg)
	if err != nil {
		return err
	}
	defer hub.Close()
	if !offline {
		if err = j.flush(hub.accept); err != nil {
			return err
		}
	}
	items, err := hub.timeline()
	if err != nil {
		return err
	}
	if items == nil {
		items = []item{}
	}
	return json.NewEncoder(out).Encode(items)
}

func run() error {
	fromStdin := flag.Bool("replay", false, "replay normalized demo events from stdin without compiling")
	dirFlag := flag.String("dir", "", "use an existing private fixture directory for replay")
	offline := flag.Bool("offline", false, "queue events without delivering them")
	flag.Parse()
	if *fromStdin && *dirFlag != "" {
		dir, err := filepath.Abs(*dirFlag)
		if err != nil {
			return err
		}
		return replay(dir, *offline, os.Stdin, os.Stdout)
	}
	if *offline || *dirFlag != "" {
		return errors.New("-offline requires -replay and -dir; -dir requires -replay")
	}
	dir, err := os.MkdirTemp("", "webpoc-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if *fromStdin {
		return replay(dir, false, os.Stdin, os.Stdout)
	}
	return demo(dir, os.Stdout)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
