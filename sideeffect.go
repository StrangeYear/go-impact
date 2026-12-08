package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"strings"
)

const (
	aliasGlobal uint8 = 1 << iota
	aliasParam
)

type pkgSideEffects struct {
	funcImpure     map[string]bool
	varImpure      map[string]bool
	blankInitExprs map[string]int
}

func newPkgSideEffects() pkgSideEffects {
	return pkgSideEffects{
		funcImpure:     make(map[string]bool),
		varImpure:      make(map[string]bool),
		blankInitExprs: make(map[string]int),
	}
}

type aliasValue struct {
	mask    uint8
	origins map[string]struct{}
}

func (a *aliasValue) merge(other aliasValue) {
	a.mask |= other.mask
	if len(other.origins) == 0 {
		return
	}
	if a.origins == nil {
		a.origins = make(map[string]struct{}, len(other.origins))
	}
	for k := range other.origins {
		a.origins[k] = struct{}{}
	}
}

type localCallSite struct {
	callee string
	args   []aliasValue
}

type funcSummary struct {
	direct              bool
	mutatesParam        bool
	returnsGlobalDirect bool
	returnsParamDirect  bool
	callDeps            map[string]struct{}
	callSites           []localCallSite
	returnsGlobalCalls  map[string]struct{}
	mutatedRetFuncs     map[string]struct{}
}

func newFuncSummary() *funcSummary {
	return &funcSummary{
		callDeps:           make(map[string]struct{}),
		returnsGlobalCalls: make(map[string]struct{}),
		mutatedRetFuncs:    make(map[string]struct{}),
	}
}

type sideEffectWalker struct {
	unit         *typedUnit
	relPath      string
	summary      *funcSummary
	varAliases   map[*types.Var]uint8
	varOrigins   map[*types.Var]map[string]struct{}
	namedResults []*types.Var
	hasGoto      bool
}

func analyzePkgSideEffects(fset *token.FileSet, units []*typedUnit) pkgSideEffects {
	merged := newPkgSideEffects()
	for _, unit := range units {
		if unit == nil || unit.isTest {
			continue
		}
		se := analyzeUnitSideEffects(fset, unit)
		for fn, impure := range se.funcImpure {
			if impure {
				merged.funcImpure[fn] = true
			} else if _, exists := merged.funcImpure[fn]; !exists {
				merged.funcImpure[fn] = false
			}
		}
		for v, impure := range se.varImpure {
			if impure {
				merged.varImpure[v] = true
			} else if _, exists := merged.varImpure[v]; !exists {
				merged.varImpure[v] = false
			}
		}
		for expr, cnt := range se.blankInitExprs {
			if cnt > merged.blankInitExprs[expr] {
				merged.blankInitExprs[expr] = cnt
			}
		}
	}
	return merged
}

func analyzeUnitSideEffects(fset *token.FileSet, unit *typedUnit) pkgSideEffects {
	summaries := collectUnitFuncSummaries(unit)
	returnsGlobal, returnsParam, mutatesParam, impure := solveFuncSideEffects(summaries)

	out := newPkgSideEffects()
	for name, isImpure := range impure {
		out.funcImpure[name] = isImpure
	}
	for i, file := range unit.files {
		rel := unit.relPaths[i]
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			analyzeUnitVarSpecs(fset, unit, rel, gen.Specs, impure, mutatesParam, returnsGlobal, returnsParam, &out)
		}
	}
	return out
}

func collectUnitFuncSummaries(unit *typedUnit) map[string]*funcSummary {
	summaries := make(map[string]*funcSummary)
	for i, file := range unit.files {
		rel := unit.relPaths[i]
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil {
				continue
			}
			name := fn.Name.Name
			if name == "_" || name == "init" {
				continue
			}
			if fn.Body == nil {
				s := newFuncSummary()
				s.direct = true
				summaries[name] = s
				continue
			}
			summaries[name] = summarizeFuncDecl(unit, rel, fn)
		}
	}
	return summaries
}

func summarizeFuncDecl(unit *typedUnit, rel string, fn *ast.FuncDecl) *funcSummary {
	w := &sideEffectWalker{
		unit:       unit,
		relPath:    rel,
		summary:    newFuncSummary(),
		varAliases: make(map[*types.Var]uint8),
		varOrigins: make(map[*types.Var]map[string]struct{}),
	}
	if obj, ok := unit.info.Defs[fn.Name].(*types.Func); ok {
		if sig, sigOK := obj.Type().(*types.Signature); sigOK {
			seedFuncParams(w, sig)
		}
	}
	w.walkBlock(fn.Body)
	if w.hasGoto {
		// 存在 goto 向后跳转时再遍历一次直至别名集合收敛。
		for range 3 {
			before := w.stateSize()
			w.walkBlock(fn.Body)
			if w.stateSize() == before {
				break
			}
		}
	}
	return w.summary
}

