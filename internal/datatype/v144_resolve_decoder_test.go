// v1.4.4（十审 P2）：resolveDecoder 域链有界迭代回归。
//
// 旧实现裸递归 resolveDecoder(td.Base,...)，pg_type.typbasetype 损坏成环时栈溢出
// 整进程崩溃。修复后与 compositeBaseOID/enumBaseOID 同一 maxTypeChainHops 上限，
// 超限返回 nil（解码落 DecodeDefault \x hex + 告警，fail-closed）。
//
// Author: raysuen
package datatype

import "testing"

func TestV144ResolveDecoderCycleBounded(t *testing.T) {
	defs := map[uint32]*TypeDef{
		100: {OID: 100, Type: 'd', Base: 101},
		101: {OID: 101, Type: 'd', Base: 100}, // 环
	}
	// 不得栈溢出/死循环；超限返回 nil。
	if dec := resolveDecoder(100, defs, nil, nil); dec != nil {
		t.Fatalf("损坏域链环须返回 nil，got 非 nil 解码器")
	}
}

func TestV144ResolveDecoderValidChain(t *testing.T) {
	defs := map[uint32]*TypeDef{
		200: {OID: 200, Type: 'd', Base: 23}, // domain over int4
	}
	if dec := resolveDecoder(200, defs, nil, nil); dec == nil {
		t.Fatalf("合法域链（domain over int4）须解析到解码器")
	}
}
