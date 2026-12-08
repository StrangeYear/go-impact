package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strconv"
	"strings"
)

const maxDefinedOriginHops = 8

// buildRepoSymbolGraph 基于全部 prod/test typedUnit 的 go/types 信息构建精确的符号依赖、
// 嵌入提升、未命名键字面量、副作用与接口/槽位流图。
func buildRepoSymbolGraph(idx *repoIndex) {
	pkgPaths := make([]string, 0, len(idx.packages))
	for p := range idx.packages {
		pkgPaths = append(pkgPaths, p)
	}
	sort.Strings(pkgPaths)

	// Pass A: 注册所有命名类型、结构体字段归属、defined-type 链、接口/具体类型变体与方法签名。
	for _, p := range pkgPaths {
		pkg := idx.packages[p]
		for _, u := range pkg.prodUnits {
			registerUnitTypesAndDeclsMeta(idx, pkg, u)
		}
		for _, u := range pkg.testUnits {
			registerUnitTypesAndDeclsMeta(idx, pkg, u)
		}
	}

	// Pass B: 基于 go/types.NewMethodSet 收集所有通过嵌入（结构体/接口/别名/error/stdlib）提升的方法。
	buildPromotedMethodsIndex(idx)

	// Pass C: 计算每个生产包的精确副作用摘要（跨 build-tag 变体取并集）。
	for _, p := range pkgPaths {
		pkg := idx.packages[p]
		pkg.sideEffects = analyzePkgSideEffects(idx.fset, pkg.prodUnits)
	}

	// Pass D: 提取声明节点、uses/typeRefs、unkeyed literals、slot/interface 流边及 dao/query/gen.go 映射。
	for _, p := range pkgPaths {
		pkg := idx.packages[p]
		for _, u := range pkg.prodUnits {
			indexTypedUnitDecls(idx, pkg, u)
		}
		for _, u := range pkg.testUnits {
			indexTypedUnitDecls(idx, pkg, u)
		}
		if isGeneratedQueryPkgPath(pkg.importPath) {
			buildQueryGenFieldMap(idx, pkg)
		}
	}
}

func registerUnitTypesAndDeclsMeta(idx *repoIndex, pkg *pkgIndex, u *typedUnit) {
	if u == nil || u.info == nil {
		return
	}
	for i, file := range u.files {
		rel := u.relPaths[i]
		isFileTest := strings.HasSuffix(rel, "_test.go")
		if u.isTest && !u.isExtTest && !isFileTest {
			continue
		}
		isGenFile := !u.isTest && isQueryGenFile(pkg.importPath, rel)
		for _, decl := range file.Decls {
			registerTopDeclMeta(idx, pkg, u, decl, isFileTest || u.isTest, isGenFile)
		}
	}
	// 收集泛型实例化后的具体类型与接口类型，支持无显式赋值语句时的结构满足回退检查。
	for _, tv := range u.info.Types {
		if tv.Type == nil {
			continue
		}
		recordInstantiatedType(idx, tv.Type)
	}
}

func registerTopDeclMeta(idx *repoIndex, pkg *pkgIndex, u *typedUnit, decl ast.Decl, isTest, isGenFile bool) {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		if d.Name == nil || d.Name.Name == "_" || d.Name.Name == "init" {
			return
		}
		if isGenFile {
			recordQueryGenSym(pkg, d.Name.Name)
		}
		fnObj, ok := u.info.Defs[d.Name].(*types.Func)
		if !ok {
			return
		}
		sig, ok := fnObj.Type().(*types.Signature)
		if !ok {
			return
		}
		if sig.Recv() != nil {
			sym, valid := symIDOfFunc(idx, fnObj)
			if valid {
				idx.methodSigs[sym] = appendUniqueSig(idx.methodSigs[sym], sig)
				if isGenFile {
					recordQueryGenSym(pkg, sym.ownerType+"."+sym.name)
				}
			}
		}
	case *ast.GenDecl:
		registerGenDeclMeta(idx, pkg, u, d, isTest, isGenFile)
	}
}

func registerGenDeclMeta(idx *repoIndex, pkg *pkgIndex, u *typedUnit, gen *ast.GenDecl, isTest, isGenFile bool) {
	//exhaustive:ignore
	switch gen.Tok {
	case token.TYPE:
		registerTypeSpecsMeta(idx, pkg, u, gen.Specs, isTest, isGenFile)
	case token.CONST:
		if !isTest {
			registerConstSpecsMeta(pkg, u, gen.Specs, isGenFile)
		}
	case token.VAR:
		if isGenFile {
			registerGenVarSpecsMeta(pkg, gen.Specs)
		}
	}
}

func registerTypeSpecsMeta(idx *repoIndex, pkg *pkgIndex, u *typedUnit, specs []ast.Spec, isTest, isGenFile bool) {
	for _, spec := range specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Name == nil || ts.Name.Name == "_" {
			continue
		}
		if isGenFile {
			recordQueryGenSym(pkg, ts.Name.Name)
		}
		registerTypeSpecMeta(idx, u, ts, isTest)
	}
}

func registerConstSpecsMeta(pkg *pkgIndex, u *typedUnit, specs []ast.Spec, isGenFile bool) {
	for _, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, name := range vs.Names {
			if name == nil || name.Name == "_" {
				continue
			}
			if isGenFile {
				recordQueryGenSym(pkg, name.Name)
			}
			if c, ok := u.info.Defs[name].(*types.Const); ok {
				if enumName := samePkgNamedTypeName(c.Type(), pkg.importPath); enumName != "" {
					pkg.constTypes[name.Name] = enumName
				}
			}
		}
	}
}

func registerGenVarSpecsMeta(pkg *pkgIndex, specs []ast.Spec) {
	for _, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, name := range vs.Names {
			if name != nil && name.Name != "_" {
				recordQueryGenSym(pkg, name.Name)
			}
		}
	}
}

func recordQueryGenSym(pkg *pkgIndex, name string) {
	if pkg.queryGenSyms == nil {
		pkg.queryGenSyms = make(map[string]struct{})
	}
	pkg.queryGenSyms[name] = struct{}{}
}

func registerTypeSpecMeta(idx *repoIndex, u *typedUnit, ts *ast.TypeSpec, isTest bool) {
	tn, ok := u.info.Defs[ts.Name].(*types.TypeName)
	if !ok {
		return
	}
	ref := typeRef{pkgPath: normalizePkgPath(u.pkgPath, tn.Pkg()), name: tn.Name()}
	if tv, ok := u.info.Types[ts.Type]; ok && tv.Type != nil {
		if targetRef, ok := extractNamedTypeRef(tv.Type); ok && targetRef != ref {
			idx.definedOrigins[ref] = targetRef
		}
	}
	raw := types.Unalias(tn.Type())
	if raw == nil {
		return
	}
	if iface, isIface := raw.Underlying().(*types.Interface); isIface {
		if !isTest && !iface.Empty() {
			idx.namedInterfaces[ref] = appendUniqueInterface(idx.namedInterfaces[ref], iface)
		}
		return
	}
	if st, isStruct := raw.Underlying().(*types.Struct); isStruct {
		for i := range st.NumFields() {
			f := st.Field(i)
			if f != nil {
				idx.fieldOwners[f.Origin()] = ref
			}
		}
	}
	if !isTest && idx.isInternalPath(ref.pkgPath) {
		if named, ok := raw.(*types.Named); ok {
			idx.namedConcretes[ref] = appendUniqueType(idx.namedConcretes[ref], named)
		}
	}
}

func recordInstantiatedType(idx *repoIndex, t types.Type) {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.TypeArgs() == nil || named.TypeArgs().Len() == 0 {
		return
	}
	obj := named.Obj()
	if obj == nil || obj.Pkg() == nil || !idx.isInternalPath(obj.Pkg().Path()) {
		return
	}
	ref := typeRef{pkgPath: obj.Pkg().Path(), name: obj.Name()}
	if iface, isIface := named.Underlying().(*types.Interface); isIface {
		if !iface.Empty() && len(idx.namedInterfaces[ref]) < 16 {
			idx.namedInterfaces[ref] = appendUniqueInterface(idx.namedInterfaces[ref], iface)
		}
		return
	}
	if len(idx.namedConcretes[ref]) < 16 {
		idx.namedConcretes[ref] = appendUniqueType(idx.namedConcretes[ref], named)
	}
}

func buildPromotedMethodsIndex(idx *repoIndex) {
	seen := make(map[symID]map[string]struct{})
	for ref, concreteTypes := range idx.namedConcretes {
		for _, ct := range concreteTypes {
			recordPromotedForType(idx, ref, ct, seen)
			recordPromotedForType(idx, ref, types.NewPointer(ct), seen)
		}
	}
}

func recordPromotedForType(idx *repoIndex, ref typeRef, t types.Type, seen map[symID]map[string]struct{}) {
	mset := types.NewMethodSet(t)
	typeKey := ref.pkgPath + "." + ref.name + "|" + t.String()
	for i := range mset.Len() {
		sel := mset.At(i)
		if len(sel.Index()) <= 1 {
			continue
		}
		fn, ok := sel.Obj().(*types.Func)
		if !ok {
			continue
		}
		sym, valid := symIDOfFunc(idx, fn)
		if !valid {
			continue
		}
		if seen[sym] == nil {
			seen[sym] = make(map[string]struct{})
		}
		if _, dup := seen[sym][typeKey]; dup {
			continue
		}
		seen[sym][typeKey] = struct{}{}
		idx.promotedByMethod[sym] = append(idx.promotedByMethod[sym], promotedTarget{
			subRef:  ref,
			subType: t,
		})
	}
}

func indexTypedUnitDecls(idx *repoIndex, pkg *pkgIndex, u *typedUnit) {
	if u == nil || u.info == nil {
		return
	}
	for i, file := range u.files {
		rel := u.relPaths[i]
		isFileTest := strings.HasSuffix(rel, "_test.go")
		if u.isTest && !u.isExtTest && !isFileTest {
			continue
		}
		aliases := u.aliases[rel]
		for _, decl := range file.Decls {
			nodes := extractDeclNodes(idx, pkg, u, rel, isFileTest || u.isTest, aliases, decl)
			for _, dn := range nodes {
				pkg.decls = append(pkg.decls, dn)
				registerDeclInRepoIndex(idx, pkg, dn)
			}
		}
	}
}

func extractDeclNodes(
	idx *repoIndex,
	pkg *pkgIndex,
	u *typedUnit,
	rel string,
	isTest bool,
	aliases map[string]string,
	decl ast.Decl,
) []*declNode {
	switch d := decl.(type) {
	case *ast.FuncDecl:
		return []*declNode{buildFuncDeclNode(idx, pkg, u, rel, isTest, aliases, d)}
	case *ast.GenDecl:
		return buildGenDeclNodes(idx, pkg, u, rel, isTest, aliases, d)
	default:
		return nil
	}
}

