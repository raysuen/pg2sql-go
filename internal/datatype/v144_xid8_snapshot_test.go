// v1.4.4（九审 P2）：xid8 / pg_snapshot 解码器回归。
//
// DDL 早已识别 xid8/pg_snapshot（app/ddlgen.go），但 Decoders 未注册 → 数据落
// DecodeDefault 输出 \x hex，xid8in/pg_snapshot_in 拒收 → 整列回灌失败。
// 下列字节取自 PG18 实库（xid8 '700000000'、pg_snapshot '100:200:150,160'）。
//
// Author: raysuen
package datatype

import (
	"encoding/hex"
	"strings"
	"testing"
)

func v144Hex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func TestV144Xid8RealPG(t *testing.T) {
	defer resetDefaultHits()()
	// 700000000 = 0x29B92700，小端 8B。
	raw := v144Hex("0027b92900000000")
	if got := DecodeValue(5069, raw); got != "700000000" {
		t.Fatalf("xid8 = %q, want 700000000（旧实现输出 \\x hex）", got)
	}
	// 大于 2^31 的全事务 ID 必须按无符号输出。
	if got := DecodeValue(5069, v144Hex("ffffffff00000000")); got != "4294967295" {
		t.Fatalf("xid8 无符号 = %q, want 4294967295", got)
	}
	if s := DefaultHitSnapshot(); s != "" {
		t.Fatalf("合法 xid8 不应降级：%q", s)
	}
}

func TestV144Xid8ShortDatumAccounting(t *testing.T) {
	defer resetDefaultHits()()
	raw := v144Hex("0027b929") // 仅 4B
	got := DecodeValue(5069, raw)
	if want := `\x` + hex.EncodeToString(raw); got != want {
		t.Fatalf("短 xid8 须 hex 兜底：got=%q want=%q", got, want)
	}
	if s := DefaultHitSnapshot(); !strings.Contains(s, "5069") {
		t.Fatalf("短 xid8 未记账：%q", s)
	}
}

func TestV144PgSnapshotRealPG(t *testing.T) {
	defer resetDefaultHits()()
	// 1B varlena 头(0x4b,total=37) + [nxip=2][xmin=100][xmax=200][xip=150,160]。
	raw := v144Hex("4b020000006400000000000000c8000000000000009600000000000000a000000000000000")
	if got := DecodeValue(5038, raw); got != "100:200:150,160" {
		t.Fatalf("pg_snapshot = %q, want 100:200:150,160（旧输出 \\x hex）", got)
	}
	if s := DefaultHitSnapshot(); s != "" {
		t.Fatalf("合法 pg_snapshot 不应降级：%q", s)
	}
}

func TestV144Xid8PgSnapshotArrays(t *testing.T) {
	defer resetDefaultHits()()
	x8 := v144Hex("0027b92900000000")
	if got := DecodeValue(271, makeArray1D(5069, x8)); got != "{700000000}" {
		t.Fatalf("xid8[] = %q, want {700000000}", got)
	}
	snap := v144Hex("4b020000006400000000000000c8000000000000009600000000000000a000000000000000")
	if got := DecodeValue(5039, makeArray1D(5038, snap)); got != `{"100:200:150,160"}` {
		t.Fatalf("pg_snapshot[] = %q, want {\"100:200:150,160\"}", got)
	}
}