func seedFuncParams(w *sideEffectWalker, sig *types.Signature) {
	params := sig.Params()
	for i := range params.Len() {
		p := params.At(i)
		if p != nil && typeContainsRef(p.Type(), nil) {
			w.varAliases[p] |= aliasParam
		}
	}
	results := sig.Results()
	for i := range results.Len() {
		r := results.At(i)
		if r != nil && r.Name() != "" && r.Name() != "_" {
			w.namedResults = append(w.namedResults, r)
		}
	}
}

func solveFuncSideEffects(summaries map[string]*funcSummary) (retGlobal, retParam, mutParam, impure map[string]bool) {
	retGlobal = make(map[string]bool, len(summaries))
	retParam = make(map[string]bool, len(summaries))
	mutParam = make(map[string]bool, len(summaries))
	impure = make(map[string]bool, len(summaries))

	for name, s := range summaries {
		retGlobal[name] = s.returnsGlobalDirect
		retParam[name] = s.returnsParamDirect
		mutParam[name] = s.mutatesParam
		impure[name] = s.direct
	}

	// Pass 1: returnsGlobal / returnsParam / mutatesParam 不动点。
	for stepFuncAliasFixedPoint(summaries, retGlobal, retParam, mutParam, impure) {
	}

	// Pass 2: 结合 mutatedRetFuncs 与 callDeps 求 impure 不动点。
	for name, s := range summaries {
		if !impure[name] && anyKeyTrue(s.mutatedRetFuncs, retGlobal) {
			impure[name] = true
		}
	}
	for stepFuncImpureFixedPoint(summaries, impure) {
	}
	return retGlobal, retParam, mutParam, impure
}

func stepFuncAliasFixedPoint(summaries map[string]*funcSummary, retGlobal, retParam, mutParam, impure map[string]bool) bool {
	grew := false
	for name, s := range summaries {
		if !retGlobal[name] && anyKeyTrue(s.returnsGlobalCalls, retGlobal) {
			retGlobal[name] = true
			grew = true
		}
		if propagateCallSites(name, s, retGlobal, retParam, mutParam, impure) {
			grew = true
		}
	}
	return grew
}

func propagateCallSites(name string, s *funcSummary, retGlobal, retParam, mutParam, impure map[string]bool) bool {
	grew := false
	for _, cs := range s.callSites {
		if retParam[cs.callee] && anyArgHasGlobal(cs.args, retGlobal) {
			if _, inRet := s.returnsGlobalCalls[cs.callee]; inRet && !retGlobal[name] {
				retGlobal[name] = true
				grew = true
			}
		}
		if !mutParam[cs.callee] {
			continue
		}
		if anyArgHasMask(cs.args, aliasParam) && !mutParam[name] {
			mutParam[name] = true
			grew = true
		}
		if anyArgHasGlobal(cs.args, retGlobal) && !impure[name] {
			impure[name] = true
			grew = true
		}
	}
	return grew
}

func stepFuncImpureFixedPoint(summaries map[string]*funcSummary, impure map[string]bool) bool {
	grew := false
	for name, s := range summaries {
		if impure[name] {
			continue
		}
		for dep := range s.callDeps {
			depImpure, exists := impure[dep]
			if !exists || depImpure {
				impure[name] = true
				grew = true
				break
			}
		}
	}
	return grew
}

func anyKeyTrue(keys map[string]struct{}, flags map[string]bool) bool {
	for k := range keys {
		if flags[k] {
			return true
		}
	}
	return false
}

func anyArgHasMask(args []aliasValue, mask uint8) bool {
	for _, a := range args {
		if a.mask&mask != 0 {
			return true
		}
	}
	return false
}

func anyArgHasGlobal(args []aliasValue, retGlobal map[string]bool) bool {
	for _, a := range args {
		if a.mask&aliasGlobal != 0 || anyKeyTrue(a.origins, retGlobal) {
			return true
		}
	}
	return false
}

func analyzeUnitVarSpecs(
	fset *token.FileSet,
	unit *typedUnit,
	rel string,
	specs []ast.Spec,
	funcImpure, mutatesParam, retGlobal, retParam map[string]bool,
	out *pkgSideEffects,
) {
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
			if name.Name == "_" {
				if blankInitExprHasSideEffect(unit, rel, valExpr) {
					norm := formatVarItemForDiff(fset, name.Name, vs.Type, valExpr, len(vs.Names), len(vs.Values), i)
					out.blankInitExprs[norm]++
				}
				continue
			}
			if valExpr != nil && varExprHasSideEffect(unit, rel, valExpr, funcImpure, mutatesParam, retGlobal, retParam) {
				out.varImpure[name.Name] = true
			} else if _, exists := out.varImpure[name.Name]; !exists {
				out.varImpure[name.Name] = false
			}
		}
	}
}

