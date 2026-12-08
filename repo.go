package main

import (
	"bufio"
	"errors"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"
)

type symKind int

const (
	symFunc symKind = iota
	symMethod
	symType
	symField
	symVar
	symConst
	symInit
)

type symID struct {
	pkgPath   string
	ownerType string
	name      string
	kind      symKind
}

// String 返回符号的规范化文本标识。
func (s symID) String() string {
	if s.ownerType != "" {
		return s.pkgPath + "." + s.ownerType + "." + s.name
	}
	return s.pkgPath + "." + s.name
}

type typeRef struct {
	pkgPath string
	name    string
}

type slotKey struct {
	pkgPath string
	owner   string
	name    string
}

type declNode struct {
	pkgPath            string
	filePath           string
	isTest             bool
	kind               symKind
	name               string
	ownerType          string
	exported           bool
	recvUsedInBody     bool
	hasSideEffect      bool
	uses               map[symID]struct{}
	typeRefs           map[typeRef]struct{}
	qualifiedRefs      map[string]map[string]struct{}
	unresolvedSelRoots map[string]struct{}
	identRefs          map[string]struct{}
	astNode            ast.Node
	unit               *typedUnit
}

type typedUnit struct {
	id        int
	pkgPath   string // 所属目录的真实导入路径（外部 *_test 包也会归一化到目录包路径）
	tpkgPath  string // types.Package.Path()
	isTest    bool
	isExtTest bool
	relPaths  []string
	files     []*ast.File
	tpkg      *types.Package
	info      *types.Info
	aliases   map[string]map[string]string // relPath -> alias -> importPath
}

type ifaceEdge struct {
	dst         typeRef
	testOnlyPkg string
	srcType     types.Type
}

type slotEdge struct {
	dst         slotKey
	testOnlyPkg string
	srcType     types.Type
}

type anyBoxEdge struct {
	testOnlyPkg string
	srcType     types.Type
}

type assertedIface struct {
	iface       *types.Interface
	named       typeRef // 若断言目标是内部命名接口则非空
	slot        slotKey // 若为内联/外部接口则非空
	pkgPath     string
	testOnlyPkg string
	decl        *declNode
}

type slotMeta struct {
	key         slotKey
	pkgPath     string
	iface       *types.Interface
	decl        *declNode
	hasTypeArgs bool
}

type promotedTarget struct {
	subRef  typeRef
	subType types.Type
}

type pkgIndex struct {
	importPath       string
	relDir           string
	pkgName          string
	hasTests         bool
	goFiles          []string
	prodFiles        []string
	testFiles        []string
	prodImports      map[string]struct{}
	allImports       map[string]struct{}
	dotImports       map[string]struct{}
	prodDotImports   map[string]struct{}
	decls            []*declNode
	prodUnits        []*typedUnit
	testUnits        []*typedUnit
	primaryTpkg      *types.Package
	declaredTypes    map[string]struct{}
	declaredVars     map[string]struct{}
	declaredFuncs    map[string]struct{}
	declaredConsts   map[string]struct{}
	constTypes       map[string]string // constName -> same-pkg enum typeName
	queryGenSyms     map[string]struct{}
	queryGenFieldMap map[symID][]string // non-gen.go sym -> Query.<Field> names referencing it
	sideEffects      pkgSideEffects
	slots            []slotMeta
}

func (p *pkgIndex) hasTopLevelSym(name string) bool {
	if p == nil || name == "" {
		return false
	}
	if _, ok := p.declaredVars[name]; ok {
		return true
	}
	if _, ok := p.declaredTypes[name]; ok {
		return true
	}
	if _, ok := p.declaredFuncs[name]; ok {
		return true
	}
	_, ok := p.declaredConsts[name]
	return ok
}

type repoIndex struct {
	root              string
	modulePath        string
	fset              *token.FileSet
	packages          map[string]*pkgIndex
	dirToImport       map[string]string
	pkgNameByImport   map[string]string
	reverseImports    map[string][]string
	testIgnore        []string
	parsedFiles       map[string]*ast.File
	parsedByAbs       map[string]string // absPath -> relPath
	exporter          *exportLoader
	nextUnitID        int
	declsByUse        map[symID][]*declNode
	declsByTypeRef    map[typeRef][]*declNode
	methodsByOwner    map[typeRef][]*declNode
	fieldOwners       map[*types.Var]typeRef
	definedOrigins    map[typeRef]typeRef
	namedInterfaces   map[typeRef][]*types.Interface
	namedConcretes    map[typeRef][]types.Type
	methodSigs        map[symID][]*types.Signature
	promotedByMethod  map[symID][]promotedTarget
	unkeyedLits       map[typeRef]struct{}
	ifaceImplEdges    map[typeRef][]ifaceEdge
	ifaceToIfaceEdges map[typeRef][]ifaceEdge
	slotFromConcrete  map[typeRef][]slotEdge
	slotFromIface     map[typeRef][]slotEdge
	slotToSlot        map[slotKey][]slotEdge
	slotToIface       map[slotKey][]ifaceEdge
	slotMethodCalls   map[slotKey]map[string][]*declNode
	boxedToAny        map[typeRef][]anyBoxEdge
	assertedIfaces    []assertedIface
	pkgIfaceRefs      map[string]map[typeRef]struct{} // prod pkg -> internal named ifaces mentioned
	typeHoldersDirect map[typeRef]map[string]struct{} // concrete type -> prod pkgs mentioning it
	varSlotByObj      map[*types.Var]slotKey
	unresolvedSels    map[string][]*declNode // 编译报错时未能解析的 selector（用于捕获被删字段/方法调用点）
}

