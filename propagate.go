package main

import (
	"fmt"
	"go/types"
	"os"
	"sort"
	"strings"
)

type propagationResult struct {
	affected   map[string]string
	exhaustive map[string]string
	directLint map[string]struct{}
}

func (r *propagationResult) markAffected(pkgPath, reason string) {
	if _, exists := r.affected[pkgPath]; !exists {
		r.affected[pkgPath] = reason
	}
}

type propagator struct {
	idx             *repoIndex
	res             *propagationResult
	taintedSyms     map[symID]struct{}
	deletedSyms     map[symID]struct{}
	symQueue        []symID
	taintedLayouts  map[typeRef]struct{}
	layoutQueue     []typeRef
	taintedAllPkgs  map[string]struct{}
	allPkgQueue     []string
	holderPkgsCache map[typeRef]map[string]struct{}
}

func propagateImpact(idx *repoIndex, analysis *diffAnalysis, verbose bool) *propagationResult {
	res := &propagationResult{
		affected:   make(map[string]string),
		exhaustive: make(map[string]string),
		directLint: analysis.directLint,
	}
	p := &propagator{
		idx:             idx,
		res:             res,
		taintedSyms:     make(map[symID]struct{}),
		deletedSyms:     make(map[symID]struct{}),
		taintedLayouts:  make(map[typeRef]struct{}),
		taintedAllPkgs:  make(map[string]struct{}),
		holderPkgsCache: make(map[typeRef]map[string]struct{}),
	}

	p.seed(analysis)
	for len(p.allPkgQueue) > 0 || len(p.layoutQueue) > 0 || len(p.symQueue) > 0 {
		for len(p.allPkgQueue) > 0 {
			pkgPath := p.allPkgQueue[0]
			p.allPkgQueue = p.allPkgQueue[1:]
			p.expandAllPkg(pkgPath)
		}
		for len(p.layoutQueue) > 0 {
			ref := p.layoutQueue[0]
			p.layoutQueue = p.layoutQueue[1:]
			p.expandLayout(ref)
		}
		if len(p.symQueue) > 0 {
			sym := p.symQueue[0]
			p.symQueue = p.symQueue[1:]
			p.expandSym(sym)
		}
	}

	collectExhaustiveTargets(idx, analysis, res)
	if verbose {
		printDiagnostics(idx, res)
	}
	return res
}

func (p *propagator) seed(analysis *diffAnalysis) {
	for _, pkgPath := range sortedMapKeys(analysis.deltas) {
		d := analysis.deltas[pkgPath]
		if _, exists := p.idx.packages[pkgPath]; !exists {
			continue
		}
		if d.directTestOnly || d.directProdChanged {
			p.res.markAffected(pkgPath, "direct change")
		}
		if !d.directProdChanged {
			continue
		}
		if d.allExportsChanged || d.initChanged {
			p.enqueueAllPkg(pkgPath)
		}
		for sym := range d.deletedSyms {
			p.deletedSyms[sym] = struct{}{}
		}
		for sym := range d.changedSyms {
			p.enqueueSym(sym)
		}
		for sym := range d.enumChangedTypes {
			p.expandEnumChangedType(sym)
		}
		for ref := range d.layoutChanged {
			p.enqueueLayout(ref)
		}
	}
}

func (p *propagator) enqueueSym(sym symID) {
	if sym.name == "" || sym.name == "_" {
		return
	}
	if _, done := p.taintedSyms[sym]; done {
		return
	}
	p.taintedSyms[sym] = struct{}{}
	p.symQueue = append(p.symQueue, sym)
}

func (p *propagator) enqueueLayout(ref typeRef) {
	if ref.name == "" || !p.idx.isInternalPath(ref.pkgPath) {
		return
	}
	if _, done := p.taintedLayouts[ref]; done {
		return
	}
	p.taintedLayouts[ref] = struct{}{}
	p.layoutQueue = append(p.layoutQueue, ref)
}

func (p *propagator) enqueueAllPkg(pkgPath string) {
	if _, done := p.taintedAllPkgs[pkgPath]; done {
		return
	}
	p.taintedAllPkgs[pkgPath] = struct{}{}
	p.allPkgQueue = append(p.allPkgQueue, pkgPath)
}

// expandAllPkg 将 init / allExports 变更传播给所有直接导入方；
// 仅当导入方在生产代码中导入该包时继续向下游传递 allExports，避免仅测试导入污染生产声明。
func (p *propagator) expandAllPkg(srcPkg string) {
	for _, dstPath := range p.idx.reverseImports[srcPkg] {
		dstPkg := p.idx.packages[dstPath]
		if dstPkg == nil {
			continue
		}
		p.res.markAffected(dstPath, fmt.Sprintf("imports %s (init/all)", srcPkg))
		if _, prodImp := dstPkg.prodImports[srcPkg]; prodImp {
			p.enqueueAllPkg(dstPath)
		}
	}
}

