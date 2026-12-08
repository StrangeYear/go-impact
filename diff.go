package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"sort"
	"strconv"
	"strings"
)

type pkgDelta struct {
	directTestOnly    bool
	directProdChanged bool
	allExportsChanged bool
	initChanged       bool
	changedSyms       map[symID]struct{}
	deletedSyms       map[symID]struct{}
	enumChangedTypes  map[symID]struct{}
	layoutChanged     map[typeRef]struct{}
	funcToTypes       map[string]struct{}
}

type enumTarget struct {
	pkgPath  string
	typeName string
}

type diffAnalysis struct {
	deltas          map[string]*pkgDelta
	changedEnums    map[enumTarget]map[string]struct{}
	addedEnumConsts map[string]struct{}
	directLint      map[string]struct{}
}

func newDiffAnalysis() *diffAnalysis {
	return &diffAnalysis{
		deltas:          make(map[string]*pkgDelta),
		changedEnums:    make(map[enumTarget]map[string]struct{}),
		addedEnumConsts: make(map[string]struct{}),
		directLint:      make(map[string]struct{}),
	}
}

func (a *diffAnalysis) delta(pkgPath string) *pkgDelta {
	d := a.deltas[pkgPath]
	if d == nil {
		d = &pkgDelta{
			changedSyms:      make(map[symID]struct{}),
			deletedSyms:      make(map[symID]struct{}),
			enumChangedTypes: make(map[symID]struct{}),
			layoutChanged:    make(map[typeRef]struct{}),
			funcToTypes:      make(map[string]struct{}),
		}
		a.deltas[pkgPath] = d
	}
	return d
}

func (a *diffAnalysis) addEnumConst(target enumTarget, name string, members map[string]struct{}) {
	a.addedEnumConsts[name] = struct{}{}
	known := a.changedEnums[target]
	if known == nil {
		known = make(map[string]struct{}, len(members))
		a.changedEnums[target] = known
	}
	for m := range members {
		known[m] = struct{}{}
	}
}

type basePkgInfo struct {
	units         []*typedUnit
	pkgName       string
	sideEffects   pkgSideEffects
	constTypes    map[string]string
	declaredTypes map[string]struct{}
	declaredFuncs map[string]struct{}
	methodHeaders map[taggedMethodKey]string
	declUses      map[string]map[string]map[symID]struct{} // rel -> declKey -> uses
	parsedBase    map[string]*ast.File
}

type taggedNameKey struct {
	name string
	tag  string
}

type taggedMethodKey struct {
	owner string
	name  string
	tag   string
}

func analyzeDiff(root, base string, idx *repoIndex, changedFiles []string) (*diffAnalysis, error) {
	analysis := newDiffAnalysis()

	var baseCandidates []string
	for _, rel := range changedFiles {
		if strings.HasSuffix(rel, ".go") || rel == "go.mod" {
			baseCandidates = append(baseCandidates, rel)
		}
	}
	baseContents, err := loadBaseFiles(root, base, baseCandidates)
	if err != nil {
		return nil, err
	}

	changedProdByPkg := make(map[string][]string)
	for _, rel := range changedFiles {
		if !strings.HasSuffix(rel, ".go") {
			handleNonGoChange(root, idx, analysis, rel, baseContents[rel])
			continue
		}
		pkgPath, ok := idx.dirToImport[relDirOfFile(rel)]
		if !ok {
			handleDeletedPackageFile(idx, analysis, rel, baseContents[rel])
			continue
		}
		analysis.directLint[pkgPath] = struct{}{}
		newBytes, readErr := readFileOrNil(joinRoot(root, rel))
		if readErr != nil {
			return nil, fmt.Errorf("read changed file %s: %w", rel, readErr)
		}
		if strings.HasSuffix(rel, "_test.go") {
			changed, diffErr := hasAnyASTChange(baseContents[rel], newBytes)
			if diffErr != nil {
				return nil, fmt.Errorf("diff test file %s: %w", rel, diffErr)
			}
			if changed {
				analysis.delta(pkgPath).directTestOnly = true
			}
			continue
		}
		if handleSpecialFile(idx, analysis, rel, pkgPath, baseContents[rel], newBytes) {
			continue
		}
		changedProdByPkg[pkgPath] = append(changedProdByPkg[pkgPath], rel)
	}

	if len(changedProdByPkg) == 0 {
		return analysis, nil
	}

	baseInfos, baseProdTpkgs, oldPkgNames, err := buildBasePkgInfos(idx, changedProdByPkg, baseContents)
	if err != nil {
		return nil, err
	}

	for _, pkgPath := range sortedMapKeys(changedProdByPkg) {
		rels := changedProdByPkg[pkgPath]
		sort.Strings(rels)
		diffErr := diffChangedProdPackage(root, idx, analysis, pkgPath, rels, baseContents, baseInfos[pkgPath], oldPkgNames)
		if diffErr != nil {
			return nil, diffErr
		}
	}

	// 跨包 func -> type 转换时，复查未改动直接生产导入方的基准副作用（覆盖经由本地 helper 间接调用的场景）。
	recheckImportersForFuncToType(idx, analysis, changedProdByPkg, baseProdTpkgs)
	return analysis, nil
}

func readFileOrNil(absPath string) ([]byte, error) {
	data, err := os.ReadFile(absPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", absPath, err)
	}
	return data, nil
}

func buildBasePkgInfos(
	idx *repoIndex,
	changedProdByPkg map[string][]string,
	baseContents map[string][]byte,
) (map[string]*basePkgInfo, map[string]*types.Package, map[string]string, error) {
	baseProdTpkgs := make(map[string]*types.Package, len(idx.packages))
	for p, pkg := range idx.packages {
		if pkg.primaryTpkg != nil {
			baseProdTpkgs[p] = pkg.primaryTpkg
		}
	}

	parsedBaseByPkg := make(map[string]map[string]*ast.File, len(changedProdByPkg))
	oldPkgNames := make(map[string]string)
	for pkgPath, rels := range changedProdByPkg {
		pm := make(map[string]*ast.File, len(rels))
		for _, rel := range rels {
			src := baseContents[rel]
			if len(src) == 0 {
				continue
			}
			af, err := parser.ParseFile(idx.fset, joinRoot(idx.root, rel), src, parser.ParseComments)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("parse base %s: %w", rel, err)
			}
			pm[rel] = af
			if af.Name != nil && oldPkgNames[pkgPath] == "" {
				oldPkgNames[pkgPath] = af.Name.Name
			}
		}
		parsedBaseByPkg[pkgPath] = pm
	}

	order := topoSortInternalPackages(idx)
	infos := make(map[string]*basePkgInfo, len(changedProdByPkg))
	for _, pkgPath := range order {
		rels, changed := changedProdByPkg[pkgPath]
		if !changed {
			continue
		}
		pkg := idx.packages[pkgPath]
		info := checkBasePackage(idx, pkg, rels, parsedBaseByPkg[pkgPath], baseProdTpkgs, oldPkgNames)
		infos[pkgPath] = info
		if len(info.units) > 0 && info.units[0].tpkg != nil {
			baseProdTpkgs[pkgPath] = info.units[0].tpkg
		}
	}
	return infos, baseProdTpkgs, oldPkgNames, nil
}

func checkBasePackage(
	idx *repoIndex,
	pkg *pkgIndex,
	changedRels []string,
	parsedBase map[string]*ast.File,
	baseProdTpkgs map[string]*types.Package,
	oldPkgNames map[string]string,
) *basePkgInfo {
	changedSet := make(map[string]struct{}, len(changedRels))
	for _, r := range changedRels {
		changedSet[r] = struct{}{}
	}
	baseFilesMap := make(map[string]*ast.File)
	var allBaseRels []string
	if pkg != nil {
		for _, rel := range pkg.prodFiles {
			if _, isChanged := changedSet[rel]; isChanged {
				continue
			}
			if af := idx.parsedFiles[rel]; af != nil {
				baseFilesMap[rel] = af
				allBaseRels = append(allBaseRels, rel)
			}
		}
	}
	for rel, af := range parsedBase {
		baseFilesMap[rel] = af
		allBaseRels = append(allBaseRels, rel)
	}
	sort.Strings(allBaseRels)

	info := &basePkgInfo{
		sideEffects:   newPkgSideEffects(),
		constTypes:    make(map[string]string),
		declaredTypes: make(map[string]struct{}),
		declaredFuncs: make(map[string]struct{}),
		methodHeaders: make(map[taggedMethodKey]string),
		declUses:      make(map[string]map[string]map[symID]struct{}),
		parsedBase:    parsedBase,
	}
	if len(allBaseRels) == 0 {
		return info
	}
	for _, rel := range allBaseRels {
		af := baseFilesMap[rel]
		if info.pkgName == "" && af.Name != nil {
			info.pkgName = af.Name.Name
		}
		collectFileDeclaredNames(af, info.declaredTypes, info.declaredFuncs)
	}

	groups := groupFilesMapByBuildTag(baseFilesMap, allBaseRels)
	var untagged []string
	for _, rel := range allBaseRels {
		if fileBuildTagKey(baseFilesMap[rel], rel) == "" {
			untagged = append(untagged, rel)
		}
	}
	for _, grp := range groups {
		merged := mergeVariantMapWithUntagged(baseFilesMap, grp, untagged)
		files := make([]*ast.File, 0, len(merged))
		aliases := make(map[string]map[string]string, len(merged))
		for _, rel := range merged {
			af := baseFilesMap[rel]
			files = append(files, af)
			aliases[rel] = buildFileAliasMap(idx, af, oldPkgNames)
		}
		u := checkParsedFiles(idx, pkg.importPath, pkg.importPath, false, false, merged, files, aliases, baseProdTpkgs, nil)
		info.units = append(info.units, u)
		extractUnitConstTypes(u, pkg.importPath, info.constTypes)
		extractUnitMethodHeaders(u, info.methodHeaders)
		for _, rel := range changedRels {
			if af := parsedBase[rel]; af != nil {
				extractFileDeclUses(idx, u, rel, af, info.declUses)
			}
		}
	}
	info.sideEffects = analyzePkgSideEffects(idx.fset, info.units)
	return info
}