type parsedFileTask struct {
	relPath string
	absPath string
	relDir  string
	isTest  bool
}

type parsedFileResult struct {
	task    parsedFileTask
	astFile *ast.File
	err     error
}

type exportLoader struct {
	mu          sync.Mutex
	fset        *token.FileSet
	exportFiles map[string]string // pkgPath -> .a export file
	extCache    map[string]*types.Package
	stdImporter types.Importer
	sizes       types.Sizes
}

func newExportLoader(fset *token.FileSet) *exportLoader {
	return &exportLoader{
		fset:        fset,
		exportFiles: make(map[string]string),
		extCache:    make(map[string]*types.Package),
		stdImporter: importer.Default(),
		sizes:       types.SizesFor("gc", runtime.GOARCH),
	}
}

func (l *exportLoader) recordExportTree(pkgs []*packages.Package) {
	seen := make(map[*packages.Package]struct{})
	var visit func(p *packages.Package)
	visit = func(p *packages.Package) {
		if p == nil {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		if l.sizes == nil && p.TypesSizes != nil {
			l.sizes = p.TypesSizes
		}
		if p.ExportFile != "" && l.exportFiles[p.PkgPath] == "" {
			l.exportFiles[p.PkgPath] = p.ExportFile
		}
		for _, dep := range p.Imports {
			visit(dep)
		}
	}
	for _, p := range pkgs {
		visit(p)
	}
}

func (l *exportLoader) loadExternal(pkgPath string) (*types.Package, error) {
	if pkgPath == "unsafe" {
		return types.Unsafe, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if cached, ok := l.extCache[pkgPath]; ok && cached.Complete() {
		return cached, nil
	}
	if exportPath := l.exportFiles[pkgPath]; exportPath != "" {
		if tp := l.readExportArchive(exportPath, pkgPath); tp != nil {
			l.extCache[pkgPath] = tp
			return tp, nil
		}
	}
	if l.stdImporter != nil && isStdlibImportPath(pkgPath) {
		tp, err := l.stdImporter.Import(pkgPath)
		if err == nil {
			l.extCache[pkgPath] = tp
			return tp, nil
		}
	}
	return nil, fmt.Errorf("no export data for %s", pkgPath)
}

func (l *exportLoader) readExportArchive(exportPath, pkgPath string) *types.Package {
	f, err := os.Open(exportPath)
	if err != nil {
		return nil
	}
	var tp *types.Package
	//nolint:staticcheck // go list -export 在 Go 1.27 下产出归档 .a 文件，需经 NewReader 定位导出数据段。
	r, rerr := gcexportdata.NewReader(f)
	if rerr == nil {
		parsed, readErr := gcexportdata.Read(r, l.fset, l.extCache, pkgPath)
		if readErr == nil {
			tp = parsed
		}
	}
	closeErr := f.Close()
	if closeErr != nil && tp == nil {
		return nil
	}
	return tp
}

type importerFunc func(string) (*types.Package, error)

// Import 实现 types.Importer 接口以按导入路径加载类型包。
func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func newRepoIndex(absRoot, modulePath string, testIgnore []string) *repoIndex {
	fset := token.NewFileSet()
	return &repoIndex{
		root:              absRoot,
		modulePath:        modulePath,
		fset:              fset,
		packages:          make(map[string]*pkgIndex),
		dirToImport:       make(map[string]string),
		pkgNameByImport:   make(map[string]string),
		reverseImports:    make(map[string][]string),
		testIgnore:        testIgnore,
		parsedFiles:       make(map[string]*ast.File),
		parsedByAbs:       make(map[string]string),
		exporter:          newExportLoader(fset),
		declsByUse:        make(map[symID][]*declNode),
		declsByTypeRef:    make(map[typeRef][]*declNode),
		methodsByOwner:    make(map[typeRef][]*declNode),
		fieldOwners:       make(map[*types.Var]typeRef),
		definedOrigins:    make(map[typeRef]typeRef),
		namedInterfaces:   make(map[typeRef][]*types.Interface),
		namedConcretes:    make(map[typeRef][]types.Type),
		methodSigs:        make(map[symID][]*types.Signature),
		promotedByMethod:  make(map[symID][]promotedTarget),
		unkeyedLits:       make(map[typeRef]struct{}),
		ifaceImplEdges:    make(map[typeRef][]ifaceEdge),
		ifaceToIfaceEdges: make(map[typeRef][]ifaceEdge),
		slotFromConcrete:  make(map[typeRef][]slotEdge),
		slotFromIface:     make(map[typeRef][]slotEdge),
		slotToSlot:        make(map[slotKey][]slotEdge),
		slotToIface:       make(map[slotKey][]ifaceEdge),
		slotMethodCalls:   make(map[slotKey]map[string][]*declNode),
		boxedToAny:        make(map[typeRef][]anyBoxEdge),
		pkgIfaceRefs:      make(map[string]map[typeRef]struct{}),
		typeHoldersDirect: make(map[typeRef]map[string]struct{}),
		varSlotByObj:      make(map[*types.Var]slotKey),
		unresolvedSels:    make(map[string][]*declNode),
	}
}

func newPkgIndex(impPath, relDir string) *pkgIndex {
	return &pkgIndex{
		importPath:     impPath,
		relDir:         formatRelDir(relDir),
		prodImports:    make(map[string]struct{}),
		allImports:     make(map[string]struct{}),
		dotImports:     make(map[string]struct{}),
		prodDotImports: make(map[string]struct{}),
		declaredTypes:  make(map[string]struct{}),
		declaredVars:   make(map[string]struct{}),
		declaredFuncs:  make(map[string]struct{}),
		declaredConsts: make(map[string]struct{}),
		constTypes:     make(map[string]string),
		sideEffects:    newPkgSideEffects(),
	}
}

// buildLightRepoIndex 仅扫描目录与文件列表，供 modeLint / modeLintConventions / fallbackNonGit 快速返回。
func buildLightRepoIndex(root string) (*repoIndex, error) {
	absRoot, modulePath, testIgnore, tasks, err := discoverRepoTasks(root)
	if err != nil {
		return nil, err
	}
	idx := newRepoIndex(absRoot, modulePath, testIgnore)
	for _, task := range tasks {
		impPath := importPathForDir(modulePath, task.relDir)
		pkg := ensurePkg(idx, impPath, task.relDir)
		pkg.goFiles = append(pkg.goFiles, task.relPath)
		if task.isTest {
			pkg.hasTests = true
			pkg.testFiles = append(pkg.testFiles, task.relPath)
		} else {
			pkg.prodFiles = append(pkg.prodFiles, task.relPath)
		}
	}
	for _, pkg := range idx.packages {
		sort.Strings(pkg.goFiles)
		sort.Strings(pkg.prodFiles)
		sort.Strings(pkg.testFiles)
	}
	return idx, nil
}

// buildRepoIndex 使用 go/packages（仅元数据与 NeedExportFile）+ gcexportdata 读取外部导出数据，
// 对仓内全部包（含测试包与 build-tag 忽略变体）执行 go/types.Check 并构建精确符号与接口流图。
func buildRepoIndex(root string) (*repoIndex, error) {
	absRoot, modulePath, testIgnore, tasks, err := discoverRepoTasks(root)
	if err != nil {
		return nil, err
	}
	idx := newRepoIndex(absRoot, modulePath, testIgnore)
	timing.mark("discover files")
	parsed, err := parseFilesParallel(idx.fset, tasks)
	if err != nil {
		return nil, err
	}
	initPackagesFromParsed(idx, parsed)
	buildReverseImportGraph(idx)
	timing.mark("parse files")

	meta := loadPackageMetadata(idx)
	timing.mark("load package metadata")
	typeCheckAllInternalPackages(idx, meta)
	timing.mark("type-check packages")
	buildRepoSymbolGraph(idx)
	timing.mark("build symbol graph")
	return idx, nil
}

func discoverRepoTasks(root string) (string, string, []string, []parsedFileTask, error) {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", "", nil, nil, fmt.Errorf("resolve root: %w", err)
	}
	modulePath, err := readModulePath(absRoot)
	if err != nil {
		return "", "", nil, nil, err
	}
	testIgnore, err := readTestIgnore(absRoot)
	if err != nil {
		return "", "", nil, nil, err
	}
	tasks, err := walkGoFiles(absRoot)
	if err != nil {
		return "", "", nil, nil, err
	}
	return absRoot, modulePath, testIgnore, tasks, nil
}

func ensurePkg(idx *repoIndex, impPath, relDir string) *pkgIndex {
	pkg := idx.packages[impPath]
	if pkg == nil {
		pkg = newPkgIndex(impPath, relDir)
		idx.packages[impPath] = pkg
		idx.dirToImport[relDir] = impPath
	}
	return pkg
}

func initPackagesFromParsed(idx *repoIndex, parsed []parsedFileResult) {
	for _, item := range parsed {
		impPath := importPathForDir(idx.modulePath, item.task.relDir)
		pkg := ensurePkg(idx, impPath, item.task.relDir)
		idx.parsedFiles[item.task.relPath] = item.astFile
		idx.parsedByAbs[filepath.Clean(item.task.absPath)] = item.task.relPath
		pkg.goFiles = append(pkg.goFiles, item.task.relPath)
		if item.task.isTest {
			pkg.hasTests = true
			pkg.testFiles = append(pkg.testFiles, item.task.relPath)
		} else {
			pkg.prodFiles = append(pkg.prodFiles, item.task.relPath)
			if pkg.pkgName == "" && item.astFile.Name != nil {
				pkg.pkgName = item.astFile.Name.Name
				idx.pkgNameByImport[impPath] = pkg.pkgName
			}
			collectASTTopLevelNames(pkg, item.astFile)
		}
		collectASTFileImports(pkg, item.astFile, item.task.isTest)
	}
	for _, pkg := range idx.packages {
		sort.Strings(pkg.goFiles)
		sort.Strings(pkg.prodFiles)
		sort.Strings(pkg.testFiles)
	}
}

func collectASTFileImports(pkg *pkgIndex, file *ast.File, isTest bool) {
	for _, impSpec := range file.Imports {
		target, err := strconv.Unquote(impSpec.Path.Value)
		if err != nil {
			continue
		}
		pkg.allImports[target] = struct{}{}
		if !isTest {
			pkg.prodImports[target] = struct{}{}
		}
		if impSpec.Name != nil && impSpec.Name.Name == "." {
			pkg.dotImports[target] = struct{}{}
			if !isTest {
				pkg.prodDotImports[target] = struct{}{}
			}
		}
	}
}

func collectASTTopLevelNames(pkg *pkgIndex, file *ast.File) {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil && d.Name.Name != "init" && d.Name.Name != "_" {
				pkg.declaredFuncs[d.Name.Name] = struct{}{}
			}
		case *ast.GenDecl:
			collectGenDeclNames(pkg, d)
		}
	}
}