func valueExprForSpec(vs *ast.ValueSpec, idx int) ast.Expr {
	if idx < len(vs.Values) {
		return vs.Values[idx]
	}
	if len(vs.Values) == 1 {
		return vs.Values[0]
	}
	return nil
}

// blankInitExprHasSideEffect 保留 `var _ = localFunc()` 视为 init 副作用的保守语义；
// 仅放行类型转换、纯内建函数和已知纯包函数（且不含 <-ch）。
func blankInitExprHasSideEffect(unit *typedUnit, rel string, expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.UnaryExpr:
			if node.Op == token.ARROW {
				found = true
				return false
			}
		case *ast.CallExpr:
			kind, _ := classifyTypedCall(unit, rel, node)
			if kind != callPure {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func varExprHasSideEffect(
	unit *typedUnit,
	rel string,
	expr ast.Expr,
	funcImpure, mutatesParam, retGlobal, retParam map[string]bool,
) bool {
	w := &sideEffectWalker{
		unit:       unit,
		relPath:    rel,
		summary:    newFuncSummary(),
		varAliases: make(map[*types.Var]uint8),
		varOrigins: make(map[*types.Var]map[string]struct{}),
	}
	w.walkExpr(expr)
	if w.summary.direct {
		return true
	}
	for dep := range w.summary.callDeps {
		imp, exists := funcImpure[dep]
		if !exists || imp {
			return true
		}
	}
	for _, cs := range w.summary.callSites {
		if mutatesParam[cs.callee] && anyArgHasGlobal(cs.args, retGlobal) {
			return true
		}
		_ = retParam
	}
	return anyKeyTrue(w.summary.mutatedRetFuncs, retGlobal)
}

type callClass int

const (
	callImpure callClass = iota
	callPure
	callLocalFunc
)

func classifyTypedCall(unit *typedUnit, rel string, call *ast.CallExpr) (callClass, string) {
	if call == nil || call.Fun == nil {
		return callImpure, ""
	}
	if tv, ok := unit.info.Types[call.Fun]; ok && tv.IsType() {
		return callPure, ""
	}
	target := unwrapCallTarget(call.Fun)
	switch fun := target.(type) {
	case *ast.Ident:
		return classifyIdentCall(unit, fun)
	case *ast.SelectorExpr:
		return classifySelectorCall(unit, rel, fun)
	default:
		return callImpure, ""
	}
}

func classifyIdentCall(unit *typedUnit, id *ast.Ident) (callClass, string) {
	obj := unit.info.Uses[id]
	if obj == nil {
		return callImpure, ""
	}
	switch o := obj.(type) {
	case *types.TypeName:
		return callPure, ""
	case *types.Builtin:
		if isPureBuiltinName(o.Name()) {
			return callPure, ""
		}
		return callImpure, ""
	case *types.Func:
		orig := o.Origin()
		sig, sigOK := orig.Type().(*types.Signature)
		if sigOK && sig.Recv() == nil && orig.Pkg() == unit.tpkg {
			return callLocalFunc, orig.Name()
		}
		if isKnownPureFuncObj(orig) {
			return callPure, ""
		}
		return callImpure, ""
	default:
		return callImpure, ""
	}
}

func classifySelectorCall(unit *typedUnit, rel string, sel *ast.SelectorExpr) (callClass, string) {
	if sel.Sel == nil {
		return callImpure, ""
	}
	if obj := unit.info.Uses[sel.Sel]; obj != nil {
		switch o := obj.(type) {
		case *types.TypeName:
			return callPure, ""
		case *types.Func:
			orig := o.Origin()
			sig, sigOK := orig.Type().(*types.Signature)
			if sigOK && sig.Recv() == nil && isKnownPureFuncObj(orig) {
				return callPure, ""
			}
			return callImpure, ""
		default:
			return callImpure, ""
		}
	}
	// 当测试夹具引用缺失导出数据的外部包时，仅在 X 未被局部变量遮蔽且导入路径命中已知纯包时放行。
	ident, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok || unit.info.Uses[ident] != nil {
		return callImpure, ""
	}
	impPath := unit.aliases[rel][ident.Name]
	if isKnownPureImportFunc(impPath, sel.Sel.Name) {
		return callPure, ""
	}
	return callImpure, ""
}

func isPureBuiltinName(name string) bool {
	switch name {
	case "make", "new", "len", "cap", "complex", "real", "imag", "min", "max":
		return true
	default:
		return false
	}
}

func isKnownPureFuncObj(fn *types.Func) bool {
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	return isKnownPureImportFunc(fn.Pkg().Path(), fn.Name())
}

var knownPureImportFuncs = map[string]map[string]struct{}{
	"github.com/samber/lo": {
		"ToPtr": {}, "FromPtr": {}, "Tuple2": {}, "SliceToMap": {},
	},
	"fmt": {
		"Errorf": {}, "Sprintf": {},
	},
	"regexp": {
		"MustCompile": {}, "Compile": {},
	},
	"time": {
		"Date": {}, "Parse": {}, "ParseDuration": {}, "FixedZone": {},
	},
	"github.com/google/uuid": {
		"MustParse": {},
	},
	"github.com/shopspring/decimal": {
		"NewFromInt": {}, "NewFromFloat": {}, "RequireFromString": {},
	},
	"strings": {
		"NewReplacer": {}, "Repeat": {},
	},
	"github.com/dromara/carbon/v2": {
		"Parse": {}, "CreateFromStdTime": {}, "NewDate": {},
	},
	"github.com/golang-module/carbon/v2": {
		"Parse": {}, "CreateFromStdTime": {}, "NewDate": {},
	},
	"gorm.io/gorm": {
		"Expr": {},
	},
	"slices": {
		"Clone": {},
	},
	"maps": {
		"Clone": {},
	},
	// sync.OnceFunc/OnceValue/OnceValues 只包装函数，首次调用返回的闭包时才执行，包初始化阶段没有副作用。
	"sync": {
		"OnceFunc": {}, "OnceValue": {}, "OnceValues": {},
	},
}

func isKnownPureImportFunc(pkgPath, name string) bool {
	if pkgPath == "" || name == "" {
		return false
	}
	if funcs, ok := knownPureImportFuncs[pkgPath]; ok {
		_, pure := funcs[name]
		return pure
	}
	if pkgPath == "errors" || pkgPath == "github.com/pkg/errors" || strings.HasSuffix(pkgPath, "/internal/errors") {
		return isKnownPureErrorFunc(name)
	}
	if strings.HasSuffix(pkgPath, "/lo") {
		_, pure := knownPureImportFuncs["github.com/samber/lo"][name]
		return pure
	}
	if strings.HasSuffix(pkgPath, "/carbon") {
		_, pure := knownPureImportFuncs["github.com/dromara/carbon/v2"][name]
		return pure
	}
	return false
}

func isKnownPureErrorFunc(name string) bool {
	switch name {
	case "New", "Newf", "Wrap", "Wrapf", "WithStack", "WrapIfNoStack":
		return true
	default:
		return false
	}
}

func (w *sideEffectWalker) stateSize() int {
	total := len(w.varAliases) * 4
	for _, m := range w.varAliases {
		if m&aliasGlobal != 0 {
			total++
		}
		if m&aliasParam != 0 {
			total++
		}
	}
	for _, orig := range w.varOrigins {
		total += len(orig)
	}
	if w.summary.direct {
		total += 100
	}
	if w.summary.mutatesParam {
		total += 50
	}
	total += len(w.summary.returnsGlobalCalls) + len(w.summary.mutatedRetFuncs)
	return total
}

func (w *sideEffectWalker) bindVar(v *types.Var, val aliasValue) {
	if v == nil || (val.mask == 0 && len(val.origins) == 0) {
		return
	}
	if !typeContainsRef(v.Type(), nil) {
		return
	}
	w.varAliases[v] |= val.mask
	if len(val.origins) == 0 {
		return
	}
	dst := w.varOrigins[v]
	if dst == nil {
		dst = make(map[string]struct{}, len(val.origins))
		w.varOrigins[v] = dst
	}
	for k := range val.origins {
		dst[k] = struct{}{}
	}
}

func (w *sideEffectWalker) varAliasValue(v *types.Var) aliasValue {
	if v == nil {
		return aliasValue{}
	}
	if isPkgGlobalVar(v) {
		return aliasValue{mask: aliasGlobal}
	}
	var copied map[string]struct{}
	if orig := w.varOrigins[v]; len(orig) > 0 {
		copied = maps.Clone(orig)
	}
	return aliasValue{mask: w.varAliases[v], origins: copied}
}

func (w *sideEffectWalker) walkBlock(block *ast.BlockStmt) {
	if block == nil {
		return
	}
	for _, stmt := range block.List {
		w.walkStmt(stmt)
	}
}

func (w *sideEffectWalker) walkStmt(stmt ast.Stmt) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		w.walkBlock(s)
	case *ast.DeclStmt:
		w.walkDeclStmt(s)
	case *ast.AssignStmt:
		w.walkAssignStmt(s)
	case *ast.IncDecStmt:
		w.walkExpr(s.X)
		w.checkLHSMutation(s.X, false)
	case *ast.SendStmt:
		w.summary.direct = true
		w.walkExpr(s.Chan)
		w.walkExpr(s.Value)
	case *ast.GoStmt:
		w.summary.direct = true
		w.walkExpr(s.Call)
	case *ast.DeferStmt:
		w.walkExpr(s.Call)
	case *ast.ExprStmt:
		w.walkExpr(s.X)
	case *ast.ReturnStmt:
		w.walkReturnStmt(s)
	default:
		w.walkControlStmt(stmt)
	}
}

