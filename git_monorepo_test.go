package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func runGitForTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=tester",
		"GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester",
		"GIT_COMMITTER_EMAIL=tester@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
}

func TestMonorepoSubdirAndUnbornRepo(t *testing.T) {
	repoRoot := t.TempDir()
	backendDir := filepath.Join(repoRoot, "backend")
	libDir := filepath.Join(backendDir, "pkg", "calc")
	callerDir := filepath.Join(backendDir, "internal", "app")

	for _, dir := range []string{libDir, callerDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	write := func(rel, content string) {
		t.Helper()
		full := filepath.Join(backendDir, rel)
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	write("go.mod", "module example.com/monorepo/backend\n\ngo 1.24\n")
	write("pkg/calc/calc.go", "package calc\n\nfunc Add(a, b int) int { return a + b }\n")
	write("pkg/calc/calc_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { _ = Add(1, 2) }\n")
	write("internal/app/app.go", "package app\n\nimport \"example.com/monorepo/backend/pkg/calc\"\n\nfunc Run() int { return calc.Add(1, 2) }\n")
	write("internal/app/app_test.go", "package app\n\nimport \"testing\"\n\nfunc TestRun(t *testing.T) { _ = Run() }\n")

	runGitForTest(t, repoRoot, "init", "-b", "main")

	// 1. 尚无首次 commit（unborn HEAD）时，应正常识别子目录下所有 Go 文件与测试包。
	unbornTests, err := runImpact(backendDir, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("unborn repo runImpact failed: %v", err)
	}
	if !slices.Contains(unbornTests, "./pkg/calc") || !slices.Contains(unbornTests, "./internal/app") {
		t.Fatalf("unexpected unborn test packages: %v", unbornTests)
	}

	// 2. 提交基线后，仅改动 backend/pkg/calc/calc.go，验证 Monorepo 子目录下增量传播准确命中调用方。
	runGitForTest(t, repoRoot, "add", ".")
	runGitForTest(t, repoRoot, "commit", "-m", "init")

	write("pkg/calc/calc.go", "package calc\n\nfunc Add(a, b int) int { return a + b + 1 }\n")

	changedFmt, err := runImpact(backendDir, "HEAD", modeFmt, false, false)
	if err != nil {
		t.Fatalf("monorepo modeFmt failed: %v", err)
	}
	if !slices.Equal(changedFmt, []string{"pkg/calc/calc.go"}) {
		t.Fatalf("modeFmt = %v, want [pkg/calc/calc.go]", changedFmt)
	}

	impactedTests, err := runImpact(backendDir, "HEAD", modeTest, false, false)
	if err != nil {
		t.Fatalf("monorepo modeTest failed: %v", err)
	}
	if !slices.Contains(impactedTests, "./pkg/calc") || !slices.Contains(impactedTests, "./internal/app") {
		t.Fatalf("monorepo modeTest = %v, want both ./pkg/calc and ./internal/app", impactedTests)
	}
}