func collectGenDeclNames(pkg *pkgIndex, gen *ast.GenDecl) {
	//exhaustive:ignore
	switch gen.Tok {
	case token.TYPE:
		collectTypeSpecNames(gen.Specs, pkg.declaredTypes)
	case token.VAR:
		collectValueSpecNames(gen.Specs, pkg.declaredVars)
	case token.CONST:
		collectValueSpecNames(gen.Specs, pkg.declaredConsts)
	}
}

func collectTypeSpecNames(specs []ast.Spec, dst map[string]struct{}) {
	for _, spec := range specs {
		if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Name.Name != "_" {
			dst[ts.Name.Name] = struct{}{}
		}
	}
}

func collectValueSpecNames(specs []ast.Spec, dst map[string]struct{}) {
	for _, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, n := range vs.Names {
			if n != nil && n.Name != "_" {
				dst[n.Name] = struct{}{}
			}
		}
	}
}

func buildReverseImportGraph(idx *repoIndex) {
	revMap := make(map[string]map[string]struct{})
	for impPath, pkg := range idx.packages {
		for dep := range pkg.allImports {
			if dep == impPath {
				continue
			}
			_, exists := idx.packages[dep]
			if !exists && !idx.isInternalPath(dep) {
				continue
			}
			if revMap[dep] == nil {
				revMap[dep] = make(map[string]struct{})
			}
			revMap[dep][impPath] = struct{}{}
		}
	}
	for dep, importers := range revMap {
		idx.reverseImports[dep] = sortedKeys(importers)
	}
}