func newDeclNode(pkgPath, rel string, isTest bool, kind symKind, name, ownerType string, node ast.Node, u *typedUnit) *declNode {
	return &declNode{
		pkgPath:            pkgPath,
		filePath:           rel,
		isTest:             isTest,
		kind:               kind,
		name:               name,
		ownerType:          ownerType,
		exported:           ast.IsExported(name),
		uses:               make(map[symID]struct{}),
		typeRefs:           make(map[typeRef]struct{}),
		qualifiedRefs:      make(map[string]map[string]struct{}),
		unresolvedSelRoots: make(map[string]struct{}),
		identRefs:          make(map[string]struct{}),
		astNode:            node,
		unit:               u,
	}
}

func buildFuncDeclNode(
	idx *repoIndex,
	pkg *pkgIndex,
	u *typedUnit,
	rel string,
	isTest bool,
	aliases map[string]string,
	fn *ast.FuncDecl,
) *declNode {
	name := ""
	if fn.Name != nil {
		name = fn.Name.Name
	}
	kind := symFunc
	owner := ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 {
		kind = symMethod
		owner = receiverBaseTypeName(fn.Recv.List[0].Type)
	} else if name == "init" {
		kind = symInit
	}
	dn := newDeclNode(pkg.importPath, rel, isTest, kind, name, owner, fn, u)
	var fnObj *types.Func
	if fn.Name != nil {
		if fo, ok := u.info.Defs[fn.Name].(*types.Func); ok {
			fnObj = fo
		}
	}
	if kind == symMethod {
		dn.recvUsedInBody = computeMethodRecvUsed(u, fn, fnObj, owner)
	}
	if fnObj != nil {
		registerFuncSignatureSlots(idx, pkg, dn, fnObj)
	}
	walkDeclReferences(idx, pkg, dn, fn, aliases, fnObj)
	return dn
}

func buildGenDeclNodes(
	idx *repoIndex,
	pkg *pkgIndex,
	u *typedUnit,
	rel string,
	isTest bool,
	aliases map[string]string,
	gen *ast.GenDecl,
) []*declNode {
	//exhaustive:ignore
	switch gen.Tok {
	case token.TYPE:
		return buildTypeDeclNodes(idx, pkg, u, rel, isTest, aliases, gen.Specs)
	case token.VAR:
		return buildVarDeclNodes(idx, pkg, u, rel, isTest, aliases, gen.Specs)
	case token.CONST:
		return buildConstDeclNodes(idx, pkg, u, rel, isTest, aliases, gen.Specs)
	default:
		return nil
	}
}

func buildTypeDeclNodes(idx *repoIndex, pkg *pkgIndex, u *typedUnit, rel string, isTest bool, aliases map[string]string, specs []ast.Spec) []*declNode {
	out := make([]*declNode, 0, len(specs))
	for _, spec := range specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok || ts.Name == nil {
			continue
		}
		dn := newDeclNode(pkg.importPath, rel, isTest, symType, ts.Name.Name, "", ts, u)
		if tn, ok := u.info.Defs[ts.Name].(*types.TypeName); ok {
			registerTypeSpecSlots(idx, pkg, dn, tn)
		}
		walkDeclReferences(idx, pkg, dn, ts, aliases, nil)
		out = append(out, dn)
	}
	return out
}

func buildVarDeclNodes(idx *repoIndex, pkg *pkgIndex, u *typedUnit, rel string, isTest bool, aliases map[string]string, specs []ast.Spec) []*declNode {
	var out []*declNode
	for _, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, name := range vs.Names {
			if name == nil {
				continue
			}
			out = append(out, buildSingleVarDeclNode(idx, pkg, u, rel, isTest, aliases, vs, i, name))
		}
	}
	return out
}

func buildSingleVarDeclNode(idx *repoIndex, pkg *pkgIndex, u *typedUnit, rel string, isTest bool, aliases map[string]string, vs *ast.ValueSpec, i int, name *ast.Ident) *declNode {
	dn := newDeclNode(pkg.importPath, rel, isTest, symVar, name.Name, "", vs, u)
	valExpr := valueExprForSpec(vs, i)
	if !isTest {
		if name.Name == "_" {
			dn.hasSideEffect = blankInitExprHasSideEffect(u, rel, valExpr)
		} else {
			dn.hasSideEffect = pkg.sideEffects.varImpure[name.Name]
		}
	}
	if vObj, ok := u.info.Defs[name].(*types.Var); ok && name.Name != "_" {
		sk := idx.slotForVar(u, vObj)
		registerSlotMetaIfIface(idx, pkg, dn, sk, vObj.Type())
		if valExpr != nil {
			recordValueFlowToVar(idx, dn, vObj, valExpr)
		}
	}
	if vs.Type != nil {
		walkDeclReferences(idx, pkg, dn, vs.Type, aliases, nil)
	}
	if valExpr != nil {
		walkDeclReferences(idx, pkg, dn, valExpr, aliases, nil)
	}
	return dn
}

func buildConstDeclNodes(idx *repoIndex, pkg *pkgIndex, u *typedUnit, rel string, isTest bool, aliases map[string]string, specs []ast.Spec) []*declNode {
	var out []*declNode
	var lastType ast.Expr
	var lastValues []ast.Expr
	for _, spec := range specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if vs.Type != nil || len(vs.Values) > 0 {
			lastType = vs.Type
			lastValues = vs.Values
		}
		for i, name := range vs.Names {
			if name == nil {
				continue
			}
			dn := newDeclNode(pkg.importPath, rel, isTest, symConst, name.Name, pkg.constTypes[name.Name], vs, u)
			if lastType != nil {
				walkDeclReferences(idx, pkg, dn, lastType, aliases, nil)
			}
			if i < len(lastValues) {
				walkDeclReferences(idx, pkg, dn, lastValues[i], aliases, nil)
			}
			out = append(out, dn)
		}
	}
	return out
}

func computeMethodRecvUsed(u *typedUnit, fn *ast.FuncDecl, fnObj *types.Func, ownerType string) bool {
	if fn == nil || fn.Body == nil {
		return false
	}
	recvVar, ownerObj := extractRecvObjects(fnObj)
	if recvVar == nil && ownerObj == nil {
		return astMethodRecvUsedFallback(fn, ownerType)
	}
	used := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if used || n == nil {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := u.info.Uses[id]
		if (recvVar != nil && obj == recvVar) || (ownerObj != nil && obj == ownerObj) {
			used = true
			return false
		}
		return true
	})
	return used
}

func extractRecvObjects(fnObj *types.Func) (*types.Var, types.Object) {
	if fnObj == nil {
		return nil, nil
	}
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil, nil
	}
	recvVar := sig.Recv()
	var ownerObj types.Object
	if rt := unwrapPointerAndAlias(recvVar.Type()); rt != nil {
		if named, isNamed := rt.(*types.Named); isNamed {
			ownerObj = named.Origin().Obj()
		}
	}
	return recvVar, ownerObj
}

func astMethodRecvUsedFallback(fn *ast.FuncDecl, ownerType string) bool {
	recvName := ""
	if fn.Recv != nil && len(fn.Recv.List) > 0 && len(fn.Recv.List[0].Names) > 0 {
		recvName = fn.Recv.List[0].Names[0].Name
		if recvName == "_" {
			recvName = ""
		}
	}
	return nodeMentionsNameSkippingKeys(fn.Body, recvName, ownerType)
}

func nodeMentionsNameSkippingKeys(root ast.Node, recvName, ownerType string) bool {
	if root == nil {
		return false
	}
	used := false
	ast.Inspect(root, func(n ast.Node) bool {
		if used || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.SelectorExpr:
			used = nodeMentionsNameSkippingKeys(node.X, recvName, ownerType)
			return false
		case *ast.KeyValueExpr:
			if _, isIdent := node.Key.(*ast.Ident); !isIdent {
				used = nodeMentionsNameSkippingKeys(node.Key, recvName, ownerType)
			}
			if !used {
				used = nodeMentionsNameSkippingKeys(node.Value, recvName, ownerType)
			}
			return false
		case *ast.Ident:
			if (recvName != "" && node.Name == recvName) || (ownerType != "" && node.Name == ownerType) {
				used = true
				return false
			}
		}
		return true
	})
	return used
}

func registerFuncSignatureSlots(idx *repoIndex, pkg *pkgIndex, dn *declNode, fnObj *types.Func) {
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok {
		return
	}
	ownerKey := funcSlotOwner(fnObj)
	pkgPath := normalizePkgPath(dn.pkgPath, fnObj.Pkg())
	if tparams := sig.TypeParams(); tparams != nil {
		for i := range tparams.Len() {
			tp := tparams.At(i)
			sk := slotKey{pkgPath: pkgPath, owner: ownerKey, name: "tp" + strconv.Itoa(i)}
			registerSlotMetaIfIface(idx, pkg, dn, sk, tp.Constraint())
		}
	}
	if params := sig.Params(); params != nil {
		for i := range params.Len() {
			p := params.At(i)
			sk := slotKey{pkgPath: pkgPath, owner: ownerKey, name: "p" + strconv.Itoa(i)}
			idx.varSlotByObj[p] = sk
			registerSlotMetaIfIface(idx, pkg, dn, sk, p.Type())
			// 若参数类型为当前函数/接收者的类型参数 T，则建立 p_i <-> tp_k 关联。
			if tp, ok := unwrapContainerElem(p.Type()).(*types.TypeParam); ok {
				if tpSlot, found := findTypeParamSlot(fnObj, tp, pkgPath); found {
					idx.addSlotToSlot(tpSlot, sk, dn.testOnlyPkg())
					idx.addSlotToSlot(sk, tpSlot, dn.testOnlyPkg())
				}
			}
		}
	}
	if results := sig.Results(); results != nil {
		for i := range results.Len() {
			r := results.At(i)
			sk := slotKey{pkgPath: pkgPath, owner: ownerKey, name: "r" + strconv.Itoa(i)}
			idx.varSlotByObj[r] = sk
			registerSlotMetaIfIface(idx, pkg, dn, sk, r.Type())
		}
	}
}

func registerTypeSpecSlots(idx *repoIndex, pkg *pkgIndex, dn *declNode, tn *types.TypeName) {
	raw := types.Unalias(tn.Type())
	pkgPath := normalizePkgPath(dn.pkgPath, tn.Pkg())
	if named, ok := raw.(*types.Named); ok && named.TypeParams() != nil {
		for i := range named.TypeParams().Len() {
			tp := named.TypeParams().At(i)
			sk := slotKey{pkgPath: pkgPath, owner: "type:" + tn.Name(), name: "tp" + strconv.Itoa(i)}
			registerSlotMetaIfIface(idx, pkg, dn, sk, tp.Constraint())
		}
	}
	if st, ok := raw.Underlying().(*types.Struct); ok {
		for i := range st.NumFields() {
			f := st.Field(i)
			sk := slotKey{pkgPath: pkgPath, owner: "type:" + tn.Name(), name: "f:" + f.Name()}
			idx.varSlotByObj[f.Origin()] = sk
			registerSlotMetaIfIface(idx, pkg, dn, sk, f.Type())
		}
	}
}