func (w *sideEffectWalker) walkControlStmt(stmt ast.Stmt) {
	switch s := stmt.(type) {
	case *ast.BranchStmt:
		if s.Tok == token.GOTO {
			w.hasGoto = true
		}
	case *ast.LabeledStmt:
		w.walkStmt(s.Stmt)
	case *ast.IfStmt:
		w.walkStmt(s.Init)
		w.walkExpr(s.Cond)
		w.walkBlock(s.Body)
		w.walkStmt(s.Else)
	case *ast.ForStmt:
		w.walkForStmt(s)
	case *ast.RangeStmt:
		w.walkRangeStmt(s)
	case *ast.SwitchStmt:
		w.walkStmt(s.Init)
		w.walkExpr(s.Tag)
		w.walkBlock(s.Body)
	case *ast.TypeSwitchStmt:
		w.walkTypeSwitchStmt(s)
	case *ast.SelectStmt:
		w.walkBlock(s.Body)
	case *ast.CaseClause:
		for _, e := range s.List {
			w.walkExpr(e)
		}
		for _, st := range s.Body {
			w.walkStmt(st)
		}
	case *ast.CommClause:
		w.walkStmt(s.Comm)
		for _, st := range s.Body {
			w.walkStmt(st)
		}
	}
}

func (w *sideEffectWalker) walkDeclStmt(s *ast.DeclStmt) {
	gen, ok := s.Decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR {
		return
	}
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, val := range vs.Values {
			w.walkExpr(val)
		}
		// 并行声明先统一计算所有 RHS 别名，再写入 LHS，避免 `var a, b = b, a` 顺序污染。
		rhsVals := make([]aliasValue, len(vs.Names))
		for i := range vs.Names {
			if expr := valueExprForSpec(vs, i); expr != nil {
				rhsVals[i] = w.exprAliasInfo(expr)
			}
		}
		for i, name := range vs.Names {
			if name == nil || name.Name == "_" {
				continue
			}
			if v, ok := w.unit.info.Defs[name].(*types.Var); ok {
				w.bindVar(v, rhsVals[i])
			}
		}
	}
}