func (idx *repoIndex) isInternalPath(impPath string) bool {
	return impPath == idx.modulePath || strings.HasPrefix(impPath, idx.modulePath+"/")
}

type loadedPkgMeta struct {
	prodCompiled    map[string][]string // pkgPath -> relPaths
	prodIgnored     map[string][]string
	inTestCompiled  map[string][]string
	extTestCompiled map[string][]string
	extTestPath     map[string]string
	testIgnored     map[string][]string
}

func loadPackageMetadata(idx *repoIndex) *loadedPkgMeta {
	meta := &loadedPkgMeta{
		prodCompiled:    make(map[string][]string),
		prodIgnored:     make(map[string][]string),
		inTestCompiled:  make(map[string][]string),
		extTestCompiled: make(map[string][]string),
		extTestPath:     make(map[string]string),
		testIgnored:     make(map[string][]string),
	}
	patterns := idx.allRelDirs()
	if len(patterns) == 0 {
		return meta
	}
	cfg := &packages.Config{
		Dir: idx.root,
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedDeps |
			packages.NeedExportFile |
			packages.NeedTypesSizes,
		Tests: true,
	}
	loaded, err := packages.Load(cfg, patterns...)
	if err != nil {
		return meta
	}
	idx.exporter.recordExportTree(loaded)
	for _, p := range loaded {
		classifyLoadedPackage(idx, p, meta)
	}
	return meta
}

func classifyLoadedPackage(idx *repoIndex, p *packages.Package, meta *loadedPkgMeta) {
	if p == nil || strings.HasSuffix(p.ID, ".test") {
		return
	}
	compiled := absListToRel(idx, p.CompiledGoFiles)
	ignored := absListToRel(idx, p.IgnoredFiles)
	if strings.HasSuffix(p.ID, ".test]") {
		if strings.HasSuffix(p.PkgPath, "_test") {
			basePath := strings.TrimSuffix(p.PkgPath, "_test")
			if len(compiled) > 0 {
				meta.extTestCompiled[basePath] = compiled
				meta.extTestPath[basePath] = p.PkgPath
			}
			appendIgnoredFiles(basePath, ignored, meta)
			return
		}
		if len(compiled) > 0 {
			meta.inTestCompiled[p.PkgPath] = compiled
		}
		appendIgnoredFiles(p.PkgPath, ignored, meta)
		return
	}
	if _, ok := idx.packages[p.PkgPath]; !ok {
		return
	}
	if len(compiled) > 0 {
		meta.prodCompiled[p.PkgPath] = compiled
	}
	appendIgnoredFiles(p.PkgPath, ignored, meta)
}

func appendIgnoredFiles(pkgPath string, ignored []string, meta *loadedPkgMeta) {
	for _, rel := range ignored {
		if strings.HasSuffix(rel, "_test.go") {
			meta.testIgnored[pkgPath] = appendUniqueStr(meta.testIgnored[pkgPath], rel)
		} else {
			meta.prodIgnored[pkgPath] = appendUniqueStr(meta.prodIgnored[pkgPath], rel)
		}
	}
}