func registerSlotMetaIfIface(idx *repoIndex, pkg *pkgIndex, dn *declNode, sk slotKey, t types.Type) {
	if dn.isTest || t == nil {
		return
	}
	elem := unwrapContainerElem(t)
	if elem == nil {
		return
	}
	if tp, ok := elem.(*types.TypeParam); ok {
		elem = types.Unalias(tp.Constraint())
	}
	iface, ok := elem.Underlying().(*types.Interface)
	if !ok || iface.Empty() {
		return
	}
	// 内部命名接口由 namedInterfaces 单独追踪，此处仅为内联/外部/stdlib 接口及泛型约束建 slotMeta。
	if named, isNamed := elem.(*types.Named); isNamed && named.Obj() != nil && named.Obj().Pkg() != nil {
		if idx.isInternalPath(named.Obj().Pkg().Path()) {
			return
		}
	}
	pkg.slots = append(pkg.slots, slotMeta{
		key:         sk,
		pkgPath:     pkg.importPath,
		iface:       iface,
		decl:        dn,
		hasTypeArgs: typeContainsTypeParam(iface, nil),
	})
}

func walkDeclReferences(
	idx *repoIndex,
	pkg *pkgIndex,
	dn *declNode,
	root ast.Node,
	aliases map[string]string,
	enclosingFn *types.Func,
) {
	u := dn.unit
	info := u.info
	selfSym := dn.selfSymID()
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.Ident:
			dn.identRefs[node.Name] = struct{}{}
			if obj := info.Uses[node]; obj != nil {
				recordObjectUse(idx, dn, obj, selfSym)
			}
			if inst, ok := info.Instances[node]; ok {
				recordGenericInstanceEdges(idx, dn, node, inst)
			}
		case *ast.SelectorExpr:
			recordSelectorUse(idx, dn, node, aliases, selfSym)
		case *ast.CompositeLit:
			recordCompositeLitInfo(idx, dn, node)
		case *ast.AssignStmt:
			recordAssignFlow(idx, dn, node)
		case *ast.DeclStmt:
			recordLocalVarDeclFlow(idx, dn, node)
		case *ast.ReturnStmt:
			if enclosingFn != nil {
				recordReturnFlow(idx, dn, enclosingFn, node)
			}
		case *ast.CallExpr:
			recordCallFlow(idx, dn, node)
		case *ast.SendStmt:
			recordSendFlow(idx, dn, node)
		case *ast.RangeStmt:
			recordRangeFlow(idx, dn, node)
		case *ast.TypeAssertExpr:
			recordTypeAssertFlow(idx, dn, node, nil)
		case *ast.TypeSwitchStmt:
			recordTypeSwitchFlow(idx, dn, node)
		case *ast.FuncLit:
			// 闭包内部 ReturnStmt 不应连到外层 enclosingFn 的返回值槽位。
			walkDeclReferences(idx, pkg, dn, node.Type, aliases, nil)
			if node.Body != nil {
				walkDeclReferences(idx, pkg, dn, node.Body, aliases, nil)
			}
			return false
		}
		return true
	})
}

func (dn *declNode) selfSymID() symID {
	return symID{pkgPath: dn.pkgPath, ownerType: dn.ownerType, name: dn.name, kind: dn.kind}
}

func (dn *declNode) testOnlyPkg() string {
	if dn.isTest {
		return dn.pkgPath
	}
	return ""
}

func recordObjectUse(idx *repoIndex, dn *declNode, obj types.Object, selfSym symID) {
	switch o := obj.(type) {
	case *types.TypeName:
		recordTypeNameUse(idx, dn, o, selfSym)
	case *types.Func:
		recordFuncUse(idx, dn, o, selfSym)
	case *types.Var:
		recordVarUse(idx, dn, o, selfSym)
	case *types.Const:
		recordConstUse(dn, o, selfSym)
	}
}

func recordFuncUse(idx *repoIndex, dn *declNode, o *types.Func, selfSym symID) {
	if sym, ok := symIDOfFunc(idx, o); ok && sym != selfSym {
		dn.uses[sym] = struct{}{}
	}
	if o.Pkg() != nil && o.Pkg().Path() != dn.pkgPath {
		addQualRef(dn.qualifiedRefs, o.Pkg().Path(), o.Name())
	}
	if sig, ok := o.Type().(*types.Signature); ok {
		recordTupleTypeHolders(idx, dn, sig.Results())
		recordTupleTypeHolders(idx, dn, sig.Params())
	}
}

func recordVarUse(idx *repoIndex, dn *declNode, o *types.Var, selfSym symID) {
	recordTypeHolderHint(idx, dn, o.Type())
	if o.IsField() {
		orig := o.Origin()
		if owner, ok := idx.fieldOwners[orig]; ok {
			sym := symID{pkgPath: owner.pkgPath, ownerType: owner.name, name: orig.Name(), kind: symField}
			if sym != selfSym {
				dn.uses[sym] = struct{}{}
			}
		}
		return
	}
	if !isPkgGlobalVar(o) {
		return
	}
	p := normalizePkgPath(dn.pkgPath, o.Pkg())
	sym := symID{pkgPath: p, name: o.Name(), kind: symVar}
	if sym != selfSym {
		dn.uses[sym] = struct{}{}
	}
	if p != dn.pkgPath {
		addQualRef(dn.qualifiedRefs, p, o.Name())
	}
}

func recordConstUse(dn *declNode, o *types.Const, selfSym symID) {
	if o.Pkg() == nil {
		return
	}
	p := normalizePkgPath(dn.pkgPath, o.Pkg())
	sym := symID{pkgPath: p, name: o.Name(), kind: symConst}
	if sym != selfSym {
		dn.uses[sym] = struct{}{}
	}
	if p != dn.pkgPath {
		addQualRef(dn.qualifiedRefs, p, o.Name())
	}
}

func recordTypeNameUse(idx *repoIndex, dn *declNode, tn *types.TypeName, selfSym symID) {
	if tn.Pkg() == nil {
		return
	}
	p := normalizePkgPath(dn.pkgPath, tn.Pkg())
	ref := typeRef{pkgPath: p, name: tn.Name()}
	sym := symID{pkgPath: p, name: tn.Name(), kind: symType}
	if sym != selfSym {
		dn.uses[sym] = struct{}{}
	}
	if idx.isInternalPath(p) {
		dn.typeRefs[ref] = struct{}{}
	}
	if p != dn.pkgPath {
		addQualRef(dn.qualifiedRefs, p, tn.Name())
	}
	// Go 1.27 默认开启 gotypesalias=1：同时记录类型别名本身与解别名后的底层命名类型。
	if tn.IsAlias() {
		if targetRef, ok := extractNamedTypeRef(types.Unalias(tn.Type())); ok && idx.isInternalPath(targetRef.pkgPath) {
			targetSym := symID{pkgPath: targetRef.pkgPath, name: targetRef.name, kind: symType}
			if targetSym != selfSym {
				dn.uses[targetSym] = struct{}{}
			}
			dn.typeRefs[targetRef] = struct{}{}
		}
	}
}

func recordSelectorUse(idx *repoIndex, dn *declNode, sel *ast.SelectorExpr, aliases map[string]string, selfSym symID) {
	info := dn.unit.info
	recordSelectorQualifier(dn, info, sel, aliases)
	selection, hasSel := info.Selections[sel]
	if !hasSel || selection == nil {
		recordUnresolvedSelector(idx, dn, info, sel)
		return
	}
	recordObjectUse(idx, dn, selection.Obj(), selfSym)
	recordSelectionEmbeddedHops(idx, dn, selection, sel.Sel.Name, selfSym)
	if selection.Kind() != types.MethodVal && selection.Kind() != types.MethodExpr {
		return
	}
	if recvRef, ok := internalNamedIfaceRef(idx, selection.Recv()); ok {
		ifaceSym := symID{pkgPath: recvRef.pkgPath, ownerType: recvRef.name, name: sel.Sel.Name, kind: symMethod}
		if ifaceSym != selfSym {
			dn.uses[ifaceSym] = struct{}{}
		}
	}
	if sk, ok := idx.exprSlot(dn.unit, sel.X); ok {
		idx.recordSlotMethodCall(sk, sel.Sel.Name, dn)
	}
}

func recordSelectorQualifier(dn *declNode, info *types.Info, sel *ast.SelectorExpr, aliases map[string]string) {
	id, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok {
		return
	}
	if pkgObj, isPkg := info.Uses[id].(*types.PkgName); isPkg {
		addQualRef(dn.qualifiedRefs, pkgObj.Imported().Path(), sel.Sel.Name)
		return
	}
	if info.Uses[id] != nil {
		return
	}
	if target, mapped := aliases[id.Name]; mapped {
		addQualRef(dn.qualifiedRefs, target, sel.Sel.Name)
		return
	}
	dn.unresolvedSelRoots[id.Name] = struct{}{}
}

func recordUnresolvedSelector(idx *repoIndex, dn *declNode, info *types.Info, sel *ast.SelectorExpr) {
	if sel.Sel == nil || info.Uses[sel.Sel] != nil {
		return
	}
	if id, ok := ast.Unparen(sel.X).(*ast.Ident); ok {
		if pkgObj, isPkg := info.Uses[id].(*types.PkgName); isPkg {
			target := pkgObj.Imported().Path()
			if idx.isInternalPath(target) {
				for _, k := range []symKind{symFunc, symType, symVar, symConst} {
					dn.uses[symID{pkgPath: target, name: sel.Sel.Name, kind: k}] = struct{}{}
				}
			}
			return
		}
	}
	idx.unresolvedSels[sel.Sel.Name] = append(idx.unresolvedSels[sel.Sel.Name], dn)
}

func recordSelectionEmbeddedHops(idx *repoIndex, dn *declNode, selection *types.Selection, methName string, selfSym symID) {
	indices := selection.Index()
	if len(indices) <= 1 {
		return
	}
	cur := unwrapPointerAndAlias(selection.Recv())
	for _, fieldIdx := range indices[:len(indices)-1] {
		st, ok := cur.Underlying().(*types.Struct)
		if !ok || fieldIdx < 0 || fieldIdx >= st.NumFields() {
			break
		}
		f := st.Field(fieldIdx)
		orig := f.Origin()
		if owner, hasOwner := idx.fieldOwners[orig]; hasOwner {
			sym := symID{pkgPath: owner.pkgPath, ownerType: owner.name, name: orig.Name(), kind: symField}
			if sym != selfSym {
				dn.uses[sym] = struct{}{}
			}
			// 若经由嵌入接口字段（如 struct { io.Reader }）调用方法，同时挂到该字段槽位上。
			if _, isIface := types.Unalias(f.Type()).Underlying().(*types.Interface); isIface &&
				(selection.Kind() == types.MethodVal || selection.Kind() == types.MethodExpr) {
				fSlot := slotKey{pkgPath: owner.pkgPath, owner: "type:" + owner.name, name: "f:" + orig.Name()}
				idx.recordSlotMethodCall(fSlot, methName, dn)
			}
		}
		cur = unwrapPointerAndAlias(f.Type())
		if cur == nil {
			break
		}
	}
}