func collectFileDeclaredNames(af *ast.File, typesOut, funcsOut map[string]struct{}) {
	if af == nil {
		return
	}
	for _, decl := range af.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name != nil && d.Name.Name != "_" && d.Name.Name != "init" {
				funcsOut[d.Name.Name] = struct{}{}
			}
		case *ast.GenDecl:
			if d.Tok != token.TYPE {
				continue
			}
			for _, spec := range d.Specs {
				if ts, ok := spec.(*ast.TypeSpec); ok && ts.Name != nil && ts.Name.Name != "_" {
					typesOut[ts.Name.Name] = struct{}{}
				}
			}
		}
	}
}

func groupFilesMapByBuildTag(filesMap map[string]*ast.File, rels []string) [][]string {
	byKey := make(map[string][]string)
	var keys []string
	for _, rel := range rels {
		k := fileBuildTagKey(filesMap[rel], rel)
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

func mergeVariantMapWithUntagged(filesMap map[string]*ast.File, variantFiles, untagged []string) []string {
	declared := make(map[string]struct{})
	for _, rel := range variantFiles {
		recordFileTopDecls(filesMap[rel], declared)
	}
	seen := make(map[string]struct{}, len(variantFiles)+len(untagged))
	merged := make([]string, 0, len(variantFiles)+len(untagged))
	for _, rel := range variantFiles {
		seen[rel] = struct{}{}
		merged = append(merged, rel)
	}
	for _, rel := range untagged {
		if _, dup := seen[rel]; dup {
			continue
		}
		if !fileConflictsWithDecls(filesMap[rel], declared) {
			merged = append(merged, rel)
		}
	}
	sort.Strings(merged)
	return merged
}

func extractUnitConstTypes(u *typedUnit, pkgPath string, out map[string]string) {
	if u == nil || u.info == nil {
		return
	}
	for _, obj := range u.info.Defs {
		c, ok := obj.(*types.Const)
		if !ok || c.Name() == "_" {
			continue
		}
		if enumName := samePkgNamedTypeName(c.Type(), pkgPath); enumName != "" {
			out[c.Name()] = enumName
		}
	}
}

func extractUnitMethodHeaders(u *typedUnit, out map[taggedMethodKey]string) {
	if u == nil || u.info == nil {
		return
	}
	for i, file := range u.files {
		tag := fileBuildTagKey(file, u.relPaths[i])
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) == 0 || fn.Name == nil {
				continue
			}
			fnObj, ok := u.info.Defs[fn.Name].(*types.Func)
			if !ok {
				continue
			}
			sig, ok := fnObj.Type().(*types.Signature)
			if !ok || sig.Recv() == nil {
				continue
			}
			hdr := canonicalMethodHeaderFromSig(isPtrType(sig.Recv().Type()), fn.Name.Name, sig)
			if strings.Contains(hdr, "invalid type") {
				continue
			}
			key := taggedMethodKey{
				owner: receiverBaseTypeName(fn.Recv.List[0].Type),
				name:  fn.Name.Name,
				tag:   tag,
			}
			out[key] = hdr
		}
	}
}

func isPtrType(t types.Type) bool {
	_, ok := types.Unalias(t).(*types.Pointer)
	return ok
}

func extractFileDeclUses(idx *repoIndex, u *typedUnit, rel string, af *ast.File, out map[string]map[string]map[symID]struct{}) {
	if u == nil || u.info == nil || af == nil {
		return
	}
	byDecl := out[rel]
	if byDecl == nil {
		byDecl = make(map[string]map[symID]struct{})
		out[rel] = byDecl
	}
	for _, decl := range af.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name != nil {
				byDecl[funcDeclMapKey(d)] = collectNodeTypedUses(idx, u, d)
			}
		case *ast.GenDecl:
			extractGenDeclUses(idx, u, d, byDecl)
		}
	}
}

func extractGenDeclUses(idx *repoIndex, u *typedUnit, d *ast.GenDecl, byDecl map[string]map[symID]struct{}) {
	for _, spec := range d.Specs {
		switch s := spec.(type) {
		case *ast.TypeSpec:
			if s.Name != nil {
				byDecl["type:"+s.Name.Name] = collectNodeTypedUses(idx, u, s)
			}
		case *ast.ValueSpec:
			extractValueSpecUses(idx, u, d.Tok.String(), s, byDecl)
		}
	}
}

func extractValueSpecUses(idx *repoIndex, u *typedUnit, tok string, s *ast.ValueSpec, byDecl map[string]map[symID]struct{}) {
	for i, n := range s.Names {
		if n == nil || n.Name == "_" {
			continue
		}
		uses := collectNodeTypedUses(idx, u, s.Type)
		if ve := valueExprForSpec(s, i); ve != nil {
			for sym := range collectNodeTypedUses(idx, u, ve) {
				uses[sym] = struct{}{}
			}
		}
		byDecl[tok+":"+n.Name] = uses
	}
}

func funcDeclMapKey(fn *ast.FuncDecl) string {
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		return "meth:" + receiverBaseTypeName(fn.Recv.List[0].Type) + "." + fn.Name.Name
	}
	return "func:" + fn.Name.Name
}

func collectNodeTypedUses(idx *repoIndex, u *typedUnit, node ast.Node) map[symID]struct{} {
	uses := make(map[symID]struct{})
	if node == nil {
		return uses
	}
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := u.info.Uses[id]
		if obj == nil {
			return true
		}
		switch o := obj.(type) {
		case *types.TypeName:
			if o.Pkg() != nil {
				uses[symID{pkgPath: o.Pkg().Path(), name: o.Name(), kind: symType}] = struct{}{}
			}
		case *types.Func:
			if sym, ok := symIDOfFunc(idx, o); ok {
				uses[sym] = struct{}{}
			}
		case *types.Var:
			if isPkgGlobalVar(o) {
				uses[symID{pkgPath: o.Pkg().Path(), name: o.Name(), kind: symVar}] = struct{}{}
			}
		case *types.Const:
			if o.Pkg() != nil {
				uses[symID{pkgPath: o.Pkg().Path(), name: o.Name(), kind: symConst}] = struct{}{}
			}
		}
		return true
	})
	return uses
}

type pkgSnapshot struct {
	initBodies []string
	blankVars  []string
	funcs      map[taggedNameKey]string
	methods    map[taggedMethodKey]methodSnapshot
	types      map[taggedNameKey]typeSnapshot
	vars       map[taggedNameKey]string
	consts     map[taggedNameKey]constSnapshot
}

type methodSnapshot struct {
	normalized string
	header     string
}

type typeSnapshot struct {
	normalized string
	assign     bool
	typeParams string
	isStruct   bool
	fields     map[string]fieldSnapshot
	fieldOrder []string
	isIface    bool
	ifaceMeths map[string]string
}

type fieldSnapshot struct {
	normalized    string
	hasTag        bool
	nonComparable bool
}

type constSnapshot struct {
	normalized string
	typeName   string
}

type fileImportsSnap struct {
	blankImports     map[string]struct{}
	dotImports       map[string]struct{}
	aliasImports     map[string]string
	unaliasedImports map[string]struct{}
}