func absListToRel(idx *repoIndex, absList []string) []string {
	var out []string
	for _, abs := range absList {
		if rel, ok := idx.parsedByAbs[filepath.Clean(abs)]; ok {
			out = append(out, rel)
		}
	}
	return out
}

func appendUniqueStr(list []string, v string) []string {
	for _, item := range list {
		if item == v {
			return list
		}
	}
	return append(list, v)
}

func typeCheckAllInternalPackages(idx *repoIndex, meta *loadedPkgMeta) {
	order := topoSortInternalPackages(idx)
	prodTpkgs := make(map[string]*types.Package, len(order))

	// Pass 1: 按拓扑序对仓内生产包做主变体与 build-tag 变体类型检查。
	for _, pkgPath := range order {
		pkg := idx.packages[pkgPath]
		if pkg == nil || len(pkg.prodFiles) == 0 {
			continue
		}
		primaryRels := meta.prodCompiled[pkgPath]
		if len(primaryRels) == 0 {
			groups := groupFilesByBuildConstraint(idx, pkg.prodFiles)
			if len(groups) > 0 {
				primaryRels = groups[0]
				for _, extra := range groups[1:] {
					u := checkTypedUnit(idx, pkgPath, pkgPath, false, false, extra, prodTpkgs, nil)
					pkg.prodUnits = append(pkg.prodUnits, u)
				}
			}
		}
		if len(primaryRels) > 0 {
			u := checkTypedUnit(idx, pkgPath, pkgPath, false, false, primaryRels, prodTpkgs, nil)
			pkg.primaryTpkg = u.tpkg
			prodTpkgs[pkgPath] = u.tpkg
			pkg.prodUnits = append([]*typedUnit{u}, pkg.prodUnits...)
		}
		checkIgnoredProdVariants(idx, pkg, meta.prodIgnored[pkgPath], prodTpkgs)
		checkCrossPkgAltVariants(idx, pkg, primaryRels, prodTpkgs)
		if pkg.primaryTpkg == nil && len(pkg.prodUnits) > 0 {
			pkg.primaryTpkg = pkg.prodUnits[0].tpkg
			prodTpkgs[pkgPath] = pkg.primaryTpkg
		}
	}

	// Pass 2: 并行/顺序检查所有包的测试单元（包内 *_test.go、外部 *_test 包及被 build-tag 忽略的测试文件）。
	for _, pkgPath := range order {
		pkg := idx.packages[pkgPath]
		if pkg == nil || !pkg.hasTests {
			continue
		}
		checkPackageTestUnits(idx, pkg, meta, prodTpkgs)
	}
}

func checkIgnoredProdVariants(idx *repoIndex, pkg *pkgIndex, ignored []string, prodTpkgs map[string]*types.Package) {
	if len(ignored) == 0 {
		return
	}
	untagged := collectUntaggedFiles(idx, pkg.prodFiles)
	groups := groupFilesByBuildConstraint(idx, ignored)
	for _, grp := range groups {
		merged := mergeVariantWithUntagged(idx, grp, untagged)
		u := checkTypedUnit(idx, pkg.importPath, pkg.importPath, false, false, merged, prodTpkgs, nil)
		pkg.prodUnits = append(pkg.prodUnits, u)
	}
}

// checkCrossPkgAltVariants 在直接依赖包存在多个 build-tag 变体时，补充检查对应的替代依赖组合，
// 确保跨包接口嵌入（如 top -> mid_{linux,darwin} -> base）保留所有平台变体。
func checkCrossPkgAltVariants(idx *repoIndex, pkg *pkgIndex, primaryRels []string, prodTpkgs map[string]*types.Package) {
	if len(primaryRels) == 0 {
		return
	}
	const maxAltUnits = 4
	added := 0
	for _, depPath := range sortedKeys(pkg.prodImports) {
		depPkg := idx.packages[depPath]
		if depPkg == nil || len(depPkg.prodUnits) <= 1 {
			continue
		}
		for _, altUnit := range depPkg.prodUnits[1:] {
			if added >= maxAltUnits || altUnit.tpkg == nil {
				return
			}
			override := map[string]*types.Package{depPath: altUnit.tpkg}
			u := checkTypedUnit(idx, pkg.importPath, pkg.importPath, false, false, primaryRels, prodTpkgs, override)
			pkg.prodUnits = append(pkg.prodUnits, u)
			added++
		}
	}
}