func recordCompositeLitInfo(idx *repoIndex, dn *declNode, lit *ast.CompositeLit) {
	if len(lit.Elts) == 0 {
		return
	}
	tv, ok := dn.unit.info.Types[lit]
	if !ok || tv.Type == nil {
		return
	}
	litType := unwrapPointerAndAlias(tv.Type)
	if litType == nil {
		return
	}
	st, isStruct := litType.Underlying().(*types.Struct)
	if isStruct {
		isUnkeyed := false
		for _, elt := range lit.Elts {
			if _, isKV := elt.(*ast.KeyValueExpr); !isKV {
				isUnkeyed = true
				break
			}
		}
		if isUnkeyed {
			markUnkeyedStructLiteral(idx, litType)
		}
		recordStructLitFieldFlows(idx, dn, lit, litType, st)
		return
	}
	// 切片/数组/map 字面量元素流向容器元素接口类型（支持 []I{impl}、map[string]I{"a": impl}）。
	elemType := unwrapContainerElem(litType)
	if elemType == nil {
		return
	}
	for _, elt := range lit.Elts {
		val := elt
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			val = kv.Value
		}
		recordTypeConversionFlow(idx, dn, elemType, val)
	}
}

func markUnkeyedStructLiteral(idx *repoIndex, t types.Type) {
	ref, ok := extractNamedTypeRef(t)
	if !ok {
		return
	}
	cur := ref
	for range maxDefinedOriginHops {
		idx.unkeyedLits[cur] = struct{}{}
		next, hasNext := idx.definedOrigins[cur]
		if !hasNext || next == cur {
			break
		}
		cur = next
	}
}

func (idx *repoIndex) hasUnkeyedLiteral(pkgPath, typeName string) bool {
	_, ok := idx.unkeyedLits[typeRef{pkgPath: pkgPath, name: typeName}]
	return ok
}

func recordStructLitFieldFlows(idx *repoIndex, dn *declNode, lit *ast.CompositeLit, litType types.Type, st *types.Struct) {
	ownerRef, hasOwner := extractNamedTypeRef(litType)
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			id, ok := kv.Key.(*ast.Ident)
			if !ok {
				continue
			}
			fObj, isVar := dn.unit.info.Uses[id].(*types.Var)
			if !isVar || fObj == nil {
				continue
			}
			recordFieldFlow(idx, dn, ownerRef, hasOwner, fObj, kv.Value)
			continue
		}
		if i < st.NumFields() {
			recordFieldFlow(idx, dn, ownerRef, hasOwner, st.Field(i), elt)
		}
	}
}

func recordFieldFlow(idx *repoIndex, dn *declNode, ownerRef typeRef, hasOwner bool, fObj *types.Var, val ast.Expr) {
	orig := fObj.Origin()
	if owner, ok := idx.fieldOwners[orig]; ok {
		sk := slotKey{pkgPath: owner.pkgPath, owner: "type:" + owner.name, name: "f:" + orig.Name()}
		recordValueFlowToSlot(idx, dn, sk, fObj.Type(), val)
		return
	}
	if hasOwner {
		sk := slotKey{pkgPath: ownerRef.pkgPath, owner: "type:" + ownerRef.name, name: "f:" + orig.Name()}
		recordValueFlowToSlot(idx, dn, sk, fObj.Type(), val)
		return
	}
	recordTypeConversionFlow(idx, dn, fObj.Type(), val)
}

func recordAssignFlow(idx *repoIndex, dn *declNode, s *ast.AssignStmt) {
	for i, lhs := range s.Lhs {
		rhs := exprAtMulti(s.Rhs, i)
		if rhs == nil {
			continue
		}
		if len(s.Lhs) > 1 && len(s.Rhs) == 1 {
			recordTupleResultFlow(idx, dn, lhs, s.Rhs[0], i)
			continue
		}
		if lhsSlot, ok := idx.exprSlot(dn.unit, lhs); ok {
			var dstType types.Type
			if tv, has := dn.unit.info.Types[lhs]; has {
				dstType = tv.Type
			} else if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
				if v, ok := dn.unit.info.Defs[id].(*types.Var); ok {
					dstType = v.Type()
				}
			}
			recordValueFlowToSlot(idx, dn, lhsSlot, dstType, rhs)
			continue
		}
		if tv, has := dn.unit.info.Types[lhs]; has && tv.Type != nil {
			recordTypeConversionFlow(idx, dn, tv.Type, rhs)
		}
	}
}

func recordLocalVarDeclFlow(idx *repoIndex, dn *declNode, s *ast.DeclStmt) {
	gen, ok := s.Decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR {
		return
	}
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, name := range vs.Names {
			if name == nil || name.Name == "_" {
				continue
			}
			vObj, ok := dn.unit.info.Defs[name].(*types.Var)
			if !ok {
				continue
			}
			rhs := valueExprForSpec(vs, i)
			if rhs == nil {
				continue
			}
			if len(vs.Names) > 1 && len(vs.Values) == 1 {
				recordTupleResultFlow(idx, dn, name, vs.Values[0], i)
				continue
			}
			recordValueFlowToVar(idx, dn, vObj, rhs)
		}
	}
}

func recordTupleResultFlow(idx *repoIndex, dn *declNode, lhs, rhs ast.Expr, idxPos int) {
	lhsSlot, hasLHS := idx.exprSlot(dn.unit, lhs)
	if !hasLHS {
		return
	}
	if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok {
		if callee := resolvedCallFunc(dn.unit, call); callee != nil {
			rSlot := slotKey{
				pkgPath: normalizePkgPath(dn.pkgPath, callee.Pkg()),
				owner:   funcSlotOwner(callee),
				name:    "r" + strconv.Itoa(idxPos),
			}
			idx.addSlotToSlot(rSlot, lhsSlot, dn.testOnlyPkg())
		}
	}
	if ta, ok := ast.Unparen(rhs).(*ast.TypeAssertExpr); ok && idxPos == 0 {
		recordTypeAssertFlow(idx, dn, ta, &lhsSlot)
	}
	if ix, ok := ast.Unparen(rhs).(*ast.IndexExpr); ok && idxPos == 0 {
		if xSlot, ok := idx.exprSlot(dn.unit, ix.X); ok {
			idx.addSlotToSlot(xSlot, lhsSlot, dn.testOnlyPkg())
		}
	}
	if un, ok := ast.Unparen(rhs).(*ast.UnaryExpr); ok && un.Op == token.ARROW && idxPos == 0 {
		if xSlot, ok := idx.exprSlot(dn.unit, un.X); ok {
			idx.addSlotToSlot(xSlot, lhsSlot, dn.testOnlyPkg())
		}
	}
}

func recordReturnFlow(idx *repoIndex, dn *declNode, enclosingFn *types.Func, ret *ast.ReturnStmt) {
	sig, ok := enclosingFn.Type().(*types.Signature)
	if !ok || sig.Results() == nil || len(ret.Results) == 0 {
		return
	}
	ownerKey := funcSlotOwner(enclosingFn)
	pkgPath := normalizePkgPath(dn.pkgPath, enclosingFn.Pkg())
	if len(ret.Results) == 1 && sig.Results().Len() > 1 {
		if call, ok := ast.Unparen(ret.Results[0]).(*ast.CallExpr); ok {
			if callee := resolvedCallFunc(dn.unit, call); callee != nil {
				cPkg := normalizePkgPath(dn.pkgPath, callee.Pkg())
				cOwner := funcSlotOwner(callee)
				for i := range sig.Results().Len() {
					src := slotKey{pkgPath: cPkg, owner: cOwner, name: "r" + strconv.Itoa(i)}
					dst := slotKey{pkgPath: pkgPath, owner: ownerKey, name: "r" + strconv.Itoa(i)}
					idx.addSlotToSlot(src, dst, dn.testOnlyPkg())
				}
			}
		}
		return
	}
	for i, expr := range ret.Results {
		if i >= sig.Results().Len() {
			break
		}
		rSlot := slotKey{pkgPath: pkgPath, owner: ownerKey, name: "r" + strconv.Itoa(i)}
		recordValueFlowToSlot(idx, dn, rSlot, sig.Results().At(i).Type(), expr)
	}
}

func recordCallFlow(idx *repoIndex, dn *declNode, call *ast.CallExpr) {
	info := dn.unit.info
	if tv, ok := info.Types[call.Fun]; ok && tv.IsType() {
		if len(call.Args) == 1 {
			recordTypeConversionFlow(idx, dn, tv.Type, call.Args[0])
		}
		return
	}
	if tryRecordAppendFlow(idx, dn, call) {
		return
	}
	callee := resolvedCallFunc(dn.unit, call)
	sig := resolveCallSignature(info, call, callee)
	if sig == nil || sig.Params() == nil || sig.Params().Len() == 0 {
		return
	}
	recordCallArgFlows(idx, dn, call, callee, sig)
}

func tryRecordAppendFlow(idx *repoIndex, dn *declNode, call *ast.CallExpr) bool {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if !ok {
		return false
	}
	b, isB := dn.unit.info.Uses[id].(*types.Builtin)
	if !isB || b.Name() != "append" || len(call.Args) < 2 {
		return false
	}
	if dstSlot, has := idx.exprSlot(dn.unit, call.Args[0]); has {
		var dstType types.Type
		if tv, hasTV := dn.unit.info.Types[call.Args[0]]; hasTV {
			dstType = tv.Type
		}
		for _, arg := range call.Args[1:] {
			recordValueFlowToSlot(idx, dn, dstSlot, dstType, arg)
		}
	}
	return true
}

func resolveCallSignature(info *types.Info, call *ast.CallExpr, callee *types.Func) *types.Signature {
	if tv, ok := info.Types[call.Fun]; ok && tv.Type != nil {
		if s, isSig := types.Unalias(tv.Type).Underlying().(*types.Signature); isSig {
			return s
		}
	}
	if callee != nil {
		if s, isSig := callee.Type().(*types.Signature); isSig {
			return s
		}
	}
	return nil
}