func (p *propagator) expandLayout(ref typeRef) {
	typeSym := symID{pkgPath: ref.pkgPath, name: ref.name, kind: symType}
	p.enqueueSym(typeSym)

	ownerPkg := p.idx.packages[ref.pkgPath]
	isGenType := ownerPkg != nil && ownerPkg.isQueryGenSym(typeSym)
	for _, methDecl := range p.idx.methodsByOwner[ref] {
		if methDecl.isTest || !methDecl.recvUsedInBody {
			continue
		}
		if isQueryGenFile(methDecl.pkgPath, methDecl.filePath) && !isGenType {
			continue
		}
		p.enqueueSym(symID{pkgPath: methDecl.pkgPath, ownerType: methDecl.ownerType, name: methDecl.name, kind: symMethod})
	}
	for _, dn := range p.idx.declsByTypeRef[ref] {
		if dn.isTest {
			p.res.markAffected(dn.pkgPath, fmt.Sprintf("uses layout %s.%s", ref.pkgPath, ref.name))
			continue
		}
		if p.applyQueryGenFirewall(dn, typeSym) {
			continue
		}
		if dn.kind == symType {
			p.enqueueLayout(typeRef{pkgPath: dn.pkgPath, name: dn.name})
		}
	}
}

func (p *propagator) expandSym(sym symID) {
	reason := "uses " + sym.String()
	for _, dn := range p.idx.declsByUse[sym] {
		p.taintDecl(dn, sym, reason)
	}
	// 若符号被删导致下游编译失败，补查 dot-import 与未解析 selector。
	if _, deleted := p.deletedSyms[sym]; deleted {
		p.expandDeletedSymFallback(sym)
	}
	if sym.kind == symMethod {
		p.expandMethodDispatch(sym)
	}
}

func (p *propagator) expandDeletedSymFallback(sym symID) {
	for _, impPath := range p.idx.reverseImports[sym.pkgPath] {
		impPkg := p.idx.packages[impPath]
		if impPkg == nil {
			continue
		}
		if _, dot := impPkg.dotImports[sym.pkgPath]; dot {
			p.res.markAffected(impPath, "dot-imports deleted "+sym.String())
			if _, prodDot := impPkg.prodDotImports[sym.pkgPath]; prodDot {
				p.enqueueAllPkg(impPath)
			}
		}
	}
	if sym.kind == symMethod || sym.kind == symField {
		reason := "unresolved member " + sym.String()
		for _, dn := range p.idx.unresolvedSels[sym.name] {
			p.taintDecl(dn, sym, reason)
		}
	}
}

func (p *propagator) taintDecl(dn *declNode, trigger symID, reason string) {
	if dn == nil {
		return
	}
	if dn.isTest {
		p.res.markAffected(dn.pkgPath, reason)
		return
	}
	if p.applyQueryGenFirewall(dn, trigger) {
		p.res.markAffected(dn.pkgPath, reason)
		return
	}
	p.res.markAffected(dn.pkgPath, reason)
	if dn.kind == symInit || (dn.kind == symVar && dn.hasSideEffect) {
		p.enqueueAllPkg(dn.pkgPath)
	}
	if dn.kind != symInit && dn.name != "" && dn.name != "_" {
		p.enqueueSym(dn.selfSymID())
	}
	// 当类型定义引用了被污染的类型或常量（如数组长度 const N）时，外层类型布局亦受影响。
	if dn.kind == symType && (trigger.kind == symType || trigger.kind == symConst) {
		p.enqueueLayout(typeRef{pkgPath: dn.pkgPath, name: dn.name})
	}
}

// applyQueryGenFirewall 防止单表 *.gen.go 改动经由 dao/query/gen.go 的 Query/Use/clone 污染全仓；
// 仅精准放出对应的 Query.<Table> 字段或同名包级表变量；若改动源自 gen.go 自身或外部包则正常传播。
func (p *propagator) applyQueryGenFirewall(dn *declNode, trigger symID) bool {
	if !isQueryGenFile(dn.pkgPath, dn.filePath) {
		return false
	}
	if trigger.kind == symField && trigger.pkgPath == dn.pkgPath && trigger.ownerType == "Query" {
		return true
	}
	pkg := p.idx.packages[dn.pkgPath]
	if trigger.pkgPath != dn.pkgPath || (pkg != nil && pkg.isQueryGenSym(trigger)) {
		return false
	}
	if pkg != nil {
		for _, fieldName := range pkg.queryGenFieldMap[trigger] {
			p.enqueueSym(symID{pkgPath: dn.pkgPath, ownerType: "Query", name: fieldName, kind: symField})
		}
	}
	if dn.kind == symVar && dn.name != "Q" && dn.name != "_" {
		p.enqueueSym(dn.selfSymID())
	}
	return true
}