func newPkgSnapshot() *pkgSnapshot {
	return &pkgSnapshot{
		funcs:   make(map[taggedNameKey]string),
		methods: make(map[taggedMethodKey]methodSnapshot),
		types:   make(map[taggedNameKey]typeSnapshot),
		vars:    make(map[taggedNameKey]string),
		consts:  make(map[taggedNameKey]constSnapshot),
	}
}

func diffChangedProdPackage(
	root string,
	idx *repoIndex,
	analysis *diffAnalysis,
	pkgPath string,
	rels []string,
	baseContents map[string][]byte,
	baseInfo *basePkgInfo,
	oldPkgNames map[string]string,
) error {
	pkg := idx.packages[pkgPath]
	if pkg == nil {
		return nil
	}
	d := analysis.delta(pkgPath)
	oldSnap, newSnap, importChanged, deletedAny, err := collectChangedPkgSnapshots(root, idx, pkg, rels, baseContents, baseInfo, oldPkgNames, d)
	if err != nil {
		return err
	}
	anyChange := importChanged
	if baseInfo.pkgName != "" && pkg.pkgName != "" && baseInfo.pkgName != pkg.pkgName {
		d.allExportsChanged = true
		anyChange = true
	}

	sort.Strings(oldSnap.initBodies)
	sort.Strings(newSnap.initBodies)
	if strings.Join(oldSnap.initBodies, "\n") != strings.Join(newSnap.initBodies, "\n") {
		d.initChanged = true
		anyChange = true
	}
	sort.Strings(oldSnap.blankVars)
	sort.Strings(newSnap.blankVars)
	if strings.Join(oldSnap.blankVars, "\n") != strings.Join(newSnap.blankVars, "\n") {
		anyChange = true
	}

	anyChange = diffPkgFuncs(pkgPath, d, oldSnap.funcs, newSnap.funcs) || anyChange
	anyChange = diffPkgMethods(pkgPath, pkg, d, baseInfo.declaredTypes, oldSnap.methods, newSnap.methods) || anyChange
	anyChange = diffPkgTypes(idx, pkgPath, d, oldSnap.types, newSnap.types) || anyChange
	anyChange = diffPkgVars(pkgPath, d, oldSnap.vars, newSnap.vars, baseInfo.sideEffects, pkg.sideEffects) || anyChange
	anyChange = diffPkgConsts(analysis, pkgPath, pkg, d, oldSnap.consts, newSnap.consts) || anyChange
	anyChange = diffPkgSideEffects(pkgPath, d, baseInfo.sideEffects, pkg.sideEffects) || anyChange
	recordCrossFilePromotedConsts(analysis, pkgPath, pkg, baseInfo.constTypes, d)
	recordPkgFuncToTypes(pkgPath, pkg, baseInfo.declaredFuncs, d)

	if anyChange {
		d.directProdChanged = true
	}
	if deletedAny && len(pkg.prodFiles) == 0 {
		markDeletedLastProdFiles(idx, analysis, rels, baseContents, d)
	}
	return nil
}

func collectChangedPkgSnapshots(
	root string,
	idx *repoIndex,
	pkg *pkgIndex,
	rels []string,
	baseContents map[string][]byte,
	baseInfo *basePkgInfo,
	oldPkgNames map[string]string,
	d *pkgDelta,
) (oldSnap, newSnap *pkgSnapshot, importChanged, deletedAny bool, err error) {
	oldSnap = newPkgSnapshot()
	newSnap = newPkgSnapshot()
	headMethodHeaders := make(map[taggedMethodKey]string)
	for _, u := range pkg.prodUnits {
		extractUnitMethodHeaders(u, headMethodHeaders)
	}
	headFieldNonComp := collectUnitStructFieldNonComparable(pkg.prodUnits)
	baseFieldNonComp := collectUnitStructFieldNonComparable(baseInfo.units)
	for _, rel := range rels {
		oldBytes := baseContents[rel]
		newBytes, readErr := readFileOrNil(joinRoot(root, rel))
		if readErr != nil {
			return nil, nil, false, false, fmt.Errorf("read %s: %w", rel, readErr)
		}
		if len(newBytes) == 0 && len(oldBytes) > 0 {
			deletedAny = true
		}
		oldImps, snapErr := addFileToSnapshot(idx, rel, oldBytes, oldPkgNames, baseInfo.constTypes, baseInfo.methodHeaders, baseFieldNonComp, oldSnap)
		if snapErr != nil {
			return nil, nil, false, false, fmt.Errorf("snapshot base %s: %w", rel, snapErr)
		}
		newImps, snapErr := addFileToSnapshot(idx, rel, newBytes, nil, pkg.constTypes, headMethodHeaders, headFieldNonComp, newSnap)
		if snapErr != nil {
			return nil, nil, false, false, fmt.Errorf("snapshot head %s: %w", rel, snapErr)
		}
		if diffFileImports(idx, pkg, rel, oldPkgNames, oldImps, newImps, baseInfo, d) {
			importChanged = true
		}
	}
	return oldSnap, newSnap, importChanged, deletedAny, nil
}

func markDeletedLastProdFiles(idx *repoIndex, analysis *diffAnalysis, rels []string, baseContents map[string][]byte, d *pkgDelta) {
	d.directProdChanged = true
	d.allExportsChanged = true
	for _, rel := range rels {
		if len(baseContents[rel]) > 0 {
			handleDeletedPackageFile(idx, analysis, rel, baseContents[rel])
		}
	}
}

func collectUnitStructFieldNonComparable(units []*typedUnit) map[string]bool {
	out := make(map[string]bool)
	for _, u := range units {
		if u == nil || u.info == nil {
			continue
		}
		for _, obj := range u.info.Defs {
			tn, ok := obj.(*types.TypeName)
			if !ok {
				continue
			}
			st, ok := types.Unalias(tn.Type()).Underlying().(*types.Struct)
			if !ok {
				continue
			}
			for i := range st.NumFields() {
				f := st.Field(i)
				if f == nil || f.Type() == nil {
					continue
				}
				if strings.Contains(f.Type().String(), "invalid type") {
					continue
				}
				out[tn.Name()+"."+f.Name()] = !types.Comparable(f.Type())
			}
		}
	}
	return out
}

func addFileToSnapshot(
	idx *repoIndex,
	rel string,
	src []byte,
	oldPkgNames map[string]string,
	constTypes map[string]string,
	methodHeaders map[taggedMethodKey]string,
	fieldNonComp map[string]bool,
	out *pkgSnapshot,
) (*fileImportsSnap, error) {
	imps := &fileImportsSnap{
		blankImports:     make(map[string]struct{}),
		dotImports:       make(map[string]struct{}),
		aliasImports:     make(map[string]string),
		unaliasedImports: make(map[string]struct{}),
	}
	if len(src) == 0 {
		return imps, nil
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, parser.ParseComments)
	if err != nil {
		return nil, fmt.Errorf("parse file: %w", err)
	}
	tag := fileBuildTagKey(file, rel)
	// 去掉注释再格式化，保证纯注释改动不产生 AST diff。
	file.Comments = nil
	file.Doc = nil
	stripDeclDocs(file)

	snapshotImports(idx, file.Imports, oldPkgNames, imps)
	for _, decl := range file.Decls {
		switch typed := decl.(type) {
		case *ast.FuncDecl:
			norm := formatNode(fset, typed)
			if typed.Recv != nil && len(typed.Recv.List) > 0 {
				owner := receiverBaseTypeName(typed.Recv.List[0].Type)
				mk := taggedMethodKey{owner: owner, name: typed.Name.Name, tag: tag}
				hdr := methodHeaders[mk]
				if hdr == "" {
					hdr = formatMethodHeader(fset, typed)
				}
				out.methods[mk] = methodSnapshot{normalized: norm, header: hdr}
			} else if typed.Name.Name == "init" {
				// 保留文件名：init() 跨文件移动会改变 Go 包初始化顺序。
				out.initBodies = append(out.initBodies, rel+":"+norm)
			} else {
				out.funcs[taggedNameKey{name: typed.Name.Name, tag: tag}] = norm
			}
		case *ast.GenDecl:
			snapshotGenDeclToPkg(fset, typed, tag, constTypes, fieldNonComp, out)
		}
	}
	return imps, nil
}

func stripDeclDocs(file *ast.File) {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			d.Doc = nil
		case *ast.GenDecl:
			d.Doc = nil
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					s.Doc = nil
					s.Comment = nil
					stripFieldComments(s.Type)
				case *ast.ValueSpec:
					s.Doc = nil
					s.Comment = nil
				case *ast.ImportSpec:
					s.Doc = nil
					s.Comment = nil
				}
			}
		}
	}
}