func recordCallArgFlows(idx *repoIndex, dn *declNode, call *ast.CallExpr, callee *types.Func, sig *types.Signature) {
	isBoxStore := isExternalAnyBoxFunc(callee)
	nParams := sig.Params().Len()
	for i, arg := range call.Args {
		pIdx := i
		if pIdx >= nParams {
			if !sig.Variadic() {
				break
			}
			pIdx = nParams - 1
		}
		paramType := sig.Params().At(pIdx).Type()
		if sig.Variadic() && pIdx == nParams-1 && !call.Ellipsis.IsValid() {
			if sl, ok := types.Unalias(paramType).(*types.Slice); ok {
				paramType = sl.Elem()
			}
		}
		if callee != nil && callee.Pkg() != nil && idx.isInternalPath(callee.Pkg().Path()) {
			pSlot := slotKey{pkgPath: callee.Pkg().Path(), owner: funcSlotOwner(callee), name: "p" + strconv.Itoa(pIdx)}
			recordValueFlowToSlot(idx, dn, pSlot, paramType, arg)
			continue
		}
		recordTypeConversionFlow(idx, dn, paramType, arg)
		if isBoxStore {
			recordAnyBoxFromExpr(idx, dn, arg)
		}
	}
}

func isExternalAnyBoxFunc(callee *types.Func) bool {
	if callee == nil || callee.Pkg() == nil {
		return false
	}
	p := callee.Pkg().Path()
	n := callee.Name()
	return (p == "context" && n == "WithValue") ||
		(p == "sync" && (n == "Store" || n == "LoadOrStore" || n == "Swap")) ||
		(p == "sync/atomic" && (n == "Store" || n == "Swap"))
}

func recordSendFlow(idx *repoIndex, dn *declNode, s *ast.SendStmt) {
	if chSlot, ok := idx.exprSlot(dn.unit, s.Chan); ok {
		var dstType types.Type
		if tv, has := dn.unit.info.Types[s.Chan]; has {
			dstType = tv.Type
		}
		recordValueFlowToSlot(idx, dn, chSlot, dstType, s.Value)
	}
}

func recordRangeFlow(idx *repoIndex, dn *declNode, s *ast.RangeStmt) {
	xSlot, hasX := idx.exprSlot(dn.unit, s.X)
	if !hasX {
		return
	}
	if s.Value != nil {
		if vSlot, ok := idx.exprSlot(dn.unit, s.Value); ok {
			idx.addSlotToSlot(xSlot, vSlot, dn.testOnlyPkg())
		}
	}
	if s.Key != nil {
		if kSlot, ok := idx.exprSlot(dn.unit, s.Key); ok {
			idx.addSlotToSlot(xSlot, kSlot, dn.testOnlyPkg())
		}
	}
}

func recordTypeAssertFlow(idx *repoIndex, dn *declNode, ta *ast.TypeAssertExpr, dstSlot *slotKey) {
	if ta.Type == nil {
		return
	}
	tv, ok := dn.unit.info.Types[ta.Type]
	if !ok || tv.Type == nil {
		return
	}
	dstType := types.Unalias(tv.Type)
	iface, isIface := dstType.Underlying().(*types.Interface)
	if !isIface || iface.Empty() {
		return
	}
	var namedRef typeRef
	if named, isNamed := dstType.(*types.Named); isNamed && named.Obj() != nil && named.Obj().Pkg() != nil {
		if idx.isInternalPath(named.Obj().Pkg().Path()) {
			namedRef = typeRef{pkgPath: named.Obj().Pkg().Path(), name: named.Obj().Name()}
		}
	}
	xSlot, hasX := idx.exprSlot(dn.unit, ta.X)
	if hasX {
		if namedRef.name != "" {
			idx.addSlotToIface(xSlot, namedRef, dn.testOnlyPkg())
		}
		if dstSlot != nil {
			idx.addSlotToSlot(xSlot, *dstSlot, dn.testOnlyPkg())
		}
		return
	}
	var sk slotKey
	if dstSlot != nil {
		sk = *dstSlot
	}
	idx.assertedIfaces = append(idx.assertedIfaces, assertedIface{
		iface:       iface,
		named:       namedRef,
		slot:        sk,
		pkgPath:     dn.pkgPath,
		testOnlyPkg: dn.testOnlyPkg(),
		decl:        dn,
	})
}

func recordTypeSwitchFlow(idx *repoIndex, dn *declNode, s *ast.TypeSwitchStmt) {
	srcExpr := typeSwitchSourceExpr(s)
	if srcExpr == nil || s.Body == nil {
		return
	}
	xSlot, hasX := idx.exprSlot(dn.unit, srcExpr)
	for _, st := range s.Body.List {
		cc, ok := st.(*ast.CaseClause)
		if !ok {
			continue
		}
		recordTypeSwitchCaseClause(idx, dn, cc, xSlot, hasX)
	}
}

func typeSwitchSourceExpr(s *ast.TypeSwitchStmt) ast.Expr {
	switch a := s.Assign.(type) {
	case *ast.AssignStmt:
		if len(a.Rhs) == 1 {
			if ta, ok := ast.Unparen(a.Rhs[0]).(*ast.TypeAssertExpr); ok {
				return ta.X
			}
		}
	case *ast.ExprStmt:
		if ta, ok := ast.Unparen(a.X).(*ast.TypeAssertExpr); ok {
			return ta.X
		}
	}
	return nil
}

func recordTypeSwitchCaseClause(idx *repoIndex, dn *declNode, cc *ast.CaseClause, xSlot slotKey, hasX bool) {
	var caseSlot slotKey
	hasCaseSlot := false
	if v, ok := dn.unit.info.Implicits[cc].(*types.Var); ok {
		caseSlot = idx.slotForVar(dn.unit, v)
		hasCaseSlot = true
	}
	for _, expr := range cc.List {
		tv, ok := dn.unit.info.Types[expr]
		if !ok || tv.Type == nil {
			continue
		}
		dstType := types.Unalias(tv.Type)
		iface, isIface := dstType.Underlying().(*types.Interface)
		if !isIface || iface.Empty() {
			continue
		}
		namedRef, _ := internalNamedIfaceRef(idx, dstType)
		if hasX {
			if namedRef.name != "" {
				idx.addSlotToIface(xSlot, namedRef, dn.testOnlyPkg())
			}
			if hasCaseSlot {
				idx.addSlotToSlot(xSlot, caseSlot, dn.testOnlyPkg())
			}
			continue
		}
		idx.assertedIfaces = append(idx.assertedIfaces, assertedIface{
			iface:       iface,
			named:       namedRef,
			slot:        caseSlot,
			pkgPath:     dn.pkgPath,
			testOnlyPkg: dn.testOnlyPkg(),
			decl:        dn,
		})
	}
}

func recordGenericInstanceEdges(idx *repoIndex, dn *declNode, id *ast.Ident, inst types.Instance) {
	if inst.TypeArgs == nil || inst.TypeArgs.Len() == 0 {
		return
	}
	obj := dn.unit.info.Uses[id]
	if obj == nil || obj.Pkg() == nil || !idx.isInternalPath(obj.Pkg().Path()) {
		return
	}
	pkgPath := obj.Pkg().Path()
	var ownerKey string
	var tparams *types.TypeParamList
	switch o := obj.(type) {
	case *types.Func:
		orig := o.Origin()
		sig, ok := orig.Type().(*types.Signature)
		if !ok {
			return
		}
		ownerKey = funcSlotOwner(orig)
		tparams = sig.TypeParams()
	case *types.TypeName:
		named, ok := types.Unalias(o.Type()).(*types.Named)
		if !ok {
			return
		}
		ownerKey = "type:" + o.Name()
		tparams = named.TypeParams()
	default:
		return
	}
	if tparams == nil {
		return
	}
	for i := 0; i < inst.TypeArgs.Len() && i < tparams.Len(); i++ {
		argType := inst.TypeArgs.At(i)
		constraintType := tparams.At(i).Constraint()
		tpSlot := slotKey{pkgPath: pkgPath, owner: ownerKey, name: "tp" + strconv.Itoa(i)}
		recordTypeToSlotAndIface(idx, dn, tpSlot, constraintType, argType)
	}
}

func recordValueFlowToVar(idx *repoIndex, dn *declNode, vObj *types.Var, val ast.Expr) {
	sk := idx.slotForVar(dn.unit, vObj)
	recordValueFlowToSlot(idx, dn, sk, vObj.Type(), val)
}

func recordValueFlowToSlot(idx *repoIndex, dn *declNode, dstSlot slotKey, dstType types.Type, val ast.Expr) {
	if val == nil {
		return
	}
	if srcSlot, ok := idx.exprSlot(dn.unit, val); ok && srcSlot != dstSlot {
		idx.addSlotToSlot(srcSlot, dstSlot, dn.testOnlyPkg())
	}
	if ta, ok := ast.Unparen(val).(*ast.TypeAssertExpr); ok {
		recordTypeAssertFlow(idx, dn, ta, &dstSlot)
	}
	// 容器字面量元素 []I{impl} 赋值到 dstSlot 时，同时把每个元素直接连到 dstSlot。
	if lit, ok := ast.Unparen(val).(*ast.CompositeLit); ok {
		if tv, has := dn.unit.info.Types[lit]; has && tv.Type != nil {
			switch types.Unalias(tv.Type).Underlying().(type) {
			case *types.Slice, *types.Array, *types.Map:
				for _, elt := range lit.Elts {
					e := elt
					if kv, isKV := elt.(*ast.KeyValueExpr); isKV {
						e = kv.Value
					}
					recordValueFlowToSlot(idx, dn, dstSlot, unwrapContainerElem(dstType), e)
				}
			}
		}
	}
	if tv, ok := dn.unit.info.Types[val]; ok && tv.Type != nil {
		recordTypeToSlotAndIface(idx, dn, dstSlot, dstType, tv.Type)
	}
}

func recordTypeConversionFlow(idx *repoIndex, dn *declNode, dstType types.Type, val ast.Expr) {
	if val == nil || dstType == nil {
		return
	}
	if tv, ok := dn.unit.info.Types[val]; ok && tv.Type != nil {
		recordTypeToIfaceOnly(idx, dn, dstType, tv.Type)
	}
	if srcSlot, ok := idx.exprSlot(dn.unit, val); ok {
		if dstRef, ok := internalNamedIfaceRef(idx, dstType); ok {
			idx.addSlotToIface(srcSlot, dstRef, dn.testOnlyPkg())
		}
	}
}

func recordTypeToSlotAndIface(idx *repoIndex, dn *declNode, dstSlot slotKey, dstType, srcType types.Type) {
	srcElem := unwrapContainerElemPreservePtr(srcType)
	if srcElem == nil {
		return
	}
	srcRef, hasSrcRef := extractNamedTypeRef(srcElem)
	if hasSrcRef && idx.isInternalPath(srcRef.pkgPath) {
		if isInterfaceType(srcElem) {
			idx.addSlotFromIface(srcRef, dstSlot, dn.testOnlyPkg(), srcElem)
		} else {
			idx.addSlotFromConcrete(srcRef, dstSlot, dn.testOnlyPkg(), srcElem)
			forwardEmbeddedIfaceFieldSlots(idx, srcRef, srcElem, &dstSlot, nil, dn.testOnlyPkg())
		}
	}
	if dstType != nil {
		recordTypeToIfaceOnly(idx, dn, dstType, srcElem)
	}
}

