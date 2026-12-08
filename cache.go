package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

// 结果缓存：一次完整类型化分析会同时算出 test / lint-downstream / changed-pkgs / lint-report 需要的全部结果，
// 而门禁通常在同一工作区状态下先后调用多个模式。缓存键覆盖分析的全部输入（工具版本、Go 环境、基准提交、
// 仓库内全部 Go 源文件与模块文件内容、改动文件内容），任一输入变化都会换键，因此命中时的结果与重新分析一致。

const (
	cacheFormatVersion = "go-impact-result-v1"
	cacheMaxAge        = 72 * time.Hour
)

// analysisResult 是一次完整分析的全部模式输出。
type analysisResult struct {
	Test            []string `json:"test"`
	TestAll         []string `json:"testAll"`
	Downstream      []string `json:"downstream"`
	Affected        []string `json:"affected"`
	AddedEnumConsts []string `json:"addedEnumConsts"`
}

// resultCache 为 nil 时表示禁用缓存。
type resultCache struct {
	dir string
}

// newResultCache 解析缓存目录：显式目录优先，否则使用用户缓存目录下的 go-impact；disabled 为 true 时返回 nil。
func newResultCache(dir string, disabled bool) *resultCache {
	if disabled {
		return nil
	}
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return nil
		}
		dir = filepath.Join(base, "go-impact")
	}
	return &resultCache{dir: dir}
}

func (c *resultCache) load(key string) (*analysisResult, bool) {
	if c == nil {
		return nil, false
	}
	path := filepath.Join(c.dir, key+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var res analysisResult
	if json.Unmarshal(data, &res) != nil {
		return nil, false
	}
	now := time.Now()
	// 刷新访问时间，使清理按最近使用时间淘汰；失败不影响命中。
	_ = os.Chtimes(path, now, now)
	return &res, true
}

// store 以临时文件加重命名的方式原子写入，并顺带清理超过保留期的旧条目；写入失败只影响后续命中率。
func (c *resultCache) store(key string, res *analysisResult) {
	if c == nil {
		return
	}
	if os.MkdirAll(c.dir, 0o755) != nil {
		return
	}
	data, err := json.Marshal(res)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(c.dir, key+".*.tmp")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	_, writeErr := tmp.Write(data)
	closeErr := tmp.Close()
	if writeErr != nil || closeErr != nil || os.Rename(tmpName, filepath.Join(c.dir, key+".json")) != nil {
		_ = os.Remove(tmpName)
		return
	}
	c.prune()
}

func (c *resultCache) prune() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-cacheMaxAge)
	for _, entry := range entries {
		info, infoErr := entry.Info()
		if infoErr != nil || entry.IsDir() || !info.ModTime().Before(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(c.dir, entry.Name()))
	}
}

// analysisCacheKey 计算一次完整分析的输入指纹。
func analysisCacheKey(root, base string, changedFiles []string) (string, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h := sha256.New()
	writeKeyPart(h, cacheFormatVersion)
	writeKeyPart(h, toolFingerprint())
	writeKeyPart(h, absRoot)

	baseRev := "<no-base>"
	if hasGitRevision(ctx, absRoot, base) {
		lines, revErr := runGitLines(ctx, absRoot, "rev-parse", "--verify", base+"^{commit}")
		if revErr != nil || len(lines) == 0 {
			return "", fmt.Errorf("resolve base %s: %w", base, revErr)
		}
		baseRev = lines[0]
	}
	writeKeyPart(h, baseRev)

	goEnv, err := goEnvFingerprint(ctx, absRoot)
	if err != nil {
		return "", err
	}
	writeKeyPart(h, goEnv)

	tasks, err := walkGoFiles(absRoot)
	if err != nil {
		return "", err
	}
	files := make([]string, 0, len(tasks)+len(changedFiles)+5)
	for _, task := range tasks {
		files = append(files, task.relPath)
	}
	files = append(files, "go.mod", "go.sum", "go.work", "go.work.sum", ".testignore")
	files = append(files, changedFiles...)
	sort.Strings(files)
	files = compactStrings(files)

	writeKeyPart(h, strings.Join(changedFiles, "\n"))
	for _, rel := range files {
		hashErr := writeFileHash(h, absRoot, rel)
		if hashErr != nil {
			return "", hashErr
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func writeKeyPart(h hash.Hash, part string) {
	_, _ = io.WriteString(h, part)
	_, _ = h.Write([]byte{0})
}

// writeFileHash 把文件路径与内容摘要写入指纹；不存在的文件以固定占位参与，使新增与删除都会改变指纹。
func writeFileHash(h hash.Hash, absRoot, rel string) error {
	writeKeyPart(h, rel)
	f, err := os.Open(joinRoot(absRoot, rel))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeKeyPart(h, "<missing>")
			return nil
		}
		return fmt.Errorf("open %s: %w", rel, err)
	}
	fileHash := sha256.New()
	_, copyErr := io.Copy(fileHash, f)
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("read %s: %w", rel, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close %s: %w", rel, closeErr)
	}
	writeKeyPart(h, hex.EncodeToString(fileHash.Sum(nil)))
	return nil
}

// toolFingerprint 标识当前 go-impact 二进制：发布版本加 VCS 修订号，并叠加可执行文件大小与修改时间，
// 保证本地重新编译的开发版本不会复用旧版本写入的结果。
func toolFingerprint() string {
	var parts []string
	if info, ok := debug.ReadBuildInfo(); ok {
		parts = append(parts, info.Main.Version, info.GoVersion)
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" || setting.Key == "vcs.modified" {
				parts = append(parts, setting.Key+"="+setting.Value)
			}
		}
	}
	if exe, err := os.Executable(); err == nil {
		if st, statErr := os.Stat(exe); statErr == nil {
			parts = append(parts, fmt.Sprintf("%d:%d", st.Size(), st.ModTime().UnixNano()))
		}
	}
	return strings.Join(parts, "|")
}

// goEnvFingerprint 记录会影响 go/packages 加载与构建约束求值的 Go 环境。
func goEnvFingerprint(ctx context.Context, root string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", "env", "GOVERSION", "GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT", "GOWORK", "GOARM64", "GOAMD64")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go env: %w", err)
	}
	return string(out), nil
}

func compactStrings(sorted []string) []string {
	out := sorted[:0]
	for i, s := range sorted {
		if i > 0 && s == sorted[i-1] {
			continue
		}
		out = append(out, s)
	}
	return out
}