type concreteCandidate struct {
	ref typeRef
	typ types.Type
}

func (p *propagator) expandMethodDispatch(sym symID) {
	ownerRef := typeRef{pkgPath: sym.pkgPath, name: sym.ownerType}
	if len(p.idx.namedInterfaces[ownerRef]) > 0 {
		p.expandNamedIfaceMethod(ownerRef, sym)
		return
	}
	candidates := p.collectConcreteCandidates(ownerRef, sym)
	if len(candidates) == 0 {
		return
	}
	if p.methodIsImplicit(sym) {
		for _, cand := range candidates {
			p.markImplicitHolders(cand.ref, sym)
		}
	}
	for _, cand := range candidates {
		p.dispatchCandidateExplicit(cand, sym)
		p.dispatchCandidateStructural(cand, sym)
	}
}

func (p *propagator) expandNamedIfaceMethod(ownerRef typeRef, sym symID) {
	for _, edge := range p.idx.ifaceToIfaceEdges[ownerRef] {
		if !p.namedIfaceHasMethod(edge.dst, sym.name) {
			continue
		}
		if edge.testOnlyPkg != "" {
			if p.hasAnyIfaceMethodCaller(edge.dst, sym.name, edge.testOnlyPkg) {
				p.res.markAffected(edge.testOnlyPkg, fmt.Sprintf("test wires %s -> %s.%s", sym.String(), edge.dst.name, sym.name))
			}
			continue
		}
		p.enqueueSym(symID{pkgPath: edge.dst.pkgPath, ownerType: edge.dst.name, name: sym.name, kind: symMethod})
	}
	for _, edge := range p.idx.slotFromIface[ownerRef] {
		if edge.testOnlyPkg != "" {
			if p.scopedTestSlotReachesMethod(edge.dst, nil, sym, edge.testOnlyPkg) {
				p.res.markAffected(edge.testOnlyPkg, "test slot dispatches "+sym.String())
			}
			continue
		}
		p.propagateProdSlotMethod(edge.dst, nil, sym)
	}
	for _, pt := range p.idx.promotedByMethod[sym] {
		cand := concreteCandidate{ref: pt.subRef, typ: pt.subType}
		p.dispatchCandidateExplicit(cand, sym)
		p.dispatchCandidateStructural(cand, sym)
	}
	p.expandNamedIfaceStructural(ownerRef, sym)
}

func (p *propagator) expandNamedIfaceStructural(ownerRef typeRef, sym symID) {
	holders := p.ifaceHolderPkgs(ownerRef)
	for _, iface := range p.idx.namedInterfaces[ownerRef] {
		for holderPkg := range holders {
			for dstRef := range p.idx.pkgIfaceRefs[holderPkg] {
				if dstRef != ownerRef && p.typeImplementsNamedIface(iface, dstRef, sym.name) {
					p.enqueueSym(symID{pkgPath: dstRef.pkgPath, ownerType: dstRef.name, name: sym.name, kind: symMethod})
				}
			}
			hpkg := p.idx.packages[holderPkg]
			if hpkg == nil {
				continue
			}
			for _, sm := range hpkg.slots {
				if typeImplementsInterface(iface, sm.iface, sym.name, sm.hasTypeArgs) {
					p.propagateProdSlotMethod(sm.key, iface, sym)
				}
			}
		}
	}
}

func (p *propagator) collectConcreteCandidates(ownerRef typeRef, sym symID) []concreteCandidate {
	var out []concreteCandidate
	seen := make(map[string]struct{})
	add := func(ref typeRef, t types.Type) {
		key := ref.pkgPath + "." + ref.name + "|" + t.String()
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, concreteCandidate{ref: ref, typ: t})
	}
	for _, ct := range p.idx.namedConcretes[ownerRef] {
		if p.methodSetMatchesOrigin(ct, sym) {
			add(ownerRef, ct)
		}
		ptr := types.NewPointer(ct)
		if p.methodSetMatchesOrigin(ptr, sym) {
			add(ownerRef, ptr)
		}
	}
	for _, pt := range p.idx.promotedByMethod[sym] {
		add(pt.subRef, pt.subType)
	}
	return out
}

func (p *propagator) methodSetMatchesOrigin(t types.Type, sym symID) bool {
	var pkg *types.Package
	if pi := p.idx.packages[sym.pkgPath]; pi != nil {
		pkg = pi.primaryTpkg
	}
	sel := types.NewMethodSet(t).Lookup(pkg, sym.name)
	if sel == nil && pkg != nil {
		// 处理非主 build-tag 变体或导出方法查找。
		for _, u := range p.idx.packages[sym.pkgPath].prodUnits {
			if sel = types.NewMethodSet(t).Lookup(u.tpkg, sym.name); sel != nil {
				break
			}
		}
	}
	if sel == nil {
		return false
	}
	fn, ok := sel.Obj().(*types.Func)
	if !ok {
		return false
	}
	got, valid := symIDOfFunc(p.idx, fn)
	return valid && got == sym
}