func recordTypeToIfaceOnly(idx *repoIndex, dn *declNode, dstType, srcType types.Type) {
	dstRef, isDstIface := internalNamedIfaceRef(idx, dstType)
	if !isDstIface {
		return
	}
	srcElem := unwrapContainerElemPreservePtr(srcType)
	srcRef, hasSrcRef := extractNamedTypeRef(srcElem)
	if !hasSrcRef || !idx.isInternalPath(srcRef.pkgPath) || srcRef == dstRef {
		return
	}
	if isInterfaceType(srcElem) {
		idx.addIfaceToIface(srcRef, dstRef, dn.testOnlyPkg(), srcElem)
		return
	}
	idx.addIfaceImpl(srcRef, dstRef, dn.testOnlyPkg(), srcElem)
	forwardEmbeddedIfaceFieldSlots(idx, srcRef, srcElem, nil, &dstRef, dn.testOnlyPkg())
}

// forwardEmbeddedIfaceFieldSlots 在结构体嵌入接口字段（如 type Wrap struct { io.Reader }）并流向目标槽位/接口时，
// 将 Wrap.Reader 槽位一并转发，保证 Use(Wrap{Reader: myReader}) 端到端贯通。
func forwardEmbeddedIfaceFieldSlots(idx *repoIndex, srcRef typeRef, srcElem types.Type, dstSlot *slotKey, dstIface *typeRef, testPkg string) {
	base := unwrapPointerAndAlias(srcElem)
	if base == nil {
		return
	}
	st, ok := base.Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i := range st.NumFields() {
		f := st.Field(i)
		if f == nil || !f.Embedded() || !isInterfaceType(f.Type()) {
			continue
		}
		fSlot := slotKey{pkgPath: srcRef.pkgPath, owner: "type:" + srcRef.name, name: "f:" + f.Name()}
		if dstSlot != nil && fSlot != *dstSlot {
			idx.addSlotToSlot(fSlot, *dstSlot, testPkg)
		}
		if dstIface != nil {
			idx.addSlotToIface(fSlot, *dstIface, testPkg)
		}
	}
}

func recordAnyBoxFromExpr(idx *repoIndex, dn *declNode, expr ast.Expr) {
	tv, ok := dn.unit.info.Types[expr]
	if !ok || tv.Type == nil {
		return
	}
	srcElem := unwrapContainerElemPreservePtr(tv.Type)
	srcRef, has := extractNamedTypeRef(srcElem)
	if !has || !idx.isInternalPath(srcRef.pkgPath) || isInterfaceType(srcElem) {
		return
	}
	idx.boxedToAny[srcRef] = append(idx.boxedToAny[srcRef], anyBoxEdge{
		testOnlyPkg: dn.testOnlyPkg(),
		srcType:     srcElem,
	})
}

func (idx *repoIndex) slotForVar(u *typedUnit, v *types.Var) slotKey {
	if v == nil {
		return slotKey{}
	}
	orig := v.Origin()
	if existing, ok := idx.varSlotByObj[orig]; ok {
		return existing
	}
	if orig.IsField() {
		if owner, ok := idx.fieldOwners[orig]; ok {
			sk := slotKey{pkgPath: owner.pkgPath, owner: "type:" + owner.name, name: "f:" + orig.Name()}
			idx.varSlotByObj[orig] = sk
			return sk
		}
	}
	if isPkgGlobalVar(orig) {
		sk := slotKey{pkgPath: normalizePkgPath(u.pkgPath, orig.Pkg()), owner: "$pkg", name: "v:" + orig.Name()}
		idx.varSlotByObj[orig] = sk
		return sk
	}
	sk := slotKey{
		pkgPath: u.pkgPath,
		owner:   "$u" + strconv.Itoa(u.id),
		name:    "l@" + strconv.Itoa(int(orig.Pos())),
	}
	idx.varSlotByObj[orig] = sk
	return sk
}

func (idx *repoIndex) exprSlot(u *typedUnit, expr ast.Expr) (slotKey, bool) {
	if expr == nil {
		return slotKey{}, false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return idx.identSlot(u, e)
	case *ast.SelectorExpr:
		return idx.selectorSlot(u, e)
	case *ast.IndexExpr:
		return idx.exprSlot(u, e.X)
	case *ast.SliceExpr:
		return idx.exprSlot(u, e.X)
	case *ast.StarExpr:
		return idx.exprSlot(u, e.X)
	case *ast.TypeAssertExpr:
		return idx.exprSlot(u, e.X)
	case *ast.UnaryExpr:
		if e.Op == token.ARROW || e.Op == token.AND {
			return idx.exprSlot(u, e.X)
		}
	case *ast.CallExpr:
		return idx.callExprSlot(u, e)
	}
	return slotKey{}, false
}

func (idx *repoIndex) identSlot(u *typedUnit, e *ast.Ident) (slotKey, bool) {
	if e.Name == "_" {
		return slotKey{}, false
	}
	if v, ok := u.info.Uses[e].(*types.Var); ok {
		return idx.slotForVar(u, v), true
	}
	if v, ok := u.info.Defs[e].(*types.Var); ok {
		return idx.slotForVar(u, v), true
	}
	return slotKey{}, false
}

func (idx *repoIndex) selectorSlot(u *typedUnit, e *ast.SelectorExpr) (slotKey, bool) {
	if sel := u.info.Selections[e]; sel != nil && sel.Kind() == types.FieldVal {
		if v, ok := sel.Obj().(*types.Var); ok {
			return idx.slotForVar(u, v), true
		}
	}
	if v, ok := u.info.Uses[e.Sel].(*types.Var); ok && isPkgGlobalVar(v) {
		return idx.slotForVar(u, v), true
	}
	return slotKey{}, false
}

func (idx *repoIndex) callExprSlot(u *typedUnit, e *ast.CallExpr) (slotKey, bool) {
	if tv, ok := u.info.Types[e.Fun]; ok && tv.IsType() && len(e.Args) == 1 {
		return idx.exprSlot(u, e.Args[0])
	}
	if callee := resolvedCallFunc(u, e); callee != nil && callee.Pkg() != nil && idx.isInternalPath(callee.Pkg().Path()) {
		return slotKey{pkgPath: callee.Pkg().Path(), owner: funcSlotOwner(callee), name: "r0"}, true
	}
	return slotKey{}, false
}

func resolvedCallFunc(u *typedUnit, call *ast.CallExpr) *types.Func {
	if call == nil || call.Fun == nil {
		return nil
	}
	target := unwrapCallTarget(call.Fun)
	switch f := target.(type) {
	case *ast.Ident:
		if fn, ok := u.info.Uses[f].(*types.Func); ok {
			return fn.Origin()
		}
	case *ast.SelectorExpr:
		if sel := u.info.Selections[f]; sel != nil {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return fn.Origin()
			}
		}
		if fn, ok := u.info.Uses[f.Sel].(*types.Func); ok {
			return fn.Origin()
		}
	}
	return nil
}

func registerDeclInRepoIndex(idx *repoIndex, pkg *pkgIndex, dn *declNode) {
	for sym := range dn.uses {
		idx.declsByUse[sym] = append(idx.declsByUse[sym], dn)
	}
	for ref := range dn.typeRefs {
		idx.declsByTypeRef[ref] = append(idx.declsByTypeRef[ref], dn)
		if !dn.isTest {
			if len(idx.namedInterfaces[ref]) > 0 {
				if idx.pkgIfaceRefs[pkg.importPath] == nil {
					idx.pkgIfaceRefs[pkg.importPath] = make(map[typeRef]struct{})
				}
				idx.pkgIfaceRefs[pkg.importPath][ref] = struct{}{}
			} else if len(idx.namedConcretes[ref]) > 0 {
				if idx.typeHoldersDirect[ref] == nil {
					idx.typeHoldersDirect[ref] = make(map[string]struct{})
				}
				idx.typeHoldersDirect[ref][pkg.importPath] = struct{}{}
			}
		}
	}
	if dn.kind == symMethod && dn.ownerType != "" {
		ownerRef := typeRef{pkgPath: dn.pkgPath, name: dn.ownerType}
		idx.methodsByOwner[ownerRef] = append(idx.methodsByOwner[ownerRef], dn)
	}
}

// buildQueryGenFieldMap 为 internal/dao/query/gen.go 构建“单表符号 -> Query.<Table> 字段名”的防火墙映射。
func buildQueryGenFieldMap(idx *repoIndex, pkg *pkgIndex) {
	pkg.queryGenFieldMap = make(map[symID][]string)
	for _, dn := range pkg.decls {
		if dn.isTest || !isQueryGenFile(pkg.importPath, dn.filePath) {
			continue
		}
		if dn.kind == symType && dn.name == "Query" {
			mapQueryStructFieldSyms(idx, pkg, dn)
			continue
		}
		mapQueryLitFieldSyms(idx, pkg, dn)
	}
}

func addQueryGenFieldMapping(pkg *pkgIndex, sym symID, fieldName string) {
	if sym.pkgPath != pkg.importPath || fieldName == "" || pkg.isQueryGenSym(sym) {
		return
	}
	pkg.queryGenFieldMap[sym] = appendUniqueStr(pkg.queryGenFieldMap[sym], fieldName)
}

func mapQueryStructFieldSyms(idx *repoIndex, pkg *pkgIndex, dn *declNode) {
	ts, ok := dn.astNode.(*ast.TypeSpec)
	if !ok {
		return
	}
	st, ok := ts.Type.(*ast.StructType)
	if !ok || st.Fields == nil {
		return
	}
	for _, field := range st.Fields.List {
		for _, name := range field.Names {
			if name == nil || !ast.IsExported(name.Name) {
				continue
			}
			for _, sym := range collectExprSyms(idx, dn.unit, field.Type) {
				addQueryGenFieldMapping(pkg, sym, name.Name)
			}
		}
	}
}

func mapQueryLitFieldSyms(idx *repoIndex, pkg *pkgIndex, dn *declNode) {
	ast.Inspect(dn.astNode, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		id, ok := kv.Key.(*ast.Ident)
		if !ok || !ast.IsExported(id.Name) {
			return true
		}
		fObj, ok := dn.unit.info.Uses[id].(*types.Var)
		if !ok || !fObj.IsField() {
			return true
		}
		owner, ok := idx.fieldOwners[fObj.Origin()]
		if !ok || owner.pkgPath != pkg.importPath || owner.name != "Query" {
			return true
		}
		for _, sym := range collectExprSyms(idx, dn.unit, kv.Value) {
			addQueryGenFieldMapping(pkg, sym, id.Name)
		}
		return true
	})
}