func stripFieldComments(expr ast.Expr) {
	switch t := expr.(type) {
	case *ast.StructType:
		if t.Fields != nil {
			for _, f := range t.Fields.List {
				f.Doc = nil
				f.Comment = nil
			}
		}
	case *ast.InterfaceType:
		if t.Methods != nil {
			for _, f := range t.Methods.List {
				f.Doc = nil
				f.Comment = nil
			}
		}
	}
}

func snapshotImports(idx *repoIndex, imports []*ast.ImportSpec, oldPkgNames map[string]string, out *fileImportsSnap) {
	for _, impSpec := range imports {
		target, err := strconv.Unquote(impSpec.Path.Value)
		if err != nil {
			continue
		}
		if impSpec.Name != nil {
			switch impSpec.Name.Name {
			case "_":
				out.blankImports[target] = struct{}{}
			case ".":
				out.dotImports[target] = struct{}{}
			default:
				out.aliasImports[impSpec.Name.Name] = target
			}
			continue
		}
		out.unaliasedImports[target] = struct{}{}
		if oldName := oldPkgNames[target]; oldName != "" {
			out.aliasImports[oldName] = target
			continue
		}
		if alias := idx.defaultPackageAlias(target); alias != "" {
			out.aliasImports[alias] = target
		}
	}
}

func snapshotGenDeclToPkg(
	fset *token.FileSet,
	gen *ast.GenDecl,
	tag string,
	constTypes map[string]string,
	fieldNonComp map[string]bool,
	out *pkgSnapshot,
) {
	//exhaustive:ignore
	switch gen.Tok {
	case token.TYPE:
		snapshotTypeSpecsToPkg(fset, gen.Specs, tag, fieldNonComp, out)
	case token.VAR:
		snapshotVarSpecsToPkg(fset, gen.Specs, tag, out)
	case token.CONST:
		snapshotConstSpecsToPkg(fset, gen.Specs, tag, constTypes, out)
	}
}

func snapshotTypeSpecsToPkg(fset *token.FileSet, specs []ast.Spec, tag string, fieldNonComp map[string]bool, out *pkgSnapshot) {
	for _, spec := range specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Name == nil {
			continue
		}
		snap := typeSnapshot{
			normalized: formatNode(fset, ts),
			assign:     ts.Assign.IsValid(),
			typeParams: formatFieldList(fset, ts.TypeParams),
		}
		switch inner := ts.Type.(type) {
		case *ast.StructType:
			snap.isStruct = true
			snap.fields, snap.fieldOrder = extractStructFields(fset, ts.Name.Name, inner, fieldNonComp)
		case *ast.InterfaceType:
			snap.isIface = true
			snap.ifaceMeths = extractInterfaceMethods(fset, inner)
		}
		out.types[taggedNameKey{name: ts.Name.Name, tag: tag}] = snap
	}
}

func snapshotVarSpecsToPkg(fset *token.FileSet, specs []ast.Spec, tag string, out *pkgSnapshot) {
	for _, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, name := range vs.Names {
			if name == nil {
				continue
			}
			valExpr := valueExprForSpec(vs, i)
			norm := formatVarItemForDiff(fset, name.Name, vs.Type, valExpr, len(vs.Names), len(vs.Values), i)
			if name.Name == "_" {
				out.blankVars = append(out.blankVars, tag+":"+norm)
				continue
			}
			out.vars[taggedNameKey{name: name.Name, tag: tag}] = norm
		}
	}
}

func snapshotConstSpecsToPkg(fset *token.FileSet, specs []ast.Spec, tag string, constTypes map[string]string, out *pkgSnapshot) {
	var lastType ast.Expr
	var lastValues []ast.Expr
	for iotaIdx, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if vs.Type != nil || len(vs.Values) > 0 {
			lastType = vs.Type
			lastValues = vs.Values
		}
		for i, name := range vs.Names {
			if name == nil || name.Name == "_" {
				continue
			}
			var valExpr ast.Expr
			if i < len(lastValues) {
				valExpr = lastValues[i]
			}
			tName := constTypes[name.Name]
			if tName == "" {
				tName = resolveConstTypeName(lastType, valExpr, constTypes)
			}
			out.consts[taggedNameKey{name: name.Name, tag: tag}] = constSnapshot{
				normalized: formatValueSpecItem(fset, name.Name, lastType, valExpr, iotaIdx),
				typeName:   tName,
			}
		}
	}
}

func formatVarItemForDiff(fset *token.FileSet, name string, typeExpr, valExpr ast.Expr, nNames, nVals, idx int) string {
	norm := formatValueSpecItem(fset, name, typeExpr, valExpr, -1)
	if nNames > 1 && nVals == 1 {
		norm += "@slot:" + strconv.Itoa(idx)
	}
	return norm
}

func diffFileImports(
	idx *repoIndex,
	pkg *pkgIndex,
	rel string,
	oldPkgNames map[string]string,
	oldImps, newImps *fileImportsSnap,
	baseInfo *basePkgInfo,
	d *pkgDelta,
) bool {
	changed := diffBlankAndDotImports(oldImps, newImps, d)
	swappedTargets, unshadowedAliases, aliasChanged := collectAliasDiffs(pkg, oldImps, newImps)
	changed = changed || aliasChanged
	unmatchedAdded, externalSwap := detectExternalUnaliasedImportSwap(idx, oldPkgNames, oldImps, newImps)
	changed = changed || externalSwap

	if !changed && equalStringMaps(oldImps.aliasImports, newImps.aliasImports) && equalStringSets(oldImps.unaliasedImports, newImps.unaliasedImports) {
		return false
	}
	baseUsesByDecl := baseInfo.declUses[rel]
	for _, dn := range pkg.decls {
		if dn.isTest || dn.filePath != rel {
			continue
		}
		if declAffectedByImportChange(idx, pkg, dn, swappedTargets, unshadowedAliases, unmatchedAdded, externalSwap, baseUsesByDecl) {
			changed = true
			seedDeclChange(d, dn)
		}
	}
	return changed
}

func diffBlankAndDotImports(oldImps, newImps *fileImportsSnap, d *pkgDelta) bool {
	changed := false
	if !equalStringSets(oldImps.blankImports, newImps.blankImports) {
		d.initChanged = true
		changed = true
	}
	if !equalStringSets(oldImps.dotImports, newImps.dotImports) {
		d.allExportsChanged = true
		changed = true
	}
	return changed
}

func collectAliasDiffs(pkg *pkgIndex, oldImps, newImps *fileImportsSnap) (swapped, unshadowed map[string]struct{}, changed bool) {
	swapped = make(map[string]struct{})
	unshadowed = make(map[string]struct{})
	for alias, newPath := range newImps.aliasImports {
		oldPath, existed := oldImps.aliasImports[alias]
		if (existed && oldPath != newPath) || (!existed && pkg.hasTopLevelSym(alias)) {
			swapped[newPath] = struct{}{}
			changed = true
		}
	}
	for alias := range oldImps.aliasImports {
		if _, kept := newImps.aliasImports[alias]; !kept && pkg.hasTopLevelSym(alias) {
			unshadowed[alias] = struct{}{}
			changed = true
		}
	}
	return swapped, unshadowed, changed
}

func declAffectedByImportChange(
	idx *repoIndex,
	pkg *pkgIndex,
	dn *declNode,
	swappedTargets, unshadowedAliases, unmatchedAdded map[string]struct{},
	externalSwap bool,
	baseUsesByDecl map[string]map[symID]struct{},
) bool {
	if declRefsAnyImport(dn, swappedTargets) || declRefsAnyAlias(dn, unshadowedAliases) {
		return true
	}
	if externalSwap && (declRefsAnyImport(dn, unmatchedAdded) || declHasExternalUnresolvedSel(pkg, dn)) {
		return true
	}
	return declTypedUsesChanged(idx, dn, baseUsesByDecl)
}

func declTypedUsesChanged(idx *repoIndex, dn *declNode, baseUsesByDecl map[string]map[symID]struct{}) bool {
	if len(baseUsesByDecl) == 0 || dn.unit == nil {
		return false
	}
	var key string
	switch dn.kind {
	case symFunc, symInit:
		key = "func:" + dn.name
	case symMethod:
		key = "meth:" + dn.ownerType + "." + dn.name
	case symType:
		key = "type:" + dn.name
	case symVar:
		key = "var:" + dn.name
	case symConst:
		key = "const:" + dn.name
	case symField:
		return false
	}
	oldUses, existed := baseUsesByDecl[key]
	if !existed {
		return false
	}
	curUses := collectNodeTypedUses(idx, dn.unit, dn.astNode)
	if len(oldUses) != len(curUses) {
		return true
	}
	for sym := range oldUses {
		if _, ok := curUses[sym]; !ok {
			return true
		}
	}
	return false
}

