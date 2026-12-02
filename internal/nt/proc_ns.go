package nt

import "sync"

// 函数 ↔ schema 归属（v1.2.18）。
//
// 背景：FUNCEXPR 分支原本只用 procMap[fid] 拿函数**名**，而 procMap 只读
// pg_proc 的 oid + proname（见 catalog.BuildProcNameMap），**不含 pronamespace**。
// 于是 ntTypmodCastSpec 对 name == "numeric" 一律按 PG 内置语义解码 typmod：
//
//	CREATE FUNCTION myschema.numeric(numeric, integer) RETURNS numeric ...
//	-- 某默认值/CHECK 里调用 myschema.numeric(col, 2)
//	v1.2.17 输出：CAST(col AS numeric)      ← 把函数调用悄悄变成了类型转换
//
// 这比渲染成非法 SQL 更糟：非法 SQL 至少会报错，而静默改写语义不会。
//
// 修法：额外维护一份 oid → nspname，只让**系统 schema 下**的同名函数走 typmod 分支；
// 用户 schema 下的同名函数退回通用 name(a, b, ...) 渲染（语义正确，即使长得不像原调用）。
//
// 为什么不合并进 procMap：procMap 被大量调用点当作"函数名"使用（单参转型、
// 通用函数渲染、算符参数类型等），改类型会波及整条链路。新增一份并行映射的
// 成本更低，也更容易在缺失时安全退化（映射为空 → 全部按用户函数处理 → 不误判）。

var (
	// procNamespacesMu 保护全局注入状态；SetProcNamespaces 可能被不同目录扫描路径调用。
	procNamespacesMu sync.RWMutex
	// procNamespaces：函数 OID → schema 名（仅用于区分系统函数与用户同名函数）。
	procNamespaces map[uint32]string
	// systemSchemaNames：被视为"系统 schema"的名字集合（pg_catalog / sys / sys_catalog）。
	systemSchemaNames = map[string]bool{
		"pg_catalog":  true,
		"sys":         true,
		"sys_catalog": true,
		"pg_toast":    true,
	}
)

// SetProcNamespaces：注入函数 OID → schema 名映射（由 catalog 层在构建 procMap 时一并提供）。
// nil 表示尚未注入，保持旧的系统函数兼容语义；非 nil 映射（包括空映射）表示目录
// 信息已提供，此时未知 OID 必须按非系统函数处理，不能静默改写成 CAST。
// 映射会复制后保存，避免调用方后续修改全局状态。
func SetProcNamespaces(m map[uint32]string) {
	var copied map[uint32]string
	if m != nil {
		copied = make(map[uint32]string, len(m))
		for oid, nsp := range m {
			copied[oid] = nsp
		}
	}
	procNamespacesMu.Lock()
	procNamespaces = copied
	procNamespacesMu.Unlock()
}

// procNamespaceState 一次读取 namespace 及注入状态，避免门控与限定名读取之间被重注入。
type procNamespaceState struct {
	injected bool
	known    bool
	schema   string
}

func getProcNamespaceState(oid uint32) procNamespaceState {
	procNamespacesMu.RLock()
	defer procNamespacesMu.RUnlock()
	if procNamespaces == nil {
		return procNamespaceState{}
	}
	nsp, ok := procNamespaces[oid]
	return procNamespaceState{injected: true, known: ok, schema: nsp}
}

// isSystemProc：该函数是否属于系统 schema。
//
//   - procNamespaces == nil（目录未提供该映射）：返回 true（向后兼容）
//   - 命中且 schema 是系统 schema：true
//   - 命中但 schema 是用户 schema：false
//   - 非 nil 映射中未命中：false（未知归属不能安全改写成 CAST）
func isSystemProc(oid uint32) bool {
	ns := getProcNamespaceState(oid)
	return !ns.injected || (ns.known && systemSchemaNames[ns.schema])
}

// ResetProcNamespaces：清空注入（单测用，保证用例间互不影响）。
func ResetProcNamespaces() {
	procNamespacesMu.Lock()
	procNamespaces = nil
	procNamespacesMu.Unlock()
}

// ProcNamespacesInjected：是否已执行注入步骤（未注入为 false）。
//
// true 只代表调用方执行过 SetProcNamespaces，不代表映射内容可用。空映射同样是
// 已注入状态，此时未知 OID 不走系统 typmod 分支。本探针仅供顺序断言使用。
func ProcNamespacesInjected() bool {
	procNamespacesMu.RLock()
	defer procNamespacesMu.RUnlock()
	return procNamespaces != nil
}