func collectExprSyms(idx *repoIndex, u *typedUnit, node ast.Node) []symID {
	var out []symID
	seen := make(map[symID]struct{})
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := u.info.Uses[id]
		if obj == nil {
			return true
		}
		var sym symID
		var valid bool
		switch o := obj.(type) {
		case *types.TypeName:
			if o.Pkg() != nil {
				sym = symID{pkgPath: o.Pkg().Path(), name: o.Name(), kind: symType}
				valid = true
			}
		case *types.Func:
			sym, valid = symIDOfFunc(idx, o)
		case *types.Var:
			if isPkgGlobalVar(o) {
				sym = symID{pkgPath: o.Pkg().Path(), name: o.Name(), kind: symVar}
				valid = true
			}
		}
		if valid {
			if _, dup := seen[sym]; !dup {
				seen[sym] = struct{}{}
				out = append(out, sym)
			}
		}
		return true
	})
	return out
}

func (p *pkgIndex) isQueryGenSym(sym symID) bool {
	if p == nil || len(p.queryGenSyms) == 0 {
		return false
	}
	if sym.kind == symMethod {
		_, ok := p.queryGenSyms[sym.ownerType+"."+sym.name]
		return ok
	}
	if sym.kind == symField {
		_, ok := p.queryGenSyms[sym.ownerType]
		return ok
	}
	_, ok := p.queryGenSyms[sym.name]
	return ok
}

func (idx *repoIndex) addIfaceImpl(src, dst typeRef, testPkg string, srcType types.Type) {
	idx.ifaceImplEdges[src] = append(idx.ifaceImplEdges[src], ifaceEdge{dst: dst, testOnlyPkg: testPkg, srcType: srcType})
}

func (idx *repoIndex) addIfaceToIface(src, dst typeRef, testPkg string, srcType types.Type) {
	idx.ifaceToIfaceEdges[src] = append(idx.ifaceToIfaceEdges[src], ifaceEdge{dst: dst, testOnlyPkg: testPkg, srcType: srcType})
}

func (idx *repoIndex) addSlotFromConcrete(src typeRef, dst slotKey, testPkg string, srcType types.Type) {
	idx.slotFromConcrete[src] = append(idx.slotFromConcrete[src], slotEdge{dst: dst, testOnlyPkg: testPkg, srcType: srcType})
}

func (idx *repoIndex) addSlotFromIface(src typeRef, dst slotKey, testPkg string, srcType types.Type) {
	idx.slotFromIface[src] = append(idx.slotFromIface[src], slotEdge{dst: dst, testOnlyPkg: testPkg, srcType: srcType})
}

func (idx *repoIndex) addSlotToSlot(src, dst slotKey, testPkg string) {
	idx.slotToSlot[src] = append(idx.slotToSlot[src], slotEdge{dst: dst, testOnlyPkg: testPkg})
}

func (idx *repoIndex) addSlotToIface(src slotKey, dst typeRef, testPkg string) {
	idx.slotToIface[src] = append(idx.slotToIface[src], ifaceEdge{dst: dst, testOnlyPkg: testPkg})
}

func (idx *repoIndex) recordSlotMethodCall(sk slotKey, methName string, dn *declNode) {
	byMeth := idx.slotMethodCalls[sk]
	if byMeth == nil {
		byMeth = make(map[string][]*declNode)
		idx.slotMethodCalls[sk] = byMeth
	}
	byMeth[methName] = append(byMeth[methName], dn)
}

func symIDOfFunc(idx *repoIndex, fn *types.Func) (symID, bool) {
	if fn == nil {
		return symID{}, false
	}
	orig := fn.Origin()
	sig, ok := orig.Type().(*types.Signature)
	if !ok {
		return symID{}, false
	}
	if orig.Pkg() == nil {
		// 内建 error.Error
		if orig.Name() == "Error" {
			return symID{pkgPath: "", ownerType: "error", name: "Error", kind: symMethod}, true
		}
		return symID{}, false
	}
	pkgPath := orig.Pkg().Path()
	if strings.HasSuffix(pkgPath, "_test") {
		base := strings.TrimSuffix(pkgPath, "_test")
		if _, exists := idx.packages[base]; exists {
			pkgPath = base
		}
	}
	if sig.Recv() != nil {
		recvRef, ok := extractNamedTypeRef(sig.Recv().Type())
		if !ok {
			return symID{}, false
		}
		return symID{pkgPath: recvRef.pkgPath, ownerType: recvRef.name, name: orig.Name(), kind: symMethod}, true
	}
	return symID{pkgPath: pkgPath, name: orig.Name(), kind: symFunc}, true
}

func funcSlotOwner(fn *types.Func) string {
	orig := fn.Origin()
	sig, ok := orig.Type().(*types.Signature)
	if ok && sig.Recv() != nil {
		if ref, hasRef := extractNamedTypeRef(sig.Recv().Type()); hasRef {
			return ref.name + "." + orig.Name()
		}
	}
	return orig.Name()
}

func findTypeParamSlot(fnObj *types.Func, tp *types.TypeParam, pkgPath string) (slotKey, bool) {
	sig, ok := fnObj.Type().(*types.Signature)
	if !ok {
		return slotKey{}, false
	}
	if tps := sig.TypeParams(); tps != nil {
		for i := range tps.Len() {
			if tps.At(i) == tp {
				return slotKey{pkgPath: pkgPath, owner: funcSlotOwner(fnObj), name: "tp" + strconv.Itoa(i)}, true
			}
		}
	}
	if rtps := sig.RecvTypeParams(); rtps != nil && sig.Recv() != nil {
		if ref, ok := extractNamedTypeRef(sig.Recv().Type()); ok {
			for i := range rtps.Len() {
				if rtps.At(i) == tp {
					return slotKey{pkgPath: ref.pkgPath, owner: "type:" + ref.name, name: "tp" + strconv.Itoa(i)}, true
				}
			}
		}
	}
	return slotKey{}, false
}

func normalizePkgPath(fallback string, pkg *types.Package) string {
	if pkg == nil {
		return fallback
	}
	p := pkg.Path()
	if strings.HasSuffix(p, "_test") && strings.TrimSuffix(p, "_test") == fallback {
		return fallback
	}
	return p
}

func extractNamedTypeRef(t types.Type) (typeRef, bool) {
	t = unwrapPointerAndAlias(t)
	if t == nil {
		return typeRef{}, false
	}
	named, ok := t.(*types.Named)
	if !ok {
		return typeRef{}, false
	}
	obj := named.Origin().Obj()
	if obj == nil {
		return typeRef{}, false
	}
	if obj.Pkg() == nil {
		return typeRef{pkgPath: "", name: obj.Name()}, true
	}
	return typeRef{pkgPath: obj.Pkg().Path(), name: obj.Name()}, true
}

func samePkgNamedTypeName(t types.Type, pkgPath string) string {
	ref, ok := extractNamedTypeRef(t)
	if !ok || ref.pkgPath != pkgPath {
		return ""
	}
	return ref.name
}

func unwrapPointerAndAlias(t types.Type) types.Type {
	for t != nil {
		t = types.Unalias(t)
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
			continue
		}
		return t
	}
	return nil
}

func unwrapContainerElem(t types.Type) types.Type {
	for range 6 {
		if t == nil {
			return nil
		}
		t = types.Unalias(t)
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
		case *types.Slice:
			t = u.Elem()
		case *types.Array:
			t = u.Elem()
		case *types.Map:
			t = u.Elem()
		case *types.Chan:
			t = u.Elem()
		default:
			return t
		}
	}
	return t
}

func unwrapContainerElemPreservePtr(t types.Type) types.Type {
	for range 6 {
		if t == nil {
			return nil
		}
		t = types.Unalias(t)
		switch u := t.(type) {
		case *types.Slice:
			t = u.Elem()
		case *types.Array:
			t = u.Elem()
		case *types.Map:
			t = u.Elem()
		case *types.Chan:
			t = u.Elem()
		default:
			return t
		}
	}
	return t
}

func isInterfaceType(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := types.Unalias(t).Underlying().(*types.Interface)
	return ok
}

func internalNamedIfaceRef(idx *repoIndex, t types.Type) (typeRef, bool) {
	elem := unwrapContainerElem(t)
	if elem == nil {
		return typeRef{}, false
	}
	named, ok := elem.(*types.Named)
	if !ok {
		return typeRef{}, false
	}
	iface, isIface := named.Underlying().(*types.Interface)
	if !isIface || iface.Empty() {
		return typeRef{}, false
	}
	obj := named.Origin().Obj()
	if obj == nil || obj.Pkg() == nil || !idx.isInternalPath(obj.Pkg().Path()) {
		return typeRef{}, false
	}
	return typeRef{pkgPath: obj.Pkg().Path(), name: obj.Name()}, true
}

func typeContainsTypeParam(t types.Type, seen map[types.Type]struct{}) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	switch u := t.(type) {
	case *types.TypeParam:
		return true
	case *types.Basic:
		return false
	case *types.Pointer:
		return typeContainsTypeParam(u.Elem(), seen)
	case *types.Slice:
		return typeContainsTypeParam(u.Elem(), seen)
	case *types.Array:
		return typeContainsTypeParam(u.Elem(), seen)
	case *types.Chan:
		return typeContainsTypeParam(u.Elem(), seen)
	case *types.Map:
		return typeContainsTypeParam(u.Key(), seen) || typeContainsTypeParam(u.Elem(), seen)
	case *types.Signature:
		return tupleContainsTypeParam(u.Params(), seen) || tupleContainsTypeParam(u.Results(), seen)
	case *types.Interface:
		return ifaceContainsTypeParam(u, seen)
	case *types.Named:
		return namedContainsTypeParam(u, seen)
	default:
		return false
	}
}

func ifaceContainsTypeParam(u *types.Interface, seen map[types.Type]struct{}) bool {
	if seen == nil {
		seen = make(map[types.Type]struct{})
	}
	if _, dup := seen[u]; dup {
		return false
	}
	seen[u] = struct{}{}
	for i := range u.NumMethods() {
		if typeContainsTypeParam(u.Method(i).Type(), seen) {
			return true
		}
	}
	return false
}

func namedContainsTypeParam(u *types.Named, seen map[types.Type]struct{}) bool {
	if seen == nil {
		seen = make(map[types.Type]struct{})
	}
	if _, dup := seen[u]; dup {
		return false
	}
	seen[u] = struct{}{}
	ta := u.TypeArgs()
	if ta == nil {
		return false
	}
	for i := range ta.Len() {
		if typeContainsTypeParam(ta.At(i), seen) {
			return true
		}
	}
	return false
}

func tupleContainsTypeParam(tup *types.Tuple, seen map[types.Type]struct{}) bool {
	if tup == nil {
		return false
	}
	for i := range tup.Len() {
		if typeContainsTypeParam(tup.At(i).Type(), seen) {
			return true
		}
	}
	return false
}

func appendUniqueInterface(list []*types.Interface, item *types.Interface) []*types.Interface {
	key := canonicalIfaceKey(item)
	for _, existing := range list {
		if canonicalIfaceKey(existing) == key {
			return list
		}
	}
	return append(list, item)
}

func appendUniqueType(list []types.Type, item types.Type) []types.Type {
	key := item.String()
	for _, existing := range list {
		if existing.String() == key {
			return list
		}
	}
	return append(list, item)
}

