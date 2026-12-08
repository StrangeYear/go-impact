package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

type lintIssue struct {
	FromLinter string `json:"FromLinter"`
	Text       string `json:"Text"`
	Pos        struct {
		Filename string `json:"Filename"`
		Line     int    `json:"Line"`
		Column   int    `json:"Column"`
	} `json:"Pos"`
}

type lintReport struct {
	Issues []lintIssue `json:"Issues"`
}

// runLintReport 过滤下游补查的 golangci JSON 结果：编译错误全部保留，exhaustive 只保留缺少本次新增枚举常量的问题，
// 其余历史问题交给 lint-full。返回进程退出码：有保留问题或无法完成过滤时为 1。
func runLintReport(root, base, path string, cache *resultCache) int {
	issues, err := filterLintReport(root, base, path, cache)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "impact: %v\n", err)
		return 1
	}
	var out strings.Builder
	for _, issue := range issues {
		fmt.Fprintf(&out, "%s:%d:%d: %s (%s)\n", issue.Pos.Filename, issue.Pos.Line, issue.Pos.Column, issue.Text, issue.FromLinter)
	}
	if len(issues) == 0 {
		return 0
	}
	fmt.Fprintf(&out, "%d downstream issue(s)\n", len(issues))
	_, writeErr := os.Stdout.WriteString(out.String())
	if writeErr != nil {
		return 2
	}
	return 1
}

func filterLintReport(root, base, path string, cache *resultCache) ([]lintIssue, error) {
	if path == "" {
		return nil, errors.New("lint-report requires --lint-json (file path or - for stdin)")
	}
	var content []byte
	var err error
	if path == "-" {
		content, err = io.ReadAll(os.Stdin)
	} else {
		content, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read lint report: %w", err)
	}
	var report lintReport
	err = json.Unmarshal(content, &report)
	if err != nil {
		return nil, fmt.Errorf("parse lint report: %w", err)
	}
	added, err := addedEnumConstants(root, base, cache)
	if err != nil {
		return nil, err
	}
	var kept []lintIssue
	for _, issue := range report.Issues {
		if keepDownstreamIssue(issue, added) {
			kept = append(kept, issue)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		if kept[i].Pos.Filename != kept[j].Pos.Filename {
			return kept[i].Pos.Filename < kept[j].Pos.Filename
		}
		return kept[i].Pos.Line < kept[j].Pos.Line
	})
	return kept, nil
}

func addedEnumConstants(root, base string, cache *resultCache) (map[string]struct{}, error) {
	changedFiles, err := collectChangedFiles(root, base)
	if err != nil {
		return nil, err
	}
	if len(changedFiles) == 0 {
		return map[string]struct{}{}, nil
	}
	result, err := cachedFullAnalysis(root, base, changedFiles, false, cache)
	if err != nil {
		return nil, err
	}
	added := make(map[string]struct{}, len(result.AddedEnumConsts))
	for _, name := range result.AddedEnumConsts {
		added[name] = struct{}{}
	}
	return added, nil
}

// keepDownstreamIssue 判断下游问题是否由本次改动引起：typecheck 表示编译失败；exhaustive 的缺失列表含新增常量时才算。
func keepDownstreamIssue(issue lintIssue, added map[string]struct{}) bool {
	switch issue.FromLinter {
	case "typecheck":
		return true
	case "exhaustive":
		_, missing, found := strings.Cut(issue.Text, ": ")
		if !found || !strings.HasPrefix(issue.Text, "missing ") {
			return false
		}
		for item := range strings.SplitSeq(missing, ",") {
			name := strings.TrimSpace(item)
			if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
				name = name[dot+1:]
			}
			if _, ok := added[name]; ok {
				return true
			}
		}
	}
	return false
}