func seedDeclChange(d *pkgDelta, dn *declNode) {
	if dn.kind == symInit || (dn.kind == symVar && dn.hasSideEffect) {
		d.initChanged = true
	}
	if dn.name != "" && dn.name != "_" && dn.kind != symInit {
		d.changedSyms[dn.selfSymID()] = struct{}{}
	}
	if dn.kind == symType && dn.name != "" && dn.name != "_" {
		d.layoutChanged[typeRef{pkgPath: dn.pkgPath, name: dn.name}] = struct{}{}
	}
}

func diffPkgFuncs(pkgPath string, d *pkgDelta, oldMap, newMap map[taggedNameKey]string) bool {
	changed := false
	for k := range unionKeys(oldMap, newMap) {
		oldBody, hadOld := oldMap[k]
		newBody, hadNew := newMap[k]
		if hadOld && hadNew && oldBody == newBody {
			continue
		}
		changed = true
		sym := symID{pkgPath: pkgPath, name: k.name, kind: symFunc}
		d.changedSyms[sym] = struct{}{}
		if !hadNew {
			d.deletedSyms[sym] = struct{}{}
		}
	}
	return changed
}

func diffPkgMethods(
	pkgPath string,
	pkg *pkgIndex,
	d *pkgDelta,
	baseDeclaredTypes map[string]struct{},
	oldMap, newMap map[taggedMethodKey]methodSnapshot,
) bool {
	changed := false
	for k := range unionKeys(oldMap, newMap) {
		oldSnap, hadOld := oldMap[k]
		newSnap, hadNew := newMap[k]
		if hadOld && hadNew && oldSnap.normalized == newSnap.normalized {
			continue
		}
		changed = true
		_, ownerExistedBefore := baseDeclaredTypes[k.owner]
		_, ownerExistsNow := pkg.declaredTypes[k.owner]
		if !ownerExistedBefore && ownerExistsNow {
			// 全新定义的类型：仅污染类型本身，避免新类型的常见方法名误扩散。
			d.changedSyms[symID{pkgPath: pkgPath, name: k.owner, kind: symType}] = struct{}{}
			continue
		}
		sym := symID{pkgPath: pkgPath, ownerType: k.owner, name: k.name, kind: symMethod}
		d.changedSyms[sym] = struct{}{}
		if !hadNew {
			d.deletedSyms[sym] = struct{}{}
		}
		// 若方法实际仍存在于其他未改动文件中（build-tag 移动），不算删除。
		stillExists := hadNew || pkgHasMethod(pkg, k.owner, k.name)
		sigOrRecvBroken := !stillExists || (hadOld && hadNew && oldSnap.header != newSnap.header)
		if sigOrRecvBroken {
			d.changedSyms[symID{pkgPath: pkgPath, name: k.owner, kind: symType}] = struct{}{}
			d.layoutChanged[typeRef{pkgPath: pkgPath, name: k.owner}] = struct{}{}
		}
	}
	return changed
}

func pkgHasMethod(pkg *pkgIndex, owner, name string) bool {
	if pkg == nil {
		return false
	}
	for _, dn := range pkg.decls {
		if !dn.isTest && dn.kind == symMethod && dn.ownerType == owner && dn.name == name {
			return true
		}
	}
	return false
}

func diffPkgTypes(idx *repoIndex, pkgPath string, d *pkgDelta, oldMap, newMap map[taggedNameKey]typeSnapshot) bool {
	changed := false
	for k := range unionKeys(oldMap, newMap) {
		oldSnap, hadOld := oldMap[k]
		newSnap, hadNew := newMap[k]
		if hadOld && hadNew && oldSnap.normalized == newSnap.normalized {
			continue
		}
		sym := symID{pkgPath: pkgPath, name: k.name, kind: symType}
		ref := typeRef{pkgPath: pkgPath, name: k.name}
		if hadOld && hadNew && oldSnap.isStruct && newSnap.isStruct {
			if !ast.IsExported(k.name) {
				if hasStructFieldChange(oldSnap, newSnap) {
					changed = true
					d.changedSyms[sym] = struct{}{}
					d.layoutChanged[ref] = struct{}{}
				}
				continue
			}
			if diffStructType(idx, pkgPath, d, k.name, oldSnap, newSnap) {
				changed = true
			}
			continue
		}
		changed = true
		d.changedSyms[sym] = struct{}{}
		d.layoutChanged[ref] = struct{}{}
		if !hadNew {
			d.deletedSyms[sym] = struct{}{}
		}
		if hadOld && hadNew && oldSnap.isIface && newSnap.isIface {
			diffInterfaceMethods(idx, pkgPath, k.name, ref, oldSnap.ifaceMeths, newSnap.ifaceMeths, d)
		}
	}
	return changed
}

func diffInterfaceMethods(idx *repoIndex, pkgPath, name string, ref typeRef, oldMeths, newMeths map[string]string, d *pkgDelta) {
	for meth := range unionKeys(oldMeths, newMeths) {
		if oldMeths[meth] == newMeths[meth] {
			continue
		}
		if strings.HasPrefix(meth, "embed:") {
			for _, iface := range idx.namedInterfaces[ref] {
				for i := range iface.NumMethods() {
					ms := symID{pkgPath: pkgPath, ownerType: name, name: iface.Method(i).Name(), kind: symMethod}
					d.changedSyms[ms] = struct{}{}
				}
			}
			continue
		}
		ms := symID{pkgPath: pkgPath, ownerType: name, name: meth, kind: symMethod}
		d.changedSyms[ms] = struct{}{}
		if _, kept := newMeths[meth]; !kept {
			d.deletedSyms[ms] = struct{}{}
		}
	}
}

func diffStructType(idx *repoIndex, pkgPath string, d *pkgDelta, typeName string, oldSnap, newSnap typeSnapshot) bool {
	headerOrOrderChanged := oldSnap.assign != newSnap.assign ||
		oldSnap.typeParams != newSnap.typeParams ||
		commonFieldsReordered(oldSnap.fieldOrder, newSnap.fieldOrder)
	anyFieldChanged := headerOrOrderChanged
	taintWholeType := headerOrOrderChanged
	checkedUnkeyed := false
	hasUnkeyed := false
	for fieldName := range unionKeys(oldSnap.fields, newSnap.fields) {
		oldField, hadOld := oldSnap.fields[fieldName]
		newField, hadNew := newSnap.fields[fieldName]
		if hadOld && hadNew && oldField.normalized == newField.normalized {
			continue
		}
		anyFieldChanged = true
		if !strings.HasPrefix(fieldName, "_#") {
			fs := symID{pkgPath: pkgPath, ownerType: typeName, name: fieldName, kind: symField}
			d.changedSyms[fs] = struct{}{}
			if !hadNew {
				d.deletedSyms[fs] = struct{}{}
			}
		}
		if hadOld || newField.hasTag || !ast.IsExported(fieldName) || newField.nonComparable {
			taintWholeType = true
			continue
		}
		if !checkedUnkeyed {
			checkedUnkeyed = true
			hasUnkeyed = idx.hasUnkeyedLiteral(pkgPath, typeName)
		}
		if hasUnkeyed {
			taintWholeType = true
		}
	}
	if !anyFieldChanged {
		return false
	}
	if taintWholeType || len(oldSnap.fields) == 0 || len(newSnap.fields) == 0 {
		d.changedSyms[symID{pkgPath: pkgPath, name: typeName, kind: symType}] = struct{}{}
		d.layoutChanged[typeRef{pkgPath: pkgPath, name: typeName}] = struct{}{}
	}
	return true
}

func diffPkgVars(pkgPath string, d *pkgDelta, oldMap, newMap map[taggedNameKey]string, baseSE, headSE pkgSideEffects) bool {
	changed := false
	for k := range unionKeys(oldMap, newMap) {
		oldNorm, hadOld := oldMap[k]
		newNorm, hadNew := newMap[k]
		if hadOld && hadNew && oldNorm == newNorm {
			continue
		}
		changed = true
		sym := symID{pkgPath: pkgPath, name: k.name, kind: symVar}
		d.changedSyms[sym] = struct{}{}
		if !hadNew {
			d.deletedSyms[sym] = struct{}{}
		}
		if (hadOld && baseSE.varImpure[k.name]) || (hadNew && headSE.varImpure[k.name]) {
			d.initChanged = true
		}
	}
	return changed
}

// diffPkgSideEffects 对比整包所有包级 var 与 blank var 的基准/HEAD 副作用集合，
// 确保修改本地 helper（即使去除副作用且 `var V = helper()` 所在文件未改动）也能触发 initChanged。
func diffPkgSideEffects(pkgPath string, d *pkgDelta, baseSE, headSE pkgSideEffects) bool {
	changed := false
	for name := range unionKeys(baseSE.varImpure, headSE.varImpure) {
		if baseSE.varImpure[name] != headSE.varImpure[name] {
			d.initChanged = true
			d.changedSyms[symID{pkgPath: pkgPath, name: name, kind: symVar}] = struct{}{}
			changed = true
		}
	}
	if !equalIntMaps(baseSE.blankInitExprs, headSE.blankInitExprs) {
		d.initChanged = true
		changed = true
	}
	return changed
}