func appendUniqueSig(list []*types.Signature, item *types.Signature) []*types.Signature {
	key := canonicalSigString(item, false)
	for _, existing := range list {
		if canonicalSigString(existing, false) == key {
			return list
		}
	}
	return append(list, item)
}

func canonicalIfaceKey(iface *types.Interface) string {
	if iface == nil {
		return ""
	}
	parts := make([]string, 0, iface.NumMethods())
	for i := range iface.NumMethods() {
		m := iface.Method(i)
		if sig, ok := m.Type().(*types.Signature); ok {
			parts = append(parts, m.Name()+canonicalSigString(sig, false))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ";")
}

// canonicalMethodHeaderFromSig 输出规范化方法头：按位置归一化接收者类型参数（$R0, $R1...）
// 并展开所有类型别名（byte==uint8, rune==int32, os.FileInfo==io/fs.FileInfo 等）。
func canonicalMethodHeaderFromSig(recvIsPtr bool, name string, sig *types.Signature) string {
	prefix := "val:"
	if recvIsPtr {
		prefix = "ptr:"
	}
	return prefix + name + canonicalSigString(sig, false)
}

func canonicalSigString(sig *types.Signature, wildcardTypeParams bool) string {
	if sig == nil {
		return ""
	}
	tpMap := make(map[*types.TypeParam]string)
	if !wildcardTypeParams {
		if rtps := sig.RecvTypeParams(); rtps != nil {
			for i := range rtps.Len() {
				tpMap[rtps.At(i)] = "$R" + strconv.Itoa(i)
			}
		}
		if tps := sig.TypeParams(); tps != nil {
			for i := range tps.Len() {
				tpMap[tps.At(i)] = "$T" + strconv.Itoa(i)
			}
		}
	}
	var b strings.Builder
	b.WriteByte('(')
	writeCanonicalTuple(&b, sig.Params(), sig.Variadic(), tpMap, wildcardTypeParams)
	b.WriteString(")(")
	writeCanonicalTuple(&b, sig.Results(), false, tpMap, wildcardTypeParams)
	b.WriteByte(')')
	return b.String()
}

func writeCanonicalTuple(b *strings.Builder, tup *types.Tuple, variadic bool, tpMap map[*types.TypeParam]string, wildcard bool) {
	if tup == nil {
		return
	}
	for i := range tup.Len() {
		if i > 0 {
			b.WriteByte(',')
		}
		t := tup.At(i).Type()
		if variadic && i == tup.Len()-1 {
			if sl, ok := types.Unalias(t).(*types.Slice); ok {
				b.WriteString("...")
				b.WriteString(canonicalTypeString(sl.Elem(), tpMap, wildcard, nil))
				continue
			}
		}
		b.WriteString(canonicalTypeString(t, tpMap, wildcard, nil))
	}
}

func canonicalTypeString(t types.Type, tpMap map[*types.TypeParam]string, wildcard bool, seen map[types.Type]struct{}) string {
	if t == nil {
		return ""
	}
	t = types.Unalias(t)
	switch u := t.(type) {
	case *types.Basic:
		//exhaustive:ignore
		switch u.Kind() {
		case types.Byte:
			return "uint8"
		case types.Rune:
			return "int32"
		default:
			return u.Name()
		}
	case *types.TypeParam:
		if wildcard {
			return "$TP"
		}
		if label, ok := tpMap[u]; ok {
			return label
		}
		return "$TP"
	case *types.Pointer:
		return "*" + canonicalTypeString(u.Elem(), tpMap, wildcard, seen)
	case *types.Slice:
		return "[]" + canonicalTypeString(u.Elem(), tpMap, wildcard, seen)
	case *types.Array:
		return fmt.Sprintf("[%d]%s", u.Len(), canonicalTypeString(u.Elem(), tpMap, wildcard, seen))
	case *types.Map:
		return "map[" + canonicalTypeString(u.Key(), tpMap, wildcard, seen) + "]" + canonicalTypeString(u.Elem(), tpMap, wildcard, seen)
	case *types.Chan:
		return canonicalChanString(u, tpMap, wildcard, seen)
	case *types.Signature:
		return "func" + canonicalSigString(u, wildcard)
	case *types.Interface:
		return canonicalInterfaceString(u, wildcard, seen)
	case *types.Struct:
		return canonicalStructString(u, tpMap, wildcard, seen)
	case *types.Named:
		return canonicalNamedString(u, tpMap, wildcard, seen)
	default:
		return t.String()
	}
}

func canonicalChanString(u *types.Chan, tpMap map[*types.TypeParam]string, wildcard bool, seen map[types.Type]struct{}) string {
	switch u.Dir() {
	case types.SendOnly:
		return "chan<- " + canonicalTypeString(u.Elem(), tpMap, wildcard, seen)
	case types.RecvOnly:
		return "<-chan " + canonicalTypeString(u.Elem(), tpMap, wildcard, seen)
	case types.SendRecv:
		return "chan " + canonicalTypeString(u.Elem(), tpMap, wildcard, seen)
	default:
		return "chan " + canonicalTypeString(u.Elem(), tpMap, wildcard, seen)
	}
}

func canonicalInterfaceString(u *types.Interface, wildcard bool, seen map[types.Type]struct{}) string {
	if u.Empty() {
		return "any"
	}
	if seen == nil {
		seen = make(map[types.Type]struct{})
	}
	if _, dup := seen[u]; dup {
		return "interface{...}"
	}
	seen[u] = struct{}{}
	parts := make([]string, 0, u.NumMethods())
	for i := range u.NumMethods() {
		m := u.Method(i)
		if msig, ok := m.Type().(*types.Signature); ok {
			parts = append(parts, m.Name()+canonicalSigString(msig, wildcard))
		}
	}
	sort.Strings(parts)
	return "interface{" + strings.Join(parts, ";") + "}"
}

func canonicalStructString(u *types.Struct, tpMap map[*types.TypeParam]string, wildcard bool, seen map[types.Type]struct{}) string {
	parts := make([]string, 0, u.NumFields())
	for i := range u.NumFields() {
		f := u.Field(i)
		parts = append(parts, f.Name()+" "+canonicalTypeString(f.Type(), tpMap, wildcard, seen))
	}
	return "struct{" + strings.Join(parts, ";") + "}"
}

func canonicalNamedString(u *types.Named, tpMap map[*types.TypeParam]string, wildcard bool, seen map[types.Type]struct{}) string {
	obj := u.Origin().Obj()
	if obj == nil {
		return u.String()
	}
	base := obj.Name()
	if obj.Pkg() != nil {
		base = obj.Pkg().Path() + "." + base
	}
	if ta := u.TypeArgs(); ta != nil && ta.Len() > 0 {
		args := make([]string, 0, ta.Len())
		for i := range ta.Len() {
			args = append(args, canonicalTypeString(ta.At(i), tpMap, wildcard, seen))
		}
		return base + "[" + strings.Join(args, ",") + "]"
	}
	return base
}

func isImplicitMethodSig(name string, sig *types.Signature) bool {
	if !isImplicitInterfaceMethodName(name) {
		return false
	}
	if sig == nil {
		return true
	}
	s := canonicalSigString(sig, false)
	if strings.Contains(s, "invalid type") {
		return true
	}
	switch name {
	case "As":
		return s == "(any)(bool)"
	case "Is":
		return s == "(error)(bool)"
	case "Error", "String", "GoString", "TableName", "GormDataType":
		return s == "()(string)"
	case "Unwrap":
		return s == "()(error)" || s == "()([]error)"
	case "Format":
		return s == "(fmt.State,int32)()"
	case "MarshalJSON", "MarshalText", "MarshalBinary":
		return s == "()([]uint8,error)"
	case "UnmarshalJSON", "UnmarshalText", "UnmarshalBinary":
		return s == "([]uint8)(error)"
	case "Value":
		return s == "()(database/sql/driver.Value,error)" || s == "()(any,error)"
	case "Scan":
		return s == "(any)(error)" || s == "(fmt.ScanState,int32)(error)"
	case "BeforeCreate", "AfterCreate", "BeforeUpdate", "AfterUpdate",
		"BeforeSave", "AfterSave", "BeforeDelete", "AfterDelete", "AfterFind":
		return s == "(*gorm.io/gorm.DB)(error)"
	case "GormDBDataType":
		return s == "(*gorm.io/gorm.DB,*gorm.io/gorm/schema.Field)(string)"
	default:
		return false
	}
}

func isImplicitInterfaceMethodName(name string) bool {
	switch name {
	case "Error", "Unwrap", "Is", "As",
		"String", "GoString", "Format",
		"MarshalJSON", "UnmarshalJSON",
		"MarshalText", "UnmarshalText",
		"MarshalBinary", "UnmarshalBinary",
		"Value", "Scan",
		"TableName", "GormDataType", "GormDBDataType",
		"BeforeCreate", "AfterCreate",
		"BeforeUpdate", "AfterUpdate",
		"BeforeSave", "AfterSave",
		"BeforeDelete", "AfterDelete",
		"AfterFind":
		return true
	default:
		return false
	}
}

func addQualRef(m map[string]map[string]struct{}, pkgPath, name string) {
	if pkgPath == "" || name == "" {
		return
	}
	set := m[pkgPath]
	if set == nil {
		set = make(map[string]struct{})
		m[pkgPath] = set
	}
	set[name] = struct{}{}
}

func recordTupleTypeHolders(idx *repoIndex, dn *declNode, tup *types.Tuple) {
	if dn.isTest || tup == nil {
		return
	}
	for i := range tup.Len() {
		recordTypeHolderHint(idx, dn, tup.At(i).Type())
	}
}

func recordTypeHolderHint(idx *repoIndex, dn *declNode, t types.Type) {
	if dn.isTest || t == nil {
		return
	}
	elem := unwrapContainerElem(t)
	ref, ok := extractNamedTypeRef(elem)
	if !ok || !idx.isInternalPath(ref.pkgPath) {
		return
	}
	if len(idx.namedInterfaces[ref]) > 0 {
		if idx.pkgIfaceRefs[dn.pkgPath] == nil {
			idx.pkgIfaceRefs[dn.pkgPath] = make(map[typeRef]struct{})
		}
		idx.pkgIfaceRefs[dn.pkgPath][ref] = struct{}{}
		return
	}
	if len(idx.namedConcretes[ref]) > 0 {
		if idx.typeHoldersDirect[ref] == nil {
			idx.typeHoldersDirect[ref] = make(map[string]struct{})
		}
		idx.typeHoldersDirect[ref][dn.pkgPath] = struct{}{}
	}
}

func exprAtMulti(list []ast.Expr, idx int) ast.Expr {
	if idx < len(list) {
		return list[idx]
	}
	if len(list) == 1 {
		return list[0]
	}
	return nil
}

func unwrapCallTarget(expr ast.Expr) ast.Expr {
	for expr != nil {
		switch e := expr.(type) {
		case *ast.ParenExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		default:
			return expr
		}
	}
	return nil
}