func (w *sideEffectWalker) walkAssignStmt(s *ast.AssignStmt) {
	for _, rhs := range s.Rhs {
		w.walkExpr(rhs)
	}
	// 先计算所有 RHS 别名再绑定，正确处理 `a, b := b, a` / `a, b = b, a`。
	rhsVals := make([]aliasValue, len(s.Lhs))
	for i := range s.Lhs {
		var rhs ast.Expr
		if i < len(s.Rhs) {
			rhs = s.Rhs[i]
		} else if len(s.Rhs) == 1 {
			rhs = s.Rhs[0]
		}
		if rhs != nil {
			rhsVals[i] = w.exprAliasInfo(rhs)
		}
	}
	for i, lhs := range s.Lhs {
		if s.Tok != token.DEFINE {
			w.walkLHSExprSubcalls(lhs)
			w.checkLHSMutation(lhs, false)
		}
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		if !ok || id.Name == "_" {
			continue
		}
		v := w.lookupVarObj(id)
		w.bindVar(v, rhsVals[i])
	}
}

func (w *sideEffectWalker) walkLHSExprSubcalls(expr ast.Expr) {
	switch e := ast.Unparen(expr).(type) {
	case *ast.IndexExpr:
		w.walkLHSExprSubcalls(e.X)
		w.walkExpr(e.Index)
	case *ast.SliceExpr:
		w.walkLHSExprSubcalls(e.X)
		w.walkExpr(e.Low)
		w.walkExpr(e.High)
		w.walkExpr(e.Max)
	case *ast.SelectorExpr:
		w.walkLHSExprSubcalls(e.X)
	case *ast.StarExpr:
		w.walkExpr(e.X)
	case *ast.UnaryExpr:
		w.walkLHSExprSubcalls(e.X)
	case *ast.CallExpr:
		w.walkExpr(e)
	}
}