func diffPkgConsts(analysis *diffAnalysis, pkgPath string, pkg *pkgIndex, d *pkgDelta, oldMap, newMap map[taggedNameKey]constSnapshot) bool {
	changed := false
	members := collectEnumConstMembers(pkg, oldMap, newMap)
	for k := range unionKeys(oldMap, newMap) {
		oldConst, hadOld := oldMap[k]
		newConst, hadNew := newMap[k]
		if hadOld && hadNew && oldConst.normalized == newConst.normalized {
			continue
		}
		changed = true
		sym := symID{pkgPath: pkgPath, name: k.name, kind: symConst}
		d.changedSyms[sym] = struct{}{}
		if !hadNew {
			d.deletedSyms[sym] = struct{}{}
		}
		if hadNew && newConst.typeName != "" && ast.IsExported(newConst.typeName) {
			if _, definedHere := pkg.declaredTypes[newConst.typeName]; definedHere {
				d.enumChangedTypes[symID{pkgPath: pkgPath, name: newConst.typeName, kind: symType}] = struct{}{}
				if !hadOld || oldConst.typeName != newConst.typeName {
					analysis.addEnumConst(enumTarget{pkgPath: pkgPath, typeName: newConst.typeName}, k.name, members[newConst.typeName])
				}
			}
		}
		if hadOld && oldConst.typeName != "" && oldConst.typeName != newConst.typeName && ast.IsExported(oldConst.typeName) {
			if _, definedHere := pkg.declaredTypes[oldConst.typeName]; definedHere {
				d.enumChangedTypes[symID{pkgPath: pkgPath, name: oldConst.typeName, kind: symType}] = struct{}{}
			}
		}
	}
	return changed
}

func recordCrossFilePromotedConsts(analysis *diffAnalysis, pkgPath string, pkg *pkgIndex, baseConstTypes map[string]string, d *pkgDelta) {
	if pkg == nil {
		return
	}
	members := collectEnumConstMembers(pkg, nil, nil)
	for name, newType := range pkg.constTypes {
		if newType == "" || !ast.IsExported(newType) {
			continue
		}
		if _, definedHere := pkg.declaredTypes[newType]; !definedHere {
			continue
		}
		if baseConstTypes[name] == newType {
			continue
		}
		d.directProdChanged = true
		d.enumChangedTypes[symID{pkgPath: pkgPath, name: newType, kind: symType}] = struct{}{}
		d.changedSyms[symID{pkgPath: pkgPath, name: name, kind: symConst}] = struct{}{}
		analysis.addEnumConst(enumTarget{pkgPath: pkgPath, typeName: newType}, name, members[newType])
	}
}

func recordPkgFuncToTypes(pkgPath string, pkg *pkgIndex, baseDeclaredFuncs map[string]struct{}, d *pkgDelta) {
	for name := range baseDeclaredFuncs {
		if !ast.IsExported(name) {
			continue
		}
		if _, stillFunc := pkg.declaredFuncs[name]; stillFunc {
			continue
		}
		if _, nowType := pkg.declaredTypes[name]; nowType {
			d.funcToTypes[name] = struct{}{}
			d.changedSyms[symID{pkgPath: pkgPath, name: name, kind: symFunc}] = struct{}{}
			d.changedSyms[symID{pkgPath: pkgPath, name: name, kind: symType}] = struct{}{}
			d.directProdChanged = true
		}
	}
}

func recheckImportersForFuncToType(
	idx *repoIndex,
	analysis *diffAnalysis,
	changedProdByPkg map[string][]string,
	baseProdTpkgs map[string]*types.Package,
) {
	candidates := make(map[string]struct{})
	for pkgPath, d := range analysis.deltas {
		if len(d.funcToTypes) == 0 {
			continue
		}
		for _, imp := range idx.reverseImports[pkgPath] {
			if _, already := changedProdByPkg[imp]; already {
				continue
			}
			impPkg := idx.packages[imp]
			if impPkg == nil {
				continue
			}
			if _, isProd := impPkg.prodImports[pkgPath]; isProd {
				candidates[imp] = struct{}{}
			}
		}
	}
	for _, impPath := range sortedKeys(candidates) {
		impPkg := idx.packages[impPath]
		baseUnits := make([]*typedUnit, 0, len(impPkg.prodUnits))
		for _, u := range impPkg.prodUnits {
			bu := checkParsedFiles(idx, impPath, impPath, false, false, u.relPaths, u.files, u.aliases, baseProdTpkgs, nil)
			baseUnits = append(baseUnits, bu)
		}
		baseSE := analyzePkgSideEffects(idx.fset, baseUnits)
		if diffPkgSideEffects(impPath, analysis.delta(impPath), baseSE, impPkg.sideEffects) {
			analysis.delta(impPath).directProdChanged = true
		}
	}
}

func collectEnumConstMembers(pkg *pkgIndex, oldMap, newMap map[taggedNameKey]constSnapshot) map[string]map[string]struct{} {
	members := make(map[string]map[string]struct{})
	add := func(typeName, constName string) {
		if typeName == "" {
			return
		}
		if members[typeName] == nil {
			members[typeName] = make(map[string]struct{})
		}
		members[typeName][constName] = struct{}{}
	}
	if pkg != nil {
		for name, tn := range pkg.constTypes {
			add(tn, name)
		}
	}
	for k, snap := range oldMap {
		add(snap.typeName, k.name)
	}
	for k, snap := range newMap {
		add(snap.typeName, k.name)
	}
	return members
}

func handleDeletedPackageFile(idx *repoIndex, analysis *diffAnalysis, rel string, oldBytes []byte) {
	if len(oldBytes) == 0 || strings.HasSuffix(rel, "_test.go") || idx.modulePath == "" {
		return
	}
	deletedPkg := importPathForDir(idx.modulePath, relDirOfFile(rel))
	for _, importer := range idx.reverseImports[deletedPkg] {
		impPkg := idx.packages[importer]
		if impPkg == nil {
			continue
		}
		analysis.directLint[importer] = struct{}{}
		d := analysis.delta(importer)
		if _, prodImp := impPkg.prodImports[deletedPkg]; prodImp {
			d.directProdChanged = true
			d.allExportsChanged = true
		} else {
			d.directTestOnly = true
		}
	}
}

func handleNonGoChange(root string, idx *repoIndex, analysis *diffAnalysis, rel string, oldGoMod []byte) {
	if rel == "manifest/sql/tables_schema.sql" {
		if imp, ok := idx.dirToImport["internal/testhelper/dbtest"]; ok {
			analysis.delta(imp).directTestOnly = true
		}
		return
	}
	if rel == "go.mod" {
		newGoMod, err := os.ReadFile(joinRoot(root, rel))
		if err != nil {
			return
		}
		changedMods := diffGoModModules(string(oldGoMod), string(newGoMod))
		for pkgPath, pkg := range idx.packages {
			for imp := range pkg.allImports {
				for modPrefix := range changedMods {
					if imp == modPrefix || strings.HasPrefix(imp, modPrefix+"/") {
						d := analysis.delta(pkgPath)
						d.directProdChanged = true
						d.allExportsChanged = true
					}
				}
			}
		}
		return
	}
	if before, _, ok := strings.Cut(rel, "/testdata/"); ok {
		if imp, exists := idx.dirToImport[before]; exists {
			analysis.delta(imp).directTestOnly = true
		}
	}
}

func diffGoModModules(oldText, newText string) map[string]struct{} {
	oldMap := parseGoModRequires(oldText)
	newMap := parseGoModRequires(newText)
	changed := make(map[string]struct{})
	for mod, oldVer := range oldMap {
		if newMap[mod] != oldVer {
			changed[mod] = struct{}{}
		}
	}
	for mod, newVer := range newMap {
		if oldMap[mod] != newVer {
			changed[mod] = struct{}{}
		}
	}
	return changed
}

