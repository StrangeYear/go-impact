package main

import (
	"go/types"
	"sync"
)

// 传播阶段会对同一批具体类型与接口反复做实现判定；每次重建 go/types.MethodSet 并生成规范签名会产生大量分配，
// 在大仓里拖慢 GC 并占据传播阶段的大部分耗时。以下缓存按类型对象身份记忆判定结果和方法集派生数据，
// 结果与逐次重新计算完全一致，只在单次进程内有效。

type implementsKey struct {
	t          types.Type
	iface      *types.Interface
	ifaceHasTP bool
}

type canonicalSigsKey struct {
	t        types.Type
	wildcard bool
}

var methodSetMemo = struct {
	sync.Mutex
	implements    map[implementsKey]bool
	methodSets    map[types.Type]*types.MethodSet
	methodNames   map[types.Type]map[string]struct{}
	hasTypeParam  map[types.Type]bool
	canonicalSigs map[canonicalSigsKey]map[string]string
}{
	implements:    make(map[implementsKey]bool),
	methodSets:    make(map[types.Type]*types.MethodSet),
	methodNames:   make(map[types.Type]map[string]struct{}),
	hasTypeParam:  make(map[types.Type]bool),
	canonicalSigs: make(map[canonicalSigsKey]map[string]string),
}

func cachedImplements(key implementsKey) (bool, bool) {
	methodSetMemo.Lock()
	defer methodSetMemo.Unlock()
	v, ok := methodSetMemo.implements[key]
	return v, ok
}

func storeImplements(key implementsKey, v bool) {
	methodSetMemo.Lock()
	defer methodSetMemo.Unlock()
	methodSetMemo.implements[key] = v
}

// cachedMethodSet 返回类型的方法集；go/types.MethodSet 构造后只读，可安全复用。
func cachedMethodSet(t types.Type) *types.MethodSet {
	methodSetMemo.Lock()
	mset, ok := methodSetMemo.methodSets[t]
	methodSetMemo.Unlock()
	if ok {
		return mset
	}
	mset = types.NewMethodSet(t)
	methodSetMemo.Lock()
	methodSetMemo.methodSets[t] = mset
	methodSetMemo.Unlock()
	return mset
}

// typeHasTypeParam 是 typeContainsTypeParam 的记忆化版本。
func typeHasTypeParam(t types.Type) bool {
	methodSetMemo.Lock()
	v, ok := methodSetMemo.hasTypeParam[t]
	methodSetMemo.Unlock()
	if ok {
		return v
	}
	v = typeContainsTypeParam(t, nil)
	methodSetMemo.Lock()
	methodSetMemo.hasTypeParam[t] = v
	methodSetMemo.Unlock()
	return v
}

// typeHasMethodNamed 判断类型方法集（含嵌入提升）中是否存在指定名称的方法。
func typeHasMethodNamed(t types.Type, name string) bool {
	methodSetMemo.Lock()
	names, ok := methodSetMemo.methodNames[t]
	methodSetMemo.Unlock()
	if !ok {
		mset := cachedMethodSet(t)
		names = make(map[string]struct{}, mset.Len())
		for i := range mset.Len() {
			names[mset.At(i).Obj().Name()] = struct{}{}
		}
		methodSetMemo.Lock()
		methodSetMemo.methodNames[t] = names
		methodSetMemo.Unlock()
	}
	_, found := names[name]
	return found
}

// canonicalMethodSigs 返回类型方法集的规范签名表：导出方法以方法名为键，未导出方法以包路径限定名为键。
func canonicalMethodSigs(t types.Type, wildcard bool) map[string]string {
	key := canonicalSigsKey{t: t, wildcard: wildcard}
	methodSetMemo.Lock()
	have, ok := methodSetMemo.canonicalSigs[key]
	methodSetMemo.Unlock()
	if ok {
		return have
	}
	mset := cachedMethodSet(t)
	have = make(map[string]string, mset.Len())
	for i := range mset.Len() {
		fn, isFunc := mset.At(i).Obj().(*types.Func)
		if !isFunc {
			continue
		}
		sig, sigOK := fn.Type().(*types.Signature)
		if !sigOK {
			continue
		}
		name := fn.Name()
		if !fn.Exported() && fn.Pkg() != nil {
			name = fn.Pkg().Path() + "." + fn.Name()
		}
		have[name] = canonicalSigString(sig, wildcard)
	}
	methodSetMemo.Lock()
	methodSetMemo.canonicalSigs[key] = have
	methodSetMemo.Unlock()
	return have
}