func checkPackageTestUnits(idx *repoIndex, pkg *pkgIndex, meta *loadedPkgMeta, prodTpkgs map[string]*types.Package) {
	pkgPath := pkg.importPath
	inCompiled := meta.inTestCompiled[pkgPath]
	extCompiled := meta.extTestCompiled[pkgPath]
	if len(inCompiled) == 0 && len(extCompiled) == 0 {
		inCompiled, extCompiled = splitFallbackTestFiles(idx, pkg)
	}
	if len(inCompiled) > 0 {
		u := checkTypedUnit(idx, pkgPath, pkgPath, true, false, inCompiled, prodTpkgs, nil)
		pkg.testUnits = append(pkg.testUnits, u)
	}
	if len(extCompiled) > 0 {
		extPath := meta.extTestPath[pkgPath]
		if extPath == "" {
			extPath = pkgPath + "_test"
		}
		u := checkTypedUnit(idx, pkgPath, extPath, true, true, extCompiled, prodTpkgs, nil)
		pkg.testUnits = append(pkg.testUnits, u)
	}
	if len(meta.testIgnored[pkgPath]) == 0 {
		return
	}
	baseProd := meta.prodCompiled[pkgPath]
	for _, grp := range groupFilesByBuildConstraint(idx, meta.testIgnored[pkgPath]) {
		inGrp, extGrp := partitionByExtTest(idx, grp)
		if len(inGrp) > 0 {
			combined := append(append([]string(nil), baseProd...), inGrp...)
			pkg.testUnits = append(pkg.testUnits, checkTypedUnit(idx, pkgPath, pkgPath, true, false, combined, prodTpkgs, nil))
		}
		if len(extGrp) > 0 {
			pkg.testUnits = append(pkg.testUnits, checkTypedUnit(idx, pkgPath, pkgPath+"_test", true, true, extGrp, prodTpkgs, nil))
		}
	}
}

func splitFallbackTestFiles(idx *repoIndex, pkg *pkgIndex) ([]string, []string) {
	inTests, extTests := partitionByExtTest(idx, pkg.testFiles)
	var inCombined []string
	if len(inTests) > 0 {
		inCombined = append(append([]string(nil), pkg.prodFiles...), inTests...)
	}
	return inCombined, extTests
}

func partitionByExtTest(idx *repoIndex, testRels []string) ([]string, []string) {
	var inTests, extTests []string
	for _, rel := range testRels {
		af := idx.parsedFiles[rel]
		if af != nil && af.Name != nil && strings.HasSuffix(af.Name.Name, "_test") {
			extTests = append(extTests, rel)
		} else {
			inTests = append(inTests, rel)
		}
	}
	return inTests, extTests
}

func checkTypedUnit(
	idx *repoIndex,
	ownerPkgPath, tpkgPath string,
	isTest, isExtTest bool,
	relPaths []string,
	prodTpkgs map[string]*types.Package,
	override map[string]*types.Package,
) *typedUnit {
	files := make([]*ast.File, 0, len(relPaths))
	keptRels := make([]string, 0, len(relPaths))
	aliases := make(map[string]map[string]string, len(relPaths))
	for _, rel := range relPaths {
		af := idx.parsedFiles[rel]
		if af == nil {
			continue
		}
		files = append(files, af)
		keptRels = append(keptRels, rel)
		aliases[rel] = buildFileAliasMap(idx, af, nil)
	}
	return checkParsedFiles(idx, ownerPkgPath, tpkgPath, isTest, isExtTest, keptRels, files, aliases, prodTpkgs, override)
}

func checkParsedFiles(
	idx *repoIndex,
	ownerPkgPath, tpkgPath string,
	isTest, isExtTest bool,
	relPaths []string,
	files []*ast.File,
	aliases map[string]map[string]string,
	prodTpkgs map[string]*types.Package,
	override map[string]*types.Package,
) *typedUnit {
	idx.nextUnitID++
	info := &types.Info{
		Types:      make(map[ast.Expr]types.TypeAndValue),
		Instances:  make(map[*ast.Ident]types.Instance),
		Defs:       make(map[*ast.Ident]types.Object),
		Uses:       make(map[*ast.Ident]types.Object),
		Implicits:  make(map[ast.Node]types.Object),
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
	}
	tcfg := &types.Config{
		Sizes: idx.exporter.sizes,
		Error: func(error) {},
		Importer: importerFunc(func(impPath string) (*types.Package, error) {
			if override != nil {
				if tp, ok := override[impPath]; ok && tp != nil {
					return tp, nil
				}
			}
			if tp, ok := prodTpkgs[impPath]; ok && tp != nil {
				return tp, nil
			}
			return idx.exporter.loadExternal(impPath)
		}),
	}
	tpkg, checkErr := tcfg.Check(tpkgPath, idx.fset, files, info)
	if checkErr != nil && tpkg == nil {
		tpkg = nil
	}
	if tpkg == nil {
		name := ""
		if len(files) > 0 && files[0].Name != nil {
			name = files[0].Name.Name
		}
		tpkg = types.NewPackage(tpkgPath, name)
	}
	return &typedUnit{
		id:        idx.nextUnitID,
		pkgPath:   ownerPkgPath,
		tpkgPath:  tpkgPath,
		isTest:    isTest,
		isExtTest: isExtTest,
		relPaths:  relPaths,
		files:     files,
		tpkg:      tpkg,
		info:      info,
		aliases:   aliases,
	}
}