func (w *sideEffectWalker) walkReturnStmt(s *ast.ReturnStmt) {
	if len(s.Results) == 0 {
		for _, rv := range w.namedResults {
			w.recordReturnAlias(w.varAliasValue(rv))
		}
		return
	}
	for _, res := range s.Results {
		w.walkExpr(res)
		w.recordReturnAlias(w.exprAliasInfo(res))
	}
}

func (w *sideEffectWalker) recordReturnAlias(val aliasValue) {
	if val.mask&aliasGlobal != 0 {
		w.summary.returnsGlobalDirect = true
	}
	if val.mask&aliasParam != 0 {
		w.summary.returnsParamDirect = true
	}
	for orig := range val.origins {
		w.summary.returnsGlobalCalls[orig] = struct{}{}
	}
}

func (w *sideEffectWalker) walkForStmt(s *ast.ForStmt) {
	w.walkStmt(s.Init)
	for range 4 {
		before := w.stateSize()
		w.walkExpr(s.Cond)
		w.walkBlock(s.Body)
		w.walkStmt(s.Post)
		if w.stateSize() == before {
			break
		}
	}
}

func (w *sideEffectWalker) walkRangeStmt(s *ast.RangeStmt) {
	w.walkExpr(s.X)
	if tv, ok := w.unit.info.Types[s.X]; ok && tv.Type != nil {
		switch types.Unalias(tv.Type).Underlying().(type) {
		case *types.Chan, *types.Signature:
			w.summary.direct = true
		}
	}
	for range 4 {
		before := w.stateSize()
		xAlias := w.exprAliasInfo(s.X)
		w.applyRangeTarget(s.Key, s.Tok, xAlias)
		w.applyRangeTarget(s.Value, s.Tok, xAlias)
		w.walkBlock(s.Body)
		if w.stateSize() == before {
			break
		}
	}
}

func (w *sideEffectWalker) applyRangeTarget(expr ast.Expr, tok token.Token, xAlias aliasValue) {
	if expr == nil {
		return
	}
	if tok == token.ASSIGN {
		w.walkLHSExprSubcalls(expr)
		w.checkLHSMutation(expr, false)
	}
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || id.Name == "_" {
		return
	}
	w.bindVar(w.lookupVarObj(id), xAlias)
}

func (w *sideEffectWalker) walkTypeSwitchStmt(s *ast.TypeSwitchStmt) {
	w.walkStmt(s.Init)
	var srcAlias aliasValue
	switch a := s.Assign.(type) {
	case *ast.AssignStmt:
		for _, rhs := range a.Rhs {
			w.walkExpr(rhs)
			srcAlias.merge(w.exprAliasInfo(rhs))
		}
	case *ast.ExprStmt:
		w.walkExpr(a.X)
	}
	if s.Body == nil {
		return
	}
	for _, st := range s.Body.List {
		cc, ok := st.(*ast.CaseClause)
		if !ok {
			w.walkStmt(st)
			continue
		}
		if v, ok := w.unit.info.Implicits[cc].(*types.Var); ok {
			w.bindVar(v, srcAlias)
		}
		for _, bodyStmt := range cc.Body {
			w.walkStmt(bodyStmt)
		}
	}
}

func (w *sideEffectWalker) walkExpr(expr ast.Expr) {
	if expr == nil {
		return
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.FuncLit:
			// 未调用的闭包字面量不产生即时副作用；若被 IIFE 或变量调用则由外层 CallExpr 捕获。
			return false
		case *ast.UnaryExpr:
			if node.Op == token.ARROW {
				w.summary.direct = true
			}
		case *ast.CallExpr:
			w.recordCallExpr(node)
			// 手动遍历实参（以及非 FuncLit 的 Fun，避免把未调用的 IIFE FuncLit 跳过却遗漏参数）。
			if _, isLit := ast.Unparen(node.Fun).(*ast.FuncLit); !isLit {
				w.walkExpr(node.Fun)
			}
			for _, arg := range node.Args {
				w.walkExpr(arg)
			}
			return false
		}
		return true
	})
}

func (w *sideEffectWalker) recordCallExpr(call *ast.CallExpr) {
	kind, localName := classifyTypedCall(w.unit, w.relPath, call)
	switch kind {
	case callPure:
		return
	case callLocalFunc:
		w.summary.callDeps[localName] = struct{}{}
		args := make([]aliasValue, 0, len(call.Args))
		for _, arg := range call.Args {
			args = append(args, w.exprAliasInfo(arg))
		}
		w.summary.callSites = append(w.summary.callSites, localCallSite{callee: localName, args: args})
	case callImpure:
		w.summary.direct = true
	}
}

