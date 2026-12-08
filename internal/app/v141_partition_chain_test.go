package app

// v1.4.1 回归：单叶子多级分区需补齐 root..直接父 的整条祖先链 DDL。

import (
	"testing"

	"pg2sql/internal/engine"
)

func TestV141PartitionAncestorChain(t *testing.T) {
	root := &engine.TableMeta{OID: 100, RelKind: "p", ChildOIDs: []uint32{101, 103}}
	mid := &engine.TableMeta{OID: 101, RelKind: "p", ChildOIDs: []uint32{102}}
	leaf3 := &engine.TableMeta{OID: 102, RelKind: "r"}
	leaf2 := &engine.TableMeta{OID: 103, RelKind: "r"}
	m := map[uint32]*engine.TableMeta{100: root, 101: mid, 102: leaf3, 103: leaf2}

	// 3 层：root(p) → mid(p) → leaf
	got := partitionAncestorChain(m, root, leaf3)
	if len(got) != 2 || got[0].OID != 100 || got[1].OID != 101 {
		t.Fatalf("3 层祖先链错误: %d 项", len(got))
	}
	// 2 层：root(p) → leaf，仅 root 一个祖先
	got = partitionAncestorChain(m, root, leaf2)
	if len(got) != 1 || got[0].OID != 100 {
		t.Fatalf("2 层祖先链错误: %d 项", len(got))
	}
	// 未命中返回 nil
	orphan := &engine.TableMeta{OID: 999, RelKind: "r"}
	if got := partitionAncestorChain(m, root, orphan); got != nil {
		t.Fatalf("不存在的叶子应返回 nil，got %d 项", len(got))
	}
}
