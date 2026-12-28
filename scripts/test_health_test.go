package scripts_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckTestHealthGate(t *testing.T) {
	script, err := os.ReadFile("check-test-health.sh")
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	t.Setenv("HOME", repo)
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	writeFile := func(rel, content string) {
		t.Helper()
		full := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		runGit("add", rel)
	}
	runScript := func(src string) (string, error) {
		cmd := exec.Command("sh", "-c", src)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	runCheck := func() (string, error) { return runScript(string(script)) }

	runGit("init", "-q")
	writeFile("pkg/demo/demo_test.go", "package demo_test\n\nimport \"testing\"\n\nfunc TestCleanInvariant(t *testing.T) {\n\tt."+"Parallel()\n}\n")
	if out, err := runCheck(); err != nil {
		t.Fatalf("expected clean fixture to pass, got: %s (%v)", out, err)
	}

	cases := []struct {
		name string
		rel  string
		body string
		want string
	}{
		{
			name: "raw unix listen",
			rel:  "pkg/demo/unix_test.go",
			body: "package demo_test\nimport (\"net\"; \"testing\")\nfunc TestUnix(t *testing.T) { _, _ = net." + "Listen(\"unix\", \"/tmp/a.sock\") }\n",
			want: "spinetest.ListenUnixHTTP",
		},
		{
			name: "forbidden sleep",
			rel:  "pkg/demo/sleep_test.go",
			body: "package demo_test\nimport (\"testing\"; \"time\")\nfunc TestWait(t *testing.T) { time." + "Sleep(time.Millisecond) }\n",
			want: "time.Sleep is forbidden",
		},
		{
			name: "parallel plus setenv",
			rel:  "pkg/demo/mix_test.go",
			body: "package demo_test\nimport \"testing\"\nfunc TestMix(t *testing.T) {\n\tt." + "Parallel()\n\tt." + "Setenv(\"K\", \"V\")\n}\n",
			want: "mixes t.Parallel() with Setenv/Chdir",
		},
		{
			name: "ticket named test",
			rel:  "pkg/demo/ticket_test.go",
			body: "package demo_test\nimport \"testing\"\nfunc Test" + "B4Regression(t *testing.T) {}\n",
			want: "ticket/bug ID naming",
		},
		{
			name: "openwriter ratchet",
			rel:  "pkg/demo/writer_test.go",
			body: "package demo_test\nimport \"testing\"\nfunc TestW(t *testing.T) {\n\t_ = store." + "OpenWriter(nil, paths)\n\t_ = store." + "OpenWriter(nil, paths)\n}\n",
			want: "store.OpenWriter calls outside internal/store/ exceeds ceiling",
		},
		{
			name: "oversized test function",
			rel:  "pkg/demo/huge_func_test.go",
			body: "package demo_test\nimport \"testing\"\nfunc TestHuge(t *testing.T) {\n" + strings.Repeat("\t_ = 1\n", 252) + "}\n",
			want: "ceiling 250",
		},
		{
			name: "oversized test file",
			rel:  "pkg/demo/huge_file_test.go",
			body: "package demo_test\n" + strings.Repeat("// line\n", 855),
			want: "exceeds 850-line test file ceiling",
		},
		{
			name: "oversized prod go file",
			rel:  "pkg/demo/huge_prod.go",
			body: "package demo\n" + strings.Repeat("// line\n", 1205),
			want: "exceeds 1200-line production file ceiling",
		},
		{
			name: "oversized prod ts file",
			rel:  "desktop/web/src/huge.ts",
			body: strings.Repeat("export const x = 1;\n", 1205),
			want: "exceeds 1200-line production file ceiling",
		},
		{
			name: "oversized web test file",
			rel:  "desktop/web/tests/huge.test.ts",
			body: "import test from \"node:test\";\n" + strings.Repeat("// line\n", 855),
			want: "exceeds 850-line test file ceiling",
		},
		{
			name: "web anti-cement readFileSync src scan",
			rel:  "desktop/web/tests/cement.test.ts",
			body: "import { readFileSync } from \"node:fs\";\nconst src = readFileSync(\"../src/App.tsx\", \"utf8\");\nvoid src;\n",
			want: "anti-cement",
		},
		{
			name: "web anti-cement ./src relative scan",
			rel:  "desktop/web/tests/cement_dot_src.test.ts",
			body: "import { readFileSync } from \"node:fs\";\nconst src = readFileSync(\"./src/App.tsx\", \"utf8\");\nvoid src;\n",
			want: "anti-cement",
		},
		{
			name: "web anti-cement path join src scan",
			rel:  "desktop/web/tests/cement_join.test.ts",
			body: "import { readFileSync } from \"node:fs\";\nimport { join } from \"node:path\";\nconst src = readFileSync(join(process.cwd(), \"src\", \"App.tsx\"), \"utf8\");\nvoid src;\n",
			want: "anti-cement",
		},
		{
			name: "web anti-cement helper file src scan",
			rel:  "desktop/web/tests/helper.ts",
			body: "import { readFileSync } from \"node:fs\";\nexport const dump = () => readFileSync(\"../src/App.tsx\", \"utf8\");\n",
			want: "anti-cement",
		},
	}

	// Web test importing ../src while reading a local fixture must pass; synthetic legacy ceiling entry must pass <= ceiling and fail > ceiling.
	legacyScript := strings.Replace(string(script), "LEGACY_PROD_FILE_CEILINGS = {", "LEGACY_PROD_FILE_CEILINGS = {\"pkg/demo/legacy.go\": 1250, ", 1)
	writeFile("pkg/demo/legacy.go", "package demo\n"+strings.Repeat("// line\n", 1210))
	writeFile("desktop/web/tests/clean.test.ts", "import { readFileSync } from \"node:fs\";\nimport { api } from \"../src/api.ts\";\nvoid readFileSync(\"./fixture.json\", \"utf8\");\nvoid api;\n")
	if out, err := runScript(legacyScript); err != nil {
		t.Fatalf("expected legacy ceiling and fixture read to pass, got: %s (%v)", out, err)
	}
	writeFile("pkg/demo/legacy.go", "package demo\n"+strings.Repeat("// line\n", 1255))
	if out, err := runScript(legacyScript); err == nil || !strings.Contains(out, "exceeds legacy ratchet ceiling 1250") {
		t.Fatalf("expected legacy ceiling breach, got out=%q err=%v", out, err)
	}
	runGit("rm", "-f", "-q", "pkg/demo/legacy.go", "desktop/web/tests/clean.test.ts")

	// Partial staging: staged oversized prod file must still fail even if worktree copy is shrunk.
	t.Run("partial staging prod ceiling", func(t *testing.T) {
		rel := "desktop/web/src/staged_huge.ts"
		writeFile(rel, strings.Repeat("export const x = 1;\n", 1205))
		t.Cleanup(func() {
			runGit("rm", "-f", "-q", rel)
		})
		if err := os.WriteFile(filepath.Join(repo, rel), []byte("export const x = 1;\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := runCheck()
		if err == nil || !strings.Contains(out, "(index)") || !strings.Contains(out, "exceeds 1200-line production file ceiling") {
			t.Fatalf("expected staged index ceiling breach, got out=%q err=%v", out, err)
		}
	})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(tc.rel, tc.body)
			t.Cleanup(func() {
				runGit("rm", "-f", "-q", tc.rel)
			})
			out, err := runCheck()
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("case %s: want error containing %q, got out=%q err=%v", tc.name, tc.want, out, err)
			}
		})
	}
}