// parseGoModRequires 解析 go.mod 依赖版本并剥离行尾 `// indirect` 等注释，避免 indirect 提升为 direct 触发误扩散。
func parseGoModRequires(content string) map[string]string {
	result := make(map[string]string)
	for line := range strings.SplitSeq(content, "\n") {
		if code, _, hasComment := strings.Cut(line, "//"); hasComment {
			line = code
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if rest, ok := strings.CutPrefix(trimmed, "require "); ok {
			trimmed = strings.TrimSpace(rest)
		}
		fields := strings.Fields(trimmed)
		if len(fields) >= 2 && strings.Contains(fields[0], ".") &&
			fields[0] != "module" && fields[0] != "go" && fields[0] != "toolchain" {
			result[fields[0]] = strings.Join(fields[1:], " ")
		}
	}
	return result
}

func handleSpecialFile(idx *repoIndex, analysis *diffAnalysis, rel, pkgPath string, oldBytes, newBytes []byte) bool {
	if rel == "internal/boot/boot_enums.go" {
		keys, ok := diffBootEnumsKeys(oldBytes, newBytes)
		if !ok {
			return false
		}
		analysis.delta(pkgPath).directTestOnly = true
		for _, fullKey := range keys {
			dot := strings.LastIndexByte(fullKey, '.')
			if dot <= 0 || dot+1 >= len(fullKey) {
				continue
			}
			targetPkg := fullKey[:dot]
			symbol := fullKey[dot+1:]
			if tp, exists := idx.packages[targetPkg]; exists {
				d := analysis.delta(targetPkg)
				d.directProdChanged = true
				seedNamedSymInPkg(tp, d, symbol)
			}
		}
		return true
	}

	if rel == "internal/logic/logic.go" {
		changedImports, ok := diffBlankImportOnlyFile(oldBytes, newBytes)
		if !ok {
			return false
		}
		analysis.delta(pkgPath).directTestOnly = true
		for _, imp := range changedImports {
			if _, exists := idx.packages[imp]; exists {
				analysis.delta(imp).directTestOnly = true
			}
		}
		return true
	}
	return false
}

func seedNamedSymInPkg(pkg *pkgIndex, d *pkgDelta, symbol string) {
	seeded := false
	if _, ok := pkg.declaredTypes[symbol]; ok {
		d.changedSyms[symID{pkgPath: pkg.importPath, name: symbol, kind: symType}] = struct{}{}
		seeded = true
	}
	if _, ok := pkg.declaredConsts[symbol]; ok {
		d.changedSyms[symID{pkgPath: pkg.importPath, name: symbol, kind: symConst}] = struct{}{}
		seeded = true
	}
	if _, ok := pkg.declaredVars[symbol]; ok {
		d.changedSyms[symID{pkgPath: pkg.importPath, name: symbol, kind: symVar}] = struct{}{}
		seeded = true
	}
	if _, ok := pkg.declaredFuncs[symbol]; ok {
		d.changedSyms[symID{pkgPath: pkg.importPath, name: symbol, kind: symFunc}] = struct{}{}
		seeded = true
	}
	if !seeded {
		d.changedSyms[symID{pkgPath: pkg.importPath, name: symbol, kind: symType}] = struct{}{}
	}
}

func diffBootEnumsKeys(oldBytes, newBytes []byte) ([]string, bool) {
	oldMap, okOld := extractGlobalEnumsJSON(oldBytes)
	newMap, okNew := extractGlobalEnumsJSON(newBytes)
	if !okOld || !okNew {
		return nil, false
	}
	seen := make(map[string]struct{})
	for key, oldVal := range oldMap {
		if !bytes.Equal(oldVal, newMap[key]) {
			seen[key] = struct{}{}
		}
	}
	for key, newVal := range newMap {
		if !bytes.Equal(oldMap[key], newVal) {
			seen[key] = struct{}{}
		}
	}
	return sortedKeys(seen), true
}

func extractGlobalEnumsJSON(src []byte) (map[string]json.RawMessage, bool) {
	if len(src) == 0 {
		return map[string]json.RawMessage{}, true
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return nil, false
	}
	var rawLiteral string
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SetGlobalEnums" {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		unquoted, unquoteErr := strconv.Unquote(lit.Value)
		if unquoteErr != nil {
			return true
		}
		rawLiteral = unquoted
		found = true
		return false
	})
	if !found {
		return nil, false
	}
	parsed := make(map[string]json.RawMessage)
	unmarshalErr := json.Unmarshal([]byte(rawLiteral), &parsed)
	if unmarshalErr != nil {
		return nil, false
	}
	return parsed, true
}

func diffBlankImportOnlyFile(oldBytes, newBytes []byte) ([]string, bool) {
	oldSet, okOld := parseBlankImportOnly(oldBytes)
	newSet, okNew := parseBlankImportOnly(newBytes)
	if !okOld || !okNew {
		return nil, false
	}
	changed := make(map[string]struct{})
	for imp := range oldSet {
		if _, exists := newSet[imp]; !exists {
			changed[imp] = struct{}{}
		}
	}
	for imp := range newSet {
		if _, exists := oldSet[imp]; !exists {
			changed[imp] = struct{}{}
		}
	}
	return sortedKeys(changed), true
}

func parseBlankImportOnly(src []byte) (map[string]struct{}, bool) {
	result := make(map[string]struct{})
	if len(src) == 0 {
		return result, true
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return nil, false
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.IMPORT {
			return nil, false
		}
		for _, spec := range gen.Specs {
			imp, ok := spec.(*ast.ImportSpec)
			if !ok || imp.Name == nil || imp.Name.Name != "_" {
				return nil, false
			}
			path, unquoteErr := strconv.Unquote(imp.Path.Value)
			if unquoteErr != nil {
				return nil, false
			}
			result[path] = struct{}{}
		}
	}
	return result, true
}

func hasAnyASTChange(oldBytes, newBytes []byte) (bool, error) {
	oldNorm, err := normalizeWholeFile(oldBytes)
	if err != nil {
		return true, err
	}
	newNorm, err := normalizeWholeFile(newBytes)
	if err != nil {
		return true, err
	}
	return oldNorm != newNorm, nil
}

func normalizeWholeFile(src []byte) (string, error) {
	if len(src) == 0 {
		return "", nil
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return "", fmt.Errorf("parse go file: %w", err)
	}
	var buf bytes.Buffer
	fmtErr := format.Node(&buf, fset, file)
	if fmtErr != nil {
		return "", fmt.Errorf("format ast: %w", fmtErr)
	}
	return buf.String(), nil
}

func detectExternalUnaliasedImportSwap(
	idx *repoIndex,
	oldPkgNames map[string]string,
	oldImps, newImps *fileImportsSnap,
) (map[string]struct{}, bool) {
	oldAll := allNonBlankDotImports(oldImps)
	newAll := allNonBlankDotImports(newImps)
	removed := make(map[string]struct{})
	for p := range oldAll {
		if _, kept := newAll[p]; !kept {
			removed[p] = struct{}{}
		}
	}
	added := make(map[string]struct{})
	for p := range newAll {
		if _, existed := oldAll[p]; !existed {
			added[p] = struct{}{}
		}
	}
	if len(removed) == 0 || len(added) == 0 {
		return nil, false
	}
	for p := range removed {
		if _, unaliased := oldImps.unaliasedImports[p]; unaliased && idx.pkgNameByImport[p] == "" && oldPkgNames[p] == "" && !isStdlibImportPath(p) {
			return added, true
		}
	}
	for p := range added {
		if _, unaliased := newImps.unaliasedImports[p]; unaliased && idx.pkgNameByImport[p] == "" && !isStdlibImportPath(p) {
			return added, true
		}
	}
	return nil, false
}

func allNonBlankDotImports(imps *fileImportsSnap) map[string]struct{} {
	out := make(map[string]struct{}, len(imps.aliasImports)+len(imps.unaliasedImports))
	for _, p := range imps.aliasImports {
		out[p] = struct{}{}
	}
	for p := range imps.unaliasedImports {
		out[p] = struct{}{}
	}
	return out
}

func declRefsAnyImport(dn *declNode, targets map[string]struct{}) bool {
	for t := range targets {
		if len(dn.qualifiedRefs[t]) > 0 {
			return true
		}
	}
	return false
}

func declRefsAnyAlias(dn *declNode, aliases map[string]struct{}) bool {
	for a := range aliases {
		if _, ok := dn.identRefs[a]; ok {
			return true
		}
		if _, ok := dn.unresolvedSelRoots[a]; ok {
			return true
		}
	}
	return false
}

func declHasExternalUnresolvedSel(pkg *pkgIndex, dn *declNode) bool {
	for root := range dn.unresolvedSelRoots {
		if !pkg.hasTopLevelSym(root) {
			return true
		}
	}
	return false
}

