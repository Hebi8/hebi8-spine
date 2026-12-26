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
	runCheck := func() (string, error) {
		cmd := exec.Command("sh", "-c", string(script))
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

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
	}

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