func (p *propagator) methodIsImplicit(sym symID) bool {
	sigs := p.idx.methodSigs[sym]
	if len(sigs) == 0 {
		return isImplicitInterfaceMethodName(sym.name)
	}
	for _, sig := range sigs {
		if isImplicitMethodSig(sym.name, sig) {
			return true
		}
	}
	return false
}

// expandEnumChangedType 仅将新增/变更枚举常量关联到的枚举类型通知给显式引用该类型的跨包声明（及同包测试），
// 不污染同包内仅以该枚举作为字段类型的无关结构体（如 StartRequest）。
func (p *propagator) expandEnumChangedType(sym symID) {
	reason := "uses enum type " + sym.String()
	for _, dn := range p.idx.declsByUse[sym] {
		if dn.pkgPath == sym.pkgPath && !dn.isTest {
			continue
		}
		p.taintDecl(dn, sym, reason)
	}
}

func (p *propagator) markImplicitHolders(ref typeRef, sym symID) {
	reason := fmt.Sprintf("holds %s.%s (implicit %s)", ref.pkgPath, ref.name, sym.name)
	typeSym := symID{pkgPath: ref.pkgPath, name: ref.name, kind: symType}
	visited := map[symID]struct{}{typeSym: {}}
	queue := []symID{typeSym}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dn := range p.idx.declsByUse[cur] {
			p.visitImplicitHolderDecl(dn, cur, sym, reason, visited, &queue)
		}
	}
}

func (p *propagator) visitImplicitHolderDecl(
	dn *declNode,
	cur, sym symID,
	reason string,
	visited map[symID]struct{},
	queue *[]symID,
) {
	if dn.pkgPath != sym.pkgPath {
		p.res.markAffected(dn.pkgPath, reason)
	}
	if dn.isTest || p.advanceQueryGenHolder(dn, cur, visited, queue) {
		return
	}
	p.enqueueChainedImplicitMethods(dn)
	enqueueHolderDeclSym(dn, visited, queue)
}

func (p *propagator) enqueueChainedImplicitMethods(dn *declNode) {
	if dn.kind == symMethod {
		ms := dn.selfSymID()
		if p.methodIsImplicit(ms) {
			p.enqueueSym(ms)
		}
		return
	}
	if dn.kind != symType {
		return
	}
	for _, m := range p.idx.methodsByOwner[typeRef{pkgPath: dn.pkgPath, name: dn.name}] {
		if !m.isTest && m.recvUsedInBody && p.methodIsImplicit(m.selfSymID()) {
			p.enqueueSym(m.selfSymID())
		}
	}
}

func enqueueHolderDeclSym(dn *declNode, visited map[symID]struct{}, queue *[]symID) {
	if dn.kind == symInit || dn.name == "" || dn.name == "_" {
		return
	}
	next := dn.selfSymID()
	if _, dup := visited[next]; !dup {
		visited[next] = struct{}{}
		*queue = append(*queue, next)
	}
}

func (p *propagator) advanceQueryGenHolder(dn *declNode, cur symID, visited map[symID]struct{}, queue *[]symID) bool {
	if !isQueryGenFile(dn.pkgPath, dn.filePath) {
		return false
	}
	if cur.kind == symField && cur.ownerType == "Query" {
		return true
	}
	pkg := p.idx.packages[dn.pkgPath]
	if pkg != nil && !pkg.isQueryGenSym(cur) && cur.pkgPath == dn.pkgPath {
		for _, f := range pkg.queryGenFieldMap[cur] {
			fs := symID{pkgPath: dn.pkgPath, ownerType: "Query", name: f, kind: symField}
			if _, dup := visited[fs]; !dup {
				visited[fs] = struct{}{}
				*queue = append(*queue, fs)
			}
		}
		return true
	}
	return false
}