func extractStructFields(fset *token.FileSet, typeName string, st *ast.StructType, fieldNonComp map[string]bool) (map[string]fieldSnapshot, []string) {
	fields := make(map[string]fieldSnapshot)
	if st.Fields == nil {
		return fields, nil
	}
	order := make([]string, 0, len(st.Fields.List))
	blankIdx := 0
	for _, field := range st.Fields.List {
		typeStr := formatNode(fset, field.Type)
		tagStr := ""
		hasTag := false
		if field.Tag != nil {
			tagStr, hasTag = normalizeStructTag(field.Tag.Value)
		}
		if len(field.Names) == 0 {
			embeddedName := embeddedFieldName(field.Type)
			if embeddedName == "" {
				embeddedName = typeStr
			}
			nc, known := fieldNonComp[typeName+"."+embeddedName]
			if !known {
				nc = exprMayBeNonComparable(field.Type)
			}
			fields[embeddedName] = fieldSnapshot{
				normalized:    typeStr + " " + tagStr,
				hasTag:        true,
				nonComparable: nc,
			}
			order = append(order, embeddedName)
			continue
		}
		for _, name := range field.Names {
			key := name.Name
			if key == "_" {
				blankIdx++
				key = "_#" + strconv.Itoa(blankIdx)
			}
			nc, known := fieldNonComp[typeName+"."+name.Name]
			if !known {
				nc = exprMayBeNonComparable(field.Type)
			}
			fields[key] = fieldSnapshot{
				normalized:    name.Name + " " + typeStr + " " + tagStr,
				hasTag:        hasTag,
				nonComparable: nc,
			}
			order = append(order, key)
		}
	}
	return fields, order
}

func hasStructFieldChange(oldSnap, newSnap typeSnapshot) bool {
	if oldSnap.assign != newSnap.assign || oldSnap.typeParams != newSnap.typeParams || !equalStringSlices(oldSnap.fieldOrder, newSnap.fieldOrder) {
		return true
	}
	for fieldName := range unionKeys(oldSnap.fields, newSnap.fields) {
		oldField, hadOld := oldSnap.fields[fieldName]
		newField, hadNew := newSnap.fields[fieldName]
		if !hadOld || !hadNew || oldField.normalized != newField.normalized {
			return true
		}
	}
	return false
}

func commonFieldsReordered(oldOrder, newOrder []string) bool {
	newIdx := make(map[string]int, len(newOrder))
	for i, name := range newOrder {
		newIdx[name] = i
	}
	for oldPos, name := range oldOrder {
		if newPos, ok := newIdx[name]; ok && newPos != oldPos {
			return true
		}
	}
	return false
}

// normalizeStructTag 剥离纯 OpenAPI 描述 tag（dc），保留其余所有可能影响序列化、ORM、路由或反射的 struct tag。
func normalizeStructTag(raw string) (string, bool) {
	unquoted, err := strconv.Unquote(raw)
	if err != nil {
		return raw, strings.TrimSpace(raw) != ""
	}
	rest := unquoted
	var kept []string
	for {
		key, entry, next, ok := parseNextStructTag(rest)
		if !ok {
			if strings.TrimSpace(rest) != "" {
				return raw, true
			}
			break
		}
		rest = next
		if key == "dc" {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, " "), len(kept) > 0
}

func parseNextStructTag(tag string) (key, entry, rest string, ok bool) {
	trimmed := strings.TrimLeft(tag, " ")
	if trimmed == "" {
		return "", "", "", false
	}
	i := 0
	for i < len(trimmed) && trimmed[i] > ' ' && trimmed[i] != ':' && trimmed[i] != '"' && trimmed[i] != 0x7f {
		i++
	}
	if i == 0 || i+1 >= len(trimmed) || trimmed[i] != ':' || trimmed[i+1] != '"' {
		return "", "", "", false
	}
	j := i + 2
	for j < len(trimmed) && trimmed[j] != '"' {
		if trimmed[j] == '\\' {
			j++
		}
		j++
	}
	if j >= len(trimmed) {
		return "", "", "", false
	}
	return trimmed[:i], trimmed[:j+1], trimmed[j+1:], true
}

func extractInterfaceMethods(fset *token.FileSet, iface *ast.InterfaceType) map[string]string {
	methods := make(map[string]string)
	if iface.Methods == nil {
		return methods
	}
	for _, field := range iface.Methods.List {
		sig := formatNode(fset, field.Type)
		if len(field.Names) == 0 {
			methods["embed:"+sig] = sig
			continue
		}
		for _, name := range field.Names {
			methods[name.Name] = name.Name + sig
		}
	}
	return methods
}

func exprMayBeNonComparable(expr ast.Expr) bool {
	switch t := ast.Unparen(expr).(type) {
	case *ast.StarExpr, *ast.ChanType, *ast.InterfaceType:
		return false
	case *ast.MapType, *ast.FuncType:
		return true
	case *ast.ArrayType:
		if t.Len == nil {
			return true
		}
		return exprMayBeNonComparable(t.Elt)
	case *ast.StructType:
		if t.Fields == nil {
			return false
		}
		for _, f := range t.Fields.List {
			if exprMayBeNonComparable(f.Type) {
				return true
			}
		}
		return false
	case *ast.Ident:
		return !isBuiltinComparableType(t.Name)
	default:
		return true
	}
}

func isBuiltinComparableType(name string) bool {
	switch name {
	case "bool", "byte", "rune", "string", "any", "error",
		"int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64", "uintptr",
		"float32", "float64", "complex64", "complex128":
		return true
	default:
		return false
	}
}

func embeddedFieldName(expr ast.Expr) string {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		case *ast.SelectorExpr:
			return e.Sel.Name
		default:
			return ""
		}
	}
	return ""
}

func resolveConstTypeName(typeExpr, valExpr ast.Expr, knownConstTypes map[string]string) string {
	if typeExpr != nil {
		if ident, ok := ast.Unparen(typeExpr).(*ast.Ident); ok {
			return ident.Name
		}
	}
	if valExpr == nil {
		return ""
	}
	switch e := ast.Unparen(valExpr).(type) {
	case *ast.Ident:
		return knownConstTypes[e.Name]
	case *ast.CallExpr:
		if ident, ok := ast.Unparen(e.Fun).(*ast.Ident); ok {
			return ident.Name
		}
	}
	return ""
}

func formatValueSpecItem(fset *token.FileSet, name string, typeExpr, valExpr ast.Expr, iotaIdx int) string {
	var b strings.Builder
	b.WriteString(name)
	if typeExpr != nil {
		b.WriteByte(' ')
		b.WriteString(formatNode(fset, typeExpr))
	}
	if valExpr != nil {
		valStr := formatNode(fset, valExpr)
		b.WriteString(" = ")
		b.WriteString(valStr)
		if iotaIdx >= 0 && strings.Contains(valStr, "iota") {
			b.WriteString("@iota:")
			b.WriteString(strconv.Itoa(iotaIdx))
		}
	}
	return b.String()
}

func formatNode(fset *token.FileSet, node ast.Node) string {
	if node == nil {
		return ""
	}
	var buf bytes.Buffer
	err := format.Node(&buf, fset, node)
	if err != nil {
		return ""
	}
	return buf.String()
}

func formatFieldList(fset *token.FileSet, list *ast.FieldList) string {
	if list == nil || len(list.List) == 0 {
		return ""
	}
	parts := make([]string, 0, len(list.List))
	for _, field := range list.List {
		typeStr := formatNode(fset, field.Type)
		if len(field.Names) == 0 {
			parts = append(parts, typeStr)
			continue
		}
		names := make([]string, 0, len(field.Names))
		for _, n := range field.Names {
			names = append(names, n.Name)
		}
		parts = append(parts, strings.Join(names, ",")+" "+typeStr)
	}
	return strings.Join(parts, ";")
}

func formatMethodHeader(fset *token.FileSet, fn *ast.FuncDecl) string {
	if fn == nil || fn.Recv == nil || len(fn.Recv.List) == 0 || fn.Type == nil {
		return ""
	}
	recvType := formatNode(fset, fn.Recv.List[0].Type)
	params := formatUnnamedFieldTypes(fset, fn.Type.Params)
	results := formatUnnamedFieldTypes(fset, fn.Type.Results)
	return "(" + recvType + ")." + fn.Name.Name + "(" + params + ")(" + results + ")"
}

func formatUnnamedFieldTypes(fset *token.FileSet, list *ast.FieldList) string {
	if list == nil || len(list.List) == 0 {
		return ""
	}
	parts := make([]string, 0, len(list.List))
	for _, field := range list.List {
		typeStr := formatNode(fset, field.Type)
		count := max(len(field.Names), 1)
		for range count {
			parts = append(parts, typeStr)
		}
	}
	return strings.Join(parts, ",")
}

func unionKeys[K comparable, V any](a, b map[K]V) map[K]struct{} {
	out := make(map[K]struct{}, len(a)+len(b))
	for k := range a {
		out[k] = struct{}{}
	}
	for k := range b {
		out[k] = struct{}{}
	}
	return out
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func equalStringSets(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

func equalStringMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func equalIntMaps(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