func topoSortInternalPackages(idx *repoIndex) []string {
	state := make(map[string]uint8, len(idx.packages)) // 1=visiting, 2=done
	order := make([]string, 0, len(idx.packages))
	keys := make([]string, 0, len(idx.packages))
	for k := range idx.packages {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var dfs func(p string)
	dfs = func(p string) {
		if state[p] != 0 {
			return
		}
		state[p] = 1
		pkg := idx.packages[p]
		if pkg != nil {
			for _, dep := range sortedKeys(pkg.prodImports) {
				if _, internal := idx.packages[dep]; internal {
					dfs(dep)
				}
			}
		}
		state[p] = 2
		order = append(order, p)
	}
	for _, k := range keys {
		dfs(k)
	}
	return order
}

func fileBuildTagKey(af *ast.File, relPath string) string {
	var tags []string
	if af != nil {
		for _, cg := range af.Comments {
			if cg.Pos() >= af.Package {
				break
			}
			for _, c := range cg.List {
				if constraint.IsGoBuild(c.Text) || constraint.IsPlusBuild(c.Text) {
					tags = append(tags, strings.TrimSpace(c.Text))
				}
			}
		}
	}
	if suffix := filenamePlatformTag(relPath); suffix != "" {
		tags = append(tags, "suffix:"+suffix)
	}
	sort.Strings(tags)
	return strings.Join(tags, "|")
}

func filenamePlatformTag(relPath string) string {
	base := strings.TrimSuffix(filepath.Base(relPath), ".go")
	base = strings.TrimSuffix(base, "_test")
	parts := strings.Split(base, "_")
	if len(parts) < 2 {
		return ""
	}
	last := parts[len(parts)-1]
	switch last {
	case "linux", "darwin", "windows", "freebsd", "openbsd", "netbsd", "unix", "plan9", "js", "wasip1", "android", "ios",
		"amd64", "arm64", "386", "arm", "ppc64", "ppc64le", "s390x", "riscv64", "wasm":
		return last
	default:
		return ""
	}
}

func collectUntaggedFiles(idx *repoIndex, rels []string) []string {
	var out []string
	for _, rel := range rels {
		if fileBuildTagKey(idx.parsedFiles[rel], rel) == "" {
			out = append(out, rel)
		}
	}
	return out
}

func groupFilesByBuildConstraint(idx *repoIndex, rels []string) [][]string {
	byKey := make(map[string][]string)
	var keys []string
	for _, rel := range rels {
		k := fileBuildTagKey(idx.parsedFiles[rel], rel)
		if _, exists := byKey[k]; !exists {
			keys = append(keys, k)
		}
		byKey[k] = append(byKey[k], rel)
	}
	sort.Strings(keys)
	out := make([][]string, 0, len(keys))
	for _, k := range keys {
		list := byKey[k]
		sort.Strings(list)
		out = append(out, list)
	}
	return out
}

func mergeVariantWithUntagged(idx *repoIndex, variantFiles, untagged []string) []string {
	declared := make(map[string]struct{})
	for _, rel := range variantFiles {
		recordFileTopDecls(idx.parsedFiles[rel], declared)
	}
	merged := append([]string(nil), variantFiles...)
	for _, rel := range untagged {
		if !fileConflictsWithDecls(idx.parsedFiles[rel], declared) {
			merged = append(merged, rel)
		}
	}
	sort.Strings(merged)
	return merged
}

func recordFileTopDecls(af *ast.File, out map[string]struct{}) {
	if af == nil {
		return
	}
	for _, decl := range af.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			recordFuncDeclTopName(d, out)
		case *ast.GenDecl:
			collectTypeSpecNames(d.Specs, out)
			collectValueSpecNames(d.Specs, out)
		}
	}
}

func recordFuncDeclTopName(d *ast.FuncDecl, out map[string]struct{}) {
	if d.Name == nil || d.Name.Name == "init" || d.Name.Name == "_" {
		return
	}
	if d.Recv != nil && len(d.Recv.List) > 0 {
		out[receiverBaseTypeName(d.Recv.List[0].Type)+"."+d.Name.Name] = struct{}{}
		return
	}
	out[d.Name.Name] = struct{}{}
}

func fileConflictsWithDecls(af *ast.File, existing map[string]struct{}) bool {
	if af == nil || len(existing) == 0 {
		return false
	}
	mine := make(map[string]struct{})
	recordFileTopDecls(af, mine)
	for k := range mine {
		if _, dup := existing[k]; dup {
			return true
		}
	}
	return false
}

func buildFileAliasMap(idx *repoIndex, file *ast.File, oldPkgNames map[string]string) map[string]string {
	aliases := make(map[string]string, len(file.Imports))
	for _, impSpec := range file.Imports {
		target, err := strconv.Unquote(impSpec.Path.Value)
		if err != nil {
			continue
		}
		if impSpec.Name != nil {
			if impSpec.Name.Name != "_" && impSpec.Name.Name != "." {
				aliases[impSpec.Name.Name] = target
			}
			continue
		}
		if oldName := oldPkgNames[target]; oldName != "" {
			aliases[oldName] = target
			continue
		}
		if alias := idx.defaultPackageAlias(target); alias != "" {
			aliases[alias] = target
		}
	}
	return aliases
}

func (idx *repoIndex) defaultPackageAlias(importPath string) string {
	if name, ok := idx.pkgNameByImport[importPath]; ok && name != "" {
		return name
	}
	base := filepath.Base(importPath)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	if strings.HasPrefix(base, "v") && len(base) > 1 {
		_, atoiErr := strconv.Atoi(base[1:])
		if atoiErr == nil {
			parent := filepath.Base(filepath.Dir(importPath))
			if parent != "" && parent != "." && parent != "/" {
				base = parent
			}
		}
	}
	if dot := strings.IndexByte(base, '.'); dot > 0 {
		base = base[:dot]
	}
	if dash := strings.LastIndexByte(base, '-'); dash >= 0 && dash+1 < len(base) {
		base = base[dash+1:]
	}
	return base
}