func (p *propagator) dispatchCandidateExplicit(cand concreteCandidate, sym symID) {
	for _, edge := range p.idx.ifaceImplEdges[cand.ref] {
		checkType := cand.typ
		if edge.srcType != nil && p.methodSetMatchesOrigin(edge.srcType, sym) {
			checkType = edge.srcType
		} else if edge.srcType != nil && !p.methodSetMatchesOrigin(edge.srcType, sym) {
			continue
		}
		if !p.typeImplementsNamedIface(checkType, edge.dst, sym.name) {
			continue
		}
		if edge.testOnlyPkg != "" {
			if p.hasAnyIfaceMethodCaller(edge.dst, sym.name, edge.testOnlyPkg) {
				p.res.markAffected(edge.testOnlyPkg, fmt.Sprintf("test wires %s -> %s.%s", sym.String(), edge.dst.name, sym.name))
			}
			continue
		}
		p.enqueueSym(symID{pkgPath: edge.dst.pkgPath, ownerType: edge.dst.name, name: sym.name, kind: symMethod})
	}
	for _, edge := range p.idx.slotFromConcrete[cand.ref] {
		checkType := cand.typ
		if edge.srcType != nil {
			if !p.methodSetMatchesOrigin(edge.srcType, sym) {
				continue
			}
			checkType = edge.srcType
		}
		if edge.testOnlyPkg != "" {
			if p.scopedTestSlotReachesMethod(edge.dst, checkType, sym, edge.testOnlyPkg) {
				p.res.markAffected(edge.testOnlyPkg, "test slot dispatches "+sym.String())
			}
			continue
		}
		p.propagateProdSlotMethod(edge.dst, checkType, sym)
	}
	for _, box := range p.idx.boxedToAny[cand.ref] {
		checkType := cand.typ
		if box.srcType != nil {
			if !p.methodSetMatchesOrigin(box.srcType, sym) {
				continue
			}
			checkType = box.srcType
		}
		p.dispatchAnyBox(checkType, box.testOnlyPkg, sym)
	}
}

func (p *propagator) dispatchAnyBox(srcType types.Type, boxTestPkg string, sym symID) {
	for _, a := range p.idx.assertedIfaces {
		if !typeImplementsInterface(srcType, a.iface, sym.name, typeContainsTypeParam(a.iface, nil)) {
			continue
		}
		if boxTestPkg != "" {
			if a.testOnlyPkg != "" && a.testOnlyPkg != boxTestPkg {
				continue
			}
			if a.named.name != "" && p.hasAnyIfaceMethodCaller(a.named, sym.name, boxTestPkg) {
				p.res.markAffected(boxTestPkg, fmt.Sprintf("test any-box -> %s.%s", a.named.name, sym.name))
			} else if a.slot.name != "" && p.scopedTestSlotReachesMethod(a.slot, srcType, sym, boxTestPkg) {
				p.res.markAffected(boxTestPkg, "test any-box slot -> "+sym.String())
			}
			continue
		}
		if a.testOnlyPkg != "" {
			p.res.markAffected(a.testOnlyPkg, "any-assert -> "+sym.String())
			continue
		}
		if a.named.name != "" {
			p.enqueueSym(symID{pkgPath: a.named.pkgPath, ownerType: a.named.name, name: sym.name, kind: symMethod})
		}
		if a.slot.name != "" {
			p.propagateProdSlotMethod(a.slot, srcType, sym)
		}
	}
}

func (p *propagator) dispatchCandidateStructural(cand concreteCandidate, sym symID) {
	holders := p.transitiveHolderPkgs(cand.ref, false)
	for holderPkg := range holders {
		for dstRef := range p.idx.pkgIfaceRefs[holderPkg] {
			if p.typeImplementsNamedIface(cand.typ, dstRef, sym.name) {
				p.enqueueSym(symID{pkgPath: dstRef.pkgPath, ownerType: dstRef.name, name: sym.name, kind: symMethod})
			}
		}
		hpkg := p.idx.packages[holderPkg]
		if hpkg == nil {
			continue
		}
		for _, sm := range hpkg.slots {
			if typeImplementsInterface(cand.typ, sm.iface, sym.name, sm.hasTypeArgs) {
				p.propagateProdSlotMethod(sm.key, cand.typ, sym)
			}
		}
	}
}

func (p *propagator) propagateProdSlotMethod(start slotKey, srcType types.Type, sym symID) {
	visited := map[slotKey]struct{}{start: {}}
	queue := []slotKey{start}
	reason := "slot dispatches " + sym.String()
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, caller := range p.idx.slotMethodCalls[cur][sym.name] {
			p.taintDecl(caller, sym, reason)
		}
		for _, ie := range p.idx.slotToIface[cur] {
			if srcType != nil && !p.typeImplementsNamedIface(srcType, ie.dst, sym.name) {
				continue
			}
			if ie.testOnlyPkg != "" {
				if p.hasAnyIfaceMethodCaller(ie.dst, sym.name, ie.testOnlyPkg) {
					p.res.markAffected(ie.testOnlyPkg, reason)
				}
				continue
			}
			p.enqueueSym(symID{pkgPath: ie.dst.pkgPath, ownerType: ie.dst.name, name: sym.name, kind: symMethod})
		}
		for _, se := range p.idx.slotToSlot[cur] {
			if se.testOnlyPkg != "" {
				if p.scopedTestSlotReachesMethod(se.dst, srcType, sym, se.testOnlyPkg) {
					p.res.markAffected(se.testOnlyPkg, reason)
				}
				continue
			}
			if _, dup := visited[se.dst]; !dup {
				visited[se.dst] = struct{}{}
				queue = append(queue, se.dst)
			}
		}
	}
}

