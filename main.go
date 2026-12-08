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
	flag.Parse()

	if runMode(*mode) == modeLintReport {
		os.Exit(runLintReport(*root, *base, *lintJSON))
	}

	items, err := runImpact(*root, *base, runMode(*mode), *includeNonTest, *verbose)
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

	idx, err := buildRepoIndex(root)
	if err != nil {
		return nil, err
	}

	analysis, err := analyzeDiff(root, base, idx, changedFiles)
	if err != nil {
		return nil, err
	}
	result := propagateImpact(idx, analysis, verbose)

	switch mode {
	case modeLintDownstream:
		return result.downstreamLintPackages(idx), nil
	case modeChangedPkgs:
		return result.allAffectedPackages(idx), nil
	case modeTest:
		return result.testPackages(idx, includeNonTest), nil
	case modeLint, modeLintConventions, modeFmt, modeLintReport:
		return nil, nil
	}
	return nil, nil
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