func (idx *repoIndex) isTestIgnored(importPath string) bool {
	for _, pattern := range idx.testIgnore {
		if strings.Contains(importPath, pattern) {
			return true
		}
	}
	return false
}

func (idx *repoIndex) allGoFiles() []string {
	var files []string
	for _, pkg := range idx.packages {
		files = append(files, pkg.goFiles...)
	}
	sort.Strings(files)
	return files
}

func (idx *repoIndex) allRelDirs() []string {
	dirs := make([]string, 0, len(idx.packages))
	for _, pkg := range idx.packages {
		dirs = append(dirs, pkg.relDir)
	}
	sort.Strings(dirs)
	return dirs
}

func walkGoFiles(absRoot string) ([]parsedFileTask, error) {
	var tasks []parsedFileTask
	err := filepath.WalkDir(absRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path != absRoot && shouldSkipDir(entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), ".go") {
			return nil
		}
		rel, relErr := filepath.Rel(absRoot, path)
		if relErr != nil {
			return fmt.Errorf("relative path for %s: %w", path, relErr)
		}
		rel = filepath.ToSlash(rel)
		tasks = append(tasks, parsedFileTask{
			relPath: rel,
			absPath: path,
			relDir:  relDirOfFile(rel),
			isTest:  strings.HasSuffix(rel, "_test.go"),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk repository: %w", err)
	}
	return tasks, nil
}

func parseFilesParallel(fset *token.FileSet, tasks []parsedFileTask) ([]parsedFileResult, error) {
	if len(tasks) == 0 {
		return nil, nil
	}
	workerCount := max(min(runtime.NumCPU(), len(tasks)), 1)
	jobs := make(chan int, len(tasks))
	results := make([]parsedFileResult, len(tasks))

	var wg sync.WaitGroup
	wg.Add(workerCount)
	for range workerCount {
		go func() {
			defer wg.Done()
			for i := range jobs {
				task := tasks[i]
				src, readErr := os.ReadFile(task.absPath)
				if readErr != nil {
					results[i] = parsedFileResult{task: task, err: fmt.Errorf("read %s: %w", task.relPath, readErr)}
					continue
				}
				parsed, parseErr := parser.ParseFile(fset, task.absPath, src, parser.ParseComments)
				if parseErr != nil {
					results[i] = parsedFileResult{task: task, err: fmt.Errorf("parse %s: %w", task.relPath, parseErr)}
					continue
				}
				results[i] = parsedFileResult{task: task, astFile: parsed}
			}
		}()
	}
	for i := range tasks {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	for _, res := range results {
		if res.err != nil {
			return nil, res.err
		}
	}
	return results, nil
}

func readModulePath(absRoot string) (string, error) {
	content, err := os.ReadFile(filepath.Join(absRoot, "go.mod"))
	if err != nil {
		return "", fmt.Errorf("read go.mod: %w", err)
	}
	scanner := bufio.NewScanner(strings.NewReader(string(content)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if mod, ok := strings.CutPrefix(line, "module "); ok {
			return strings.TrimSpace(mod), nil
		}
	}
	return "", errors.New("module directive not found in go.mod")
}

func readTestIgnore(absRoot string) ([]string, error) {
	content, err := os.ReadFile(filepath.Join(absRoot, ".testignore"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read .testignore: %w", err)
	}
	var patterns []string
	scanner := bufio.NewScanner(strings.NewReader(string(content)))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		patterns = append(patterns, line)
	}
	return patterns, nil
}

func shouldSkipDir(name string) bool {
	switch name {
	case ".git", ".cache", ".claude", ".codegraph", ".idea", ".local", "bin", "node_modules", "output", "vendor", "temp", "weights", "testdata":
		return true
	default:
		return false
	}
}

func relDirOfFile(relPath string) string {
	dir := filepath.ToSlash(filepath.Dir(relPath))
	if dir == "" {
		return "."
	}
	return dir
}

func formatRelDir(relDir string) string {
	if relDir == "." || relDir == "" {
		return "."
	}
	return "./" + strings.TrimPrefix(relDir, "./")
}

func importPathForDir(modulePath, relDir string) string {
	if relDir == "." || relDir == "" {
		return modulePath
	}
	return modulePath + "/" + strings.TrimPrefix(relDir, "./")
}

func joinRoot(root, rel string) string {
	return filepath.Join(root, filepath.FromSlash(rel))
}

func isStdlibImportPath(impPath string) bool {
	if impPath == "" {
		return false
	}
	first, _, _ := strings.Cut(impPath, "/")
	return !strings.Contains(first, ".")
}

func receiverBaseTypeName(expr ast.Expr) string {
	switch value := expr.(type) {
	case *ast.ParenExpr:
		return receiverBaseTypeName(value.X)
	case *ast.Ident:
		return value.Name
	case *ast.StarExpr:
		return receiverBaseTypeName(value.X)
	case *ast.IndexExpr:
		return receiverBaseTypeName(value.X)
	case *ast.IndexListExpr:
		return receiverBaseTypeName(value.X)
	default:
		return ""
	}
}

func isGeneratedQueryPkgPath(pkgPath string) bool {
	return strings.HasSuffix(pkgPath, "/internal/dao/query")
}

func isQueryGenFile(pkgPath, relPath string) bool {
	return isGeneratedQueryPkgPath(pkgPath) && strings.HasSuffix(relPath, "/gen.go")
}