// scopedTestSlotReachesMethod 与 hasAnyIfaceMethodCaller 共用单次迭代联合 BFS（共享 slot/iface 已访问集合），
// 既防止 slot <-> iface 环路导致栈溢出，又确保 test-only 边绝不污染全局 taint。
func (p *propagator) scopedTestSlotReachesMethod(start slotKey, srcType types.Type, sym symID, testPkg string) bool {
	return p.scopedTestReach([]slotKey{start}, nil, srcType, sym.name, testPkg)
}

func (p *propagator) hasAnyIfaceMethodCaller(ifaceRef typeRef, methName, testPkg string) bool {
	return p.scopedTestReach(nil, []typeRef{ifaceRef}, nil, methName, testPkg)
}

func (p *propagator) scopedTestReach(initSlots []slotKey, initIfaces []typeRef, srcType types.Type, methName, testPkg string) bool {
	visitedSlots := make(map[slotKey]struct{}, len(initSlots))
	slotQueue := make([]slotKey, 0, len(initSlots))
	for _, s := range initSlots {
		visitedSlots[s] = struct{}{}
		slotQueue = append(slotQueue, s)
	}
	visitedIfaces := make(map[typeRef]struct{}, len(initIfaces))
	ifaceQueue := make([]typeRef, 0, len(initIfaces))
	for _, r := range initIfaces {
		visitedIfaces[r] = struct{}{}
		ifaceQueue = append(ifaceQueue, r)
	}
	for len(slotQueue) > 0 || len(ifaceQueue) > 0 {
		if len(slotQueue) > 0 {
			cur := slotQueue[0]
			slotQueue = slotQueue[1:]
			if p.stepScopedSlot(cur, srcType, methName, testPkg, visitedSlots, &slotQueue, visitedIfaces, &ifaceQueue) {
				return true
			}
		}
		if len(ifaceQueue) > 0 {
			cur := ifaceQueue[0]
			ifaceQueue = ifaceQueue[1:]
			if p.stepScopedIface(cur, methName, testPkg, visitedSlots, &slotQueue, visitedIfaces, &ifaceQueue) {
				return true
			}
		}
	}
	return false
}

func (p *propagator) stepScopedSlot(
	cur slotKey,
	srcType types.Type,
	methName, testPkg string,
	visitedSlots map[slotKey]struct{},
	slotQueue *[]slotKey,
	visitedIfaces map[typeRef]struct{},
	ifaceQueue *[]typeRef,
) bool {
	for _, caller := range p.idx.slotMethodCalls[cur][methName] {
		if !caller.isTest || caller.pkgPath == testPkg {
			return true
		}
	}
	for _, ie := range p.idx.slotToIface[cur] {
		if ie.testOnlyPkg != "" && ie.testOnlyPkg != testPkg {
			continue
		}
		if srcType != nil && !p.typeImplementsNamedIface(srcType, ie.dst, methName) {
			continue
		}
		if _, dup := visitedIfaces[ie.dst]; !dup && p.namedIfaceHasMethod(ie.dst, methName) {
			visitedIfaces[ie.dst] = struct{}{}
			*ifaceQueue = append(*ifaceQueue, ie.dst)
		}
	}
	for _, se := range p.idx.slotToSlot[cur] {
		if se.testOnlyPkg != "" && se.testOnlyPkg != testPkg {
			continue
		}
		if _, dup := visitedSlots[se.dst]; !dup {
			visitedSlots[se.dst] = struct{}{}
			*slotQueue = append(*slotQueue, se.dst)
		}
	}
	return false
}

func (p *propagator) stepScopedIface(
	cur typeRef,
	methName, testPkg string,
	visitedSlots map[slotKey]struct{},
	slotQueue *[]slotKey,
	visitedIfaces map[typeRef]struct{},
	ifaceQueue *[]typeRef,
) bool {
	mSym := symID{pkgPath: cur.pkgPath, ownerType: cur.name, name: methName, kind: symMethod}
	for _, dn := range p.idx.declsByUse[mSym] {
		if !dn.isTest || dn.pkgPath == testPkg {
			return true
		}
	}
	for _, se := range p.idx.slotFromIface[cur] {
		if se.testOnlyPkg != "" && se.testOnlyPkg != testPkg {
			continue
		}
		if _, dup := visitedSlots[se.dst]; !dup {
			visitedSlots[se.dst] = struct{}{}
			*slotQueue = append(*slotQueue, se.dst)
		}
	}
	for _, ie := range p.idx.ifaceToIfaceEdges[cur] {
		if ie.testOnlyPkg != "" && ie.testOnlyPkg != testPkg {
			continue
		}
		if _, dup := visitedIfaces[ie.dst]; !dup && p.namedIfaceHasMethod(ie.dst, methName) {
			visitedIfaces[ie.dst] = struct{}{}
			*ifaceQueue = append(*ifaceQueue, ie.dst)
		}
	}
	return false
}

