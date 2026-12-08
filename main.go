package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

type runMode string

const (
	modeTest            runMode = "test"
	modeLint            runMode = "lint"
	modeLintDownstream  runMode = "lint-downstream"
	modeLintReport      runMode = "lint-report"
	modeLintConventions runMode = "lint-conventions"
	modeFmt             runMode = "fmt"
	modeChangedPkgs     runMode = "changed-pkgs"
)

func main() {
	root := flag.String("root", ".", "repository root")
	base := flag.String("base", "HEAD", "git base revision")
	mode := flag.String("mode", string(modeTest), "output mode: test, lint, lint-downstream, lint-report, lint-conventions, fmt, changed-pkgs")
	lintJSON := flag.String("lint-json", "", "golangci-lint JSON report to filter in lint-report mode")
	includeNonTest := flag.Bool("include-non-test", false, "include affected packages without *_test.go in test mode")
	verbose := flag.Bool("verbose", false, "print impact selection diagnostics to stderr")
	timingFlag := flag.Bool("timing", false, "print per-phase analysis durations to stderr")
	cacheDir := flag.String("cache-dir", "", "directory for cached analysis results (default: <user cache dir>/go-impact)")
	noCache := flag.Bool("no-cache", false, "always run a fresh analysis and do not read or write the result cache")
	flag.Parse()
	if *timingFlag {
		timing.enable()
	}
	cache := newResultCache(*cacheDir, *noCache)

	if runMode(*mode) == modeLintReport {
		os.Exit(runLintReport(*root, *base, *lintJSON, cache))
	}

	items, err := runImpactWithCache(*root, *base, runMode(*mode), *includeNonTest, *verbose, cache)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "impact: %v\n", err)
		os.Exit(1)
	}
	for _, item := range items {
		_, writeErr := fmt.Fprintln(os.Stdout, item)
		if writeErr != nil {
			os.Exit(1)
		}
	}
}

func runImpact(root, base string, mode runMode, includeNonTest, verbose bool) ([]string, error) {
	return runImpactWithCache(root, base, mode, includeNonTest, verbose, nil)
}

func runImpactWithCache(root, base string, mode runMode, includeNonTest, verbose bool, cache *resultCache) ([]string, error) {
	switch mode {
	case modeTest, modeLint, modeLintDownstream, modeLintConventions, modeFmt, modeChangedPkgs:
	case modeLintReport:
		return nil, errors.New("lint-report mode is handled by runLintReport")
	default:
		return nil, fmt.Errorf("unsupported mode %q", mode)
	}

	inGit, err := isGitRepo(root)
	if err != nil {
		return nil, err
	}
	if !inGit {
		return fallbackNonGit(root, mode)
	}

	changedFiles, err := collectChangedFiles(root, base)
	if err != nil {
		return nil, err
	}
	if len(changedFiles) == 0 {
		return nil, nil
	}

	if mode == modeFmt {
		return existingChangedGoFiles(root, changedFiles), nil
	}

	if mode == modeLint || mode == modeLintConventions {
		light, lightErr := buildLightRepoIndex(root)
		if lightErr != nil {
			return nil, lightErr
		}
		if mode == modeLint {
			return directChangedPackages(light, changedFiles), nil
		}
		return changedConventionDirs(light, changedFiles), nil
	}

	result, err := cachedFullAnalysis(root, base, changedFiles, verbose, cache)
	if err != nil {
		return nil, err
	}

	switch mode {
	case modeLintDownstream:
		return result.Downstream, nil
	case modeChangedPkgs:
		return result.Affected, nil
	case modeTest:
		if includeNonTest {
			return result.TestAll, nil
		}
		return result.Test, nil
	case modeLint, modeLintConventions, modeFmt, modeLintReport:
		return nil, nil
	}
	return nil, nil
}

// cachedFullAnalysis 优先复用相同输入下已缓存的完整分析结果；--verbose 需要实时打印传播诊断，因此总是重新分析。
func cachedFullAnalysis(root, base string, changedFiles []string, verbose bool, cache *resultCache) (*analysisResult, error) {
	var key string
	if cache != nil {
		var keyErr error
		key, keyErr = analysisCacheKey(root, base, changedFiles)
		if keyErr != nil {
			return nil, keyErr
		}
		timing.mark("compute cache key")
		if !verbose {
			if cached, ok := cache.load(key); ok {
				timing.mark("cache hit")
				return cached, nil
			}
		}
	}
	result, err := runFullAnalysis(root, base, changedFiles, verbose)
	if err != nil {
		return nil, err
	}
	if cache != nil {
		cache.store(key, result)
	}
	return result, nil
}

// runFullAnalysis 执行一次完整类型化分析，并一次性算出所有依赖完整分析的模式结果。
func runFullAnalysis(root, base string, changedFiles []string, verbose bool) (*analysisResult, error) {
	idx, err := buildRepoIndex(root)
	if err != nil {
		return nil, err
	}
	analysis, err := analyzeDiff(root, base, idx, changedFiles)
	if err != nil {
		return nil, err
	}
	timing.mark("analyze diff")
	prop := propagateImpact(idx, analysis, verbose)
	timing.mark("propagate impact")
	return &analysisResult{
		Test:            prop.testPackages(idx, false),
		TestAll:         prop.testPackages(idx, true),
		Downstream:      prop.downstreamLintPackages(idx),
		Affected:        prop.allAffectedPackages(idx),
		AddedEnumConsts: sortedKeys(analysis.addedEnumConsts),
	}, nil
}

func fallbackNonGit(root string, mode runMode) ([]string, error) {
	idx, err := buildLightRepoIndex(root)
	if err != nil {
		return nil, err
	}
	switch mode {
	case modeFmt:
		return idx.allGoFiles(), nil
	case modeLintConventions:
		return idx.allRelDirs(), nil
	case modeLintDownstream, modeLintReport:
		return nil, nil
	case modeLint, modeChangedPkgs:
		return idx.allRelDirs(), nil
	case modeTest:
		var pkgs []string
		for _, pkg := range idx.packages {
			if !pkg.hasTests || idx.isTestIgnored(pkg.importPath) {
				continue
			}
			pkgs = append(pkgs, pkg.relDir)
		}
		sort.Strings(pkgs)
		return pkgs, nil
	}
	return nil, nil
}

func existingChangedGoFiles(root string, changedFiles []string) []string {
	var files []string
	for _, rel := range changedFiles {
		if !strings.HasSuffix(rel, ".go") {
			continue
		}
		_, statErr := os.Stat(joinRoot(root, rel))
		if statErr == nil {
			files = append(files, rel)
		}
	}
	sort.Strings(files)
	return files
}

func directChangedPackages(idx *repoIndex, changedFiles []string) []string {
	seen := make(map[string]struct{})
	for _, rel := range changedFiles {
		if !strings.HasSuffix(rel, ".go") {
			continue
		}
		dir := relDirOfFile(rel)
		if imp, ok := idx.dirToImport[dir]; ok {
			seen[idx.packages[imp].relDir] = struct{}{}
		}
	}
	return sortedKeys(seen)
}

func changedConventionDirs(idx *repoIndex, changedFiles []string) []string {
	seen := make(map[string]struct{})
	for _, rel := range changedFiles {
		if !strings.HasSuffix(rel, ".go") {
			continue
		}
		dir := relDirOfFile(rel)
		if _, ok := idx.dirToImport[dir]; ok {
			seen[dir] = struct{}{}
		}
	}
	return sortedKeys(seen)
}