func (w *sideEffectWalker) checkLHSMutation(expr ast.Expr, viaRefDeref bool) {
	if expr == nil {
		return
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.StarExpr:
		w.checkLHSMutation(e.X, true)
	case *ast.SliceExpr:
		w.checkLHSMutation(e.X, true)
	case *ast.TypeAssertExpr:
		w.checkLHSMutation(e.X, true)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			w.checkLHSMutation(e.X, true)
			return
		}
		if viaRefDeref {
			w.summary.direct = true
		}
	case *ast.IndexExpr:
		nextDeref := viaRefDeref || !w.isValueArrayType(e.X)
		w.checkLHSMutation(e.X, nextDeref)
	case *ast.SelectorExpr:
		// 包限定全局变量 other.Global = 1。
		if id, ok := ast.Unparen(e.X).(*ast.Ident); ok {
			if _, isPkg := w.unit.info.Uses[id].(*types.PkgName); isPkg {
				w.summary.direct = true
				return
			}
		}
		nextDeref := viaRefDeref || w.isIndirectSelectorBase(e.X)
		w.checkLHSMutation(e.X, nextDeref)
	case *ast.CallExpr:
		if viaRefDeref {
			kind, localName := classifyTypedCall(w.unit, w.relPath, e)
			if kind == callLocalFunc {
				w.summary.mutatedRetFuncs[localName] = struct{}{}
			} else {
				w.summary.direct = true
			}
		}
	case *ast.Ident:
		w.checkIdentLHSMutation(e, viaRefDeref)
	default:
		if viaRefDeref {
			w.summary.direct = true
		}
	}
}

func (w *sideEffectWalker) checkIdentLHSMutation(id *ast.Ident, viaRefDeref bool) {
	if id.Name == "_" {
		return
	}
	v := w.lookupVarObj(id)
	if v == nil {
		// 无法解析的非下划线左值根（如缺失外部包 other.Global）按保守副作用处理。
		w.summary.direct = true
		return
	}
	if isPkgGlobalVar(v) {
		w.summary.direct = true
		return
	}
	if !viaRefDeref {
		return
	}
	mask := w.varAliases[v]
	if mask&aliasGlobal != 0 {
		w.summary.direct = true
	}
	if mask&aliasParam != 0 {
		w.summary.mutatesParam = true
	}
	for orig := range w.varOrigins[v] {
		w.summary.mutatedRetFuncs[orig] = struct{}{}
	}
}

func (w *sideEffectWalker) exprAliasInfo(expr ast.Expr) aliasValue {
	if expr == nil {
		return aliasValue{}
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return w.identAliasInfo(e)
	case *ast.SelectorExpr:
		return w.selectorAliasInfo(e)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return w.addrAliasInfo(e.X)
		}
		return w.exprAliasInfo(e.X)
	case *ast.StarExpr:
		return w.exprAliasInfo(e.X)
	case *ast.IndexExpr:
		return w.exprAliasInfo(e.X)
	case *ast.SliceExpr:
		return w.exprAliasInfo(e.X)
	case *ast.TypeAssertExpr:
		return w.exprAliasInfo(e.X)
	case *ast.CompositeLit:
		var out aliasValue
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				out.merge(w.exprAliasInfo(kv.Key))
				out.merge(w.exprAliasInfo(kv.Value))
			} else {
				out.merge(w.exprAliasInfo(elt))
			}
		}
		return out
	case *ast.CallExpr:
		return w.callAliasInfo(e)
	default:
		return aliasValue{}
	}
}

func (w *sideEffectWalker) identAliasInfo(id *ast.Ident) aliasValue {
	if id.Name == "_" {
		return aliasValue{}
	}
	obj := w.unit.info.Uses[id]
	if obj == nil {
		obj = w.unit.info.Defs[id]
	}
	v, ok := obj.(*types.Var)
	if !ok {
		return aliasValue{}
	}
	if isPkgGlobalVar(v) {
		if typeContainsRef(v.Type(), nil) {
			return aliasValue{mask: aliasGlobal}
		}
		return aliasValue{}
	}
	return w.varAliasValue(v)
}

func (w *sideEffectWalker) selectorAliasInfo(e *ast.SelectorExpr) aliasValue {
	if id, ok := ast.Unparen(e.X).(*ast.Ident); ok {
		if _, isPkg := w.unit.info.Uses[id].(*types.PkgName); isPkg {
			if v, ok := w.unit.info.Uses[e.Sel].(*types.Var); ok && isPkgGlobalVar(v) && typeContainsRef(v.Type(), nil) {
				return aliasValue{mask: aliasGlobal}
			}
			return aliasValue{}
		}
		// 缺失外部包导出数据时，未遮蔽导入前缀的选择器保守视为可能别名外部全局变量。
		if w.unit.info.Uses[id] == nil && w.unit.aliases[w.relPath][id.Name] != "" {
			return aliasValue{mask: aliasGlobal}
		}
	}
	if tv, ok := w.unit.info.Types[e]; ok && tv.Type != nil && !typeContainsRef(tv.Type, nil) {
		return aliasValue{}
	}
	return w.exprAliasInfo(e.X)
}