// transitiveHolderPkgs 计算在生产代码载体链上直接或传递持有 ref 的包集合；
// includeTestLeaf 为 true 时额外包含直接/间接在测试文件中引用该载体的叶子包（绝不穿透测试包向外传播）。
func (p *propagator) transitiveHolderPkgs(ref typeRef, includeTestLeaf bool) map[string]struct{} {
	if !includeTestLeaf {
		return p.prodHolderPkgs(ref)
	}
	return p.walkHolderPkgs(ref, true)
}

func (p *propagator) prodHolderPkgs(ref typeRef) map[string]struct{} {
	if cached, ok := p.holderPkgsCache[ref]; ok {
		return cached
	}
	out := p.walkHolderPkgs(ref, false)
	p.holderPkgsCache[ref] = out
	return out
}

func (p *propagator) walkHolderPkgs(ref typeRef, includeTestLeaf bool) map[string]struct{} {
	out := map[string]struct{}{ref.pkgPath: {}}
	for directPkg := range p.idx.typeHoldersDirect[ref] {
		out[directPkg] = struct{}{}
	}
	typeSym := symID{pkgPath: ref.pkgPath, name: ref.name, kind: symType}
	visited := map[symID]struct{}{typeSym: {}}
	queue := []symID{typeSym}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, dn := range p.idx.declsByUse[cur] {
			if dn.isTest {
				if includeTestLeaf {
					out[dn.pkgPath] = struct{}{}
				}
				continue
			}
			out[dn.pkgPath] = struct{}{}
			if !p.advanceQueryGenHolder(dn, cur, visited, &queue) {
				enqueueHolderDeclSym(dn, visited, &queue)
			}
		}
	}
	return out
}

func (p *propagator) ifaceHolderPkgs(ref typeRef) map[string]struct{} {
	out := map[string]struct{}{ref.pkgPath: {}}
	for pkgPath, refs := range p.idx.pkgIfaceRefs {
		if _, ok := refs[ref]; ok {
			out[pkgPath] = struct{}{}
		}
	}
	return out
}

func (p *propagator) namedIfaceHasMethod(ref typeRef, methName string) bool {
	for _, iface := range p.idx.namedInterfaces[ref] {
		for i := range iface.NumMethods() {
			if iface.Method(i).Name() == methName {
				return true
			}
		}
	}
	return false
}

func (p *propagator) typeImplementsNamedIface(t types.Type, ref typeRef, methName string) bool {
	for _, iface := range p.idx.namedInterfaces[ref] {
		if typeImplementsInterface(t, iface, methName, typeContainsTypeParam(iface, nil)) {
			return true
		}
	}
	return false
}

func typeImplementsInterface(t types.Type, iface *types.Interface, methName string, ifaceHasTP bool) bool {
	if t == nil || iface == nil || iface.Empty() {
		return false
	}
	hasMeth := false
	for i := range iface.NumMethods() {
		if iface.Method(i).Name() == methName {
			hasMeth = true
			break
		}
	}
	if !hasMeth {
		return false
	}
	if types.Implements(t, iface) {
		return true
	}
	// build-tag 替代变体可能生成不同 *types.Package 实例，或双方含未实例化泛型类型参数：回退到规范签名精确比对。
	return canonicalImplements(t, iface, ifaceHasTP || typeContainsTypeParam(t, nil))
}

func canonicalImplements(t types.Type, iface *types.Interface, wildcard bool) bool {
	mset := types.NewMethodSet(t)
	if mset.Len() == 0 {
		return false
	}
	have := make(map[string]string, mset.Len())
	for i := range mset.Len() {
		fn, ok := mset.At(i).Obj().(*types.Func)
		if !ok {
			continue
		}
		sig, sigOK := fn.Type().(*types.Signature)
		if !sigOK {
			continue
		}
		key := fn.Name()
		if !fn.Exported() && fn.Pkg() != nil {
			key = fn.Pkg().Path() + "." + fn.Name()
		}
		have[key] = canonicalSigString(sig, wildcard)
	}
	for i := range iface.NumMethods() {
		m := iface.Method(i)
		key := m.Name()
		if !m.Exported() && m.Pkg() != nil {
			key = m.Pkg().Path() + "." + m.Name()
		}
		gotSig, exists := have[key]
		if !exists {
			return false
		}
		wantSig, sigOK := m.Type().(*types.Signature)
		if !sigOK || !canonicalSigsMatch(gotSig, canonicalSigString(wantSig, wildcard), wildcard) {
			return false
		}
	}
	return true
}

