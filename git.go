package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func isGitRepo(root string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = root
	output, err := cmd.Output()
	if err != nil {
		return false, nil
	}
	return strings.TrimSpace(string(output)) == "true", nil
}

func hasGitRevision(ctx context.Context, root, rev string) bool {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", "--quiet", rev+"^{commit}")
	cmd.Dir = root
	return cmd.Run() == nil
}

// gitRelPrefix 返回 root 相对 Git 仓库根目录的斜杠前缀（如 Monorepo 下返回 "backend/"，仓库根目录返回 ""）。
func gitRelPrefix(ctx context.Context, root string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-prefix")
	cmd.Dir = root
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-prefix: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func collectChangedFiles(root, base string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var tracked []string
	if hasGitRevision(ctx, root, base) {
		var err error
		// --relative 确保 Monorepo 子目录（如 backend/）下返回的路径相对 root，与 ls-files 保持一致。
		tracked, err = runGitLines(ctx, root, "diff", base, "--relative", "--name-only", "--no-renames", "--diff-filter=ACMD")
		if err != nil {
			return nil, fmt.Errorf("git diff %s: %w", base, err)
		}
	} else {
		// 全新未产生首个 commit 的仓库：把暂存区/工作区已追踪文件一并视作本次新增。
		var err error
		tracked, err = runGitLines(ctx, root, "ls-files")
		if err != nil {
			return nil, fmt.Errorf("git ls-files tracked: %w", err)
		}
	}

	untracked, err := runGitLines(ctx, root, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}

	seen := make(map[string]struct{}, len(tracked)+len(untracked))
	for _, rel := range tracked {
		seen[filepath.ToSlash(rel)] = struct{}{}
	}
	for _, rel := range untracked {
		seen[filepath.ToSlash(rel)] = struct{}{}
	}
	return sortedKeys(seen), nil
}

func runGitLines(ctx context.Context, root string, args ...string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = root
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("run git %s: %w", strings.Join(args, " "), err)
	}
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			lines = append(lines, line)
		}
	}
	scanErr := scanner.Err()
	if scanErr != nil {
		return nil, fmt.Errorf("scan git output: %w", scanErr)
	}
	return lines, nil
}

// loadBaseFiles 批量读取基准版本的文件内容；不存在于基准版本的新增文件不在返回 map 中。
func loadBaseFiles(root, base string, relPaths []string) (map[string][]byte, error) {
	result := make(map[string][]byte, len(relPaths))
	if len(relPaths) == 0 {
		return result, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if !hasGitRevision(ctx, root, base) {
		return result, nil
	}
	prefix, err := gitRelPrefix(ctx, root)
	if err != nil {
		return nil, err
	}

	var stdinBuf bytes.Buffer
	for _, rel := range relPaths {
		stdinBuf.WriteString(base)
		stdinBuf.WriteByte(':')
		stdinBuf.WriteString(prefix)
		stdinBuf.WriteString(filepath.ToSlash(rel))
		stdinBuf.WriteByte('\n')
	}

	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch")
	cmd.Dir = root
	cmd.Stdin = &stdinBuf
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file --batch: %w", err)
	}

	reader := bufio.NewReader(bytes.NewReader(output))
	for _, rel := range relPaths {
		header, readErr := reader.ReadString('\n')
		if readErr != nil {
			return nil, fmt.Errorf("read git cat-file header for %s: %w", rel, readErr)
		}
		header = strings.TrimRight(header, "\r\n")
		if strings.HasSuffix(header, " missing") {
			continue
		}
		fields := strings.Fields(header)
		if len(fields) < 3 {
			return nil, fmt.Errorf("unexpected git cat-file header %q", header)
		}
		size, parseErr := strconv.Atoi(fields[2])
		if parseErr != nil || size < 0 {
			return nil, fmt.Errorf("invalid git object size in %q", header)
		}
		content := make([]byte, size)
		_, fullErr := io.ReadFull(reader, content)
		if fullErr != nil {
			return nil, fmt.Errorf("read git object body for %s: %w", rel, fullErr)
		}
		// Consume trailing LF emitted after each object body by git cat-file --batch.
		_, lfErr := reader.ReadByte()
		if lfErr != nil && !errors.Is(lfErr, io.EOF) {
			return nil, fmt.Errorf("read git object trailer for %s: %w", rel, lfErr)
		}
		result[filepath.ToSlash(rel)] = content
	}
	return result, nil
}

func sortedKeys(values map[string]struct{}) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