func (w *sideEffectWalker) addrAliasInfo(expr ast.Expr) aliasValue {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		v := w.lookupVarObj(e)
		if v != nil && isPkgGlobalVar(v) {
			return aliasValue{mask: aliasGlobal}
		}
		return aliasValue{}
	case *ast.SelectorExpr:
		if id, ok := ast.Unparen(e.X).(*ast.Ident); ok {
			if _, isPkg := w.unit.info.Uses[id].(*types.PkgName); isPkg {
				return aliasValue{mask: aliasGlobal}
			}
			if w.unit.info.Uses[id] == nil && w.unit.aliases[w.relPath][id.Name] != "" {
				return aliasValue{mask: aliasGlobal}
			}
		}
		if w.isIndirectSelectorBase(e.X) {
			return w.exprAliasInfo(e.X)
		}
		return w.addrAliasInfo(e.X)
	case *ast.IndexExpr:
		if !w.isValueArrayType(e.X) {
			return w.exprAliasInfo(e.X)
		}
		return w.addrAliasInfo(e.X)
	case *ast.StarExpr:
		return w.exprAliasInfo(e.X)
	case *ast.CompositeLit:
		return w.exprAliasInfo(e)
	default:
		return w.exprAliasInfo(expr)
	}
}

func (w *sideEffectWalker) callAliasInfo(call *ast.CallExpr) aliasValue {
	if tv, ok := w.unit.info.Types[call.Fun]; ok && tv.IsType() {
		if len(call.Args) == 1 {
			return w.exprAliasInfo(call.Args[0])
		}
		return aliasValue{}
	}
	kind, localName := classifyTypedCall(w.unit, w.relPath, call)
	if kind == callLocalFunc {
		out := aliasValue{origins: map[string]struct{}{localName: {}}}
		for _, arg := range call.Args {
			out.merge(w.exprAliasInfo(arg))
		}
		return out
	}
	var out aliasValue
	for _, arg := range call.Args {
		out.merge(w.exprAliasInfo(arg))
	}
	return out
}

func (w *sideEffectWalker) lookupVarObj(id *ast.Ident) *types.Var {
	if obj := w.unit.info.Uses[id]; obj != nil {
		if v, ok := obj.(*types.Var); ok {
			return v
		}
	}
	if obj := w.unit.info.Defs[id]; obj != nil {
		if v, ok := obj.(*types.Var); ok {
			return v
		}
	}
	return nil
}

func (w *sideEffectWalker) isValueArrayType(expr ast.Expr) bool {
	tv, ok := w.unit.info.Types[expr]
	if !ok || tv.Type == nil {
		return false
	}
	_, isArr := types.Unalias(tv.Type).Underlying().(*types.Array)
	return isArr
}

func (w *sideEffectWalker) isIndirectSelectorBase(expr ast.Expr) bool {
	tv, ok := w.unit.info.Types[expr]
	if !ok || tv.Type == nil {
		return true
	}
	u := types.Unalias(tv.Type)
	if _, isPtr := u.(*types.Pointer); isPtr {
		return true
	}
	switch u.Underlying().(type) {
	case *types.Pointer, *types.Interface, *types.TypeParam:
		return true
	case *types.Basic:
		if b, ok := u.Underlying().(*types.Basic); ok && b.Kind() == types.Invalid {
			return true
		}
	}
	return false
}

func isPkgGlobalVar(v *types.Var) bool {
	return v != nil && v.Pkg() != nil && v.Parent() == v.Pkg().Scope()
}

func typeContainsRef(t types.Type, seen map[types.Type]struct{}) bool {
	if t == nil {
		return true
	}
	t = types.Unalias(t)
	switch u := t.(type) {
	case *types.Basic:
		return u.Kind() == types.Invalid || u.Kind() == types.UnsafePointer
	case *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Interface, *types.TypeParam:
		return true
	case *types.Signature:
		return false
	case *types.Array:
		return typeContainsRef(u.Elem(), seen)
	case *types.Struct:
		for i := range u.NumFields() {
			if typeContainsRef(u.Field(i).Type(), seen) {
				return true
			}
		}
		return false
	case *types.Named:
		if seen == nil {
			seen = make(map[types.Type]struct{})
		}
		if _, dup := seen[u]; dup {
			return false
		}
		seen[u] = struct{}{}
		return typeContainsRef(u.Underlying(), seen)
	default:
		return true
	}
}