func canonicalSigsMatch(a, b string, wildcard bool) bool {
	if a == b {
		return true
	}
	if !wildcard {
		return false
	}
	if !strings.Contains(a, "$TP") && !strings.Contains(b, "$TP") {
		return false
	}
	ap, ar, okA := splitSigTuple(a)
	bp, br, okB := splitSigTuple(b)
	if !okA || !okB {
		return false
	}
	return wildcardTupleMatch(ap, bp) && wildcardTupleMatch(ar, br)
}

func splitSigTuple(sig string) (params, results []string, ok bool) {
	mid := strings.Index(sig, ")(")
	if mid <= 0 || !strings.HasPrefix(sig, "(") || !strings.HasSuffix(sig, ")") {
		return nil, nil, false
	}
	return splitTopLevelCSV(sig[1:mid]), splitTopLevelCSV(sig[mid+2 : len(sig)-1]), true
}

func splitTopLevelCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	depth := 0
	start := 0
	for i := range len(s) {
		switch s[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	return out
}

func wildcardTupleMatch(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] && a[i] != "$TP" && b[i] != "$TP" {
			return false
		}
	}
	return true
}

// collectExhaustiveTargets 选出引用了新增常量所属枚举的包，包括枚举所在包本身和直接改动的包：
// 直接改动包的 golangci 带 --new-from-rev，未改动的 switch 行不会报缺少新常量。
func collectExhaustiveTargets(idx *repoIndex, analysis *diffAnalysis, res *propagationResult) {
	for target, members := range analysis.changedEnums {
		reason := fmt.Sprintf("enum %s.%s gained constants", target.pkgPath, target.typeName)
		if _, ok := idx.packages[target.pkgPath]; ok {
			res.exhaustive[target.pkgPath] = reason
		}
		for _, importer := range idx.reverseImports[target.pkgPath] {
			pkg := idx.packages[importer]
			if pkg != nil && packageReferencesEnum(pkg, target, members) {
				res.exhaustive[importer] = reason
			}
		}
	}
}

func packageReferencesEnum(pkg *pkgIndex, target enumTarget, members map[string]struct{}) bool {
	if _, dot := pkg.dotImports[target.pkgPath]; dot {
		return true
	}
	typeSym := symID{pkgPath: target.pkgPath, name: target.typeName, kind: symType}
	for _, dn := range pkg.decls {
		if _, ok := dn.uses[typeSym]; ok {
			return true
		}
		refs := dn.qualifiedRefs[target.pkgPath]
		if refs == nil {
			continue
		}
		if _, ok := refs[target.typeName]; ok {
			return true
		}
		for sym := range refs {
			if _, ok := members[sym]; ok {
				return true
			}
		}
	}
	return false
}

func (r *propagationResult) testPackages(idx *repoIndex, includeNonTest bool) []string {
	var out []string
	for pkgPath := range r.affected {
		pkg := idx.packages[pkgPath]
		if pkg == nil || idx.isTestIgnored(pkgPath) {
			continue
		}
		if !includeNonTest && !pkg.hasTests {
			continue
		}
		out = append(out, pkg.relDir)
	}
	sort.Strings(out)
	return out
}

func (r *propagationResult) allAffectedPackages(idx *repoIndex) []string {
	var out []string
	for pkgPath := range r.affected {
		if pkg := idx.packages[pkgPath]; pkg != nil {
			out = append(out, pkg.relDir)
		}
	}
	sort.Strings(out)
	return out
}

// downstreamLintPackages 返回需要补查编译错误和枚举穷尽的包：受改动影响的包、直接改动的包和引用新增常量所属枚举的包。
func (r *propagationResult) downstreamLintPackages(idx *repoIndex) []string {
	seen := make(map[string]struct{})
	for _, set := range []map[string]string{r.affected, r.exhaustive} {
		for pkgPath := range set {
			if pkg := idx.packages[pkgPath]; pkg != nil {
				seen[pkg.relDir] = struct{}{}
			}
		}
	}
	for pkgPath := range r.directLint {
		if pkg := idx.packages[pkgPath]; pkg != nil {
			seen[pkg.relDir] = struct{}{}
		}
	}
	return sortedKeys(seen)
}

func printDiagnostics(idx *repoIndex, res *propagationResult) {
	paths := sortedMapKeys(res.affected)
	for _, p := range paths {
		pkg := idx.packages[p]
		if pkg == nil {
			continue
		}
		_, _ = fmt.Fprintf(os.Stderr, "[impact] %-55s %s\n", pkg.relDir, res.affected[p])
	}
}
