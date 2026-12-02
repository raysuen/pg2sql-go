// v1.4.3（三审 A1）：单文件导出"唯一表兜底"的身份校验回归。
// 旧实现无条件把目录中唯一的表当成目标文件所属表；relfilenode 明确不符时
// 用错元数据会列错位/静默导出垃圾。
package app

import (
	"testing"

	"pg2sql/internal/engine"
)

func TestV143SingleTableFallbackRejectsMismatchedRelfilenode(t *testing.T) {
	only := &engine.TableMeta{OID: 1, Schema: "public", RelName: "t", RelFileNode: 20001}
	tables := map[string]*engine.TableMeta{tableMetaKey(only): only}
	if tm, err := resolveSingleTargetTable(tables, "/data/base/1/30003", ""); err == nil || tm != nil {
		t.Fatalf("唯一表 relfilenode 不符必须拒绝: tm=%v err=%v", tm, err)
	}
	// 段号后缀属于同一 relfilenode，允许兜底
	if tm, err := resolveSingleTargetTable(tables, "/data/base/1/20001.2", ""); err != nil || tm != only {
		t.Fatalf("分片文件应允许唯一表兜底: tm=%v err=%v", tm, err)
	}
	unknown := &engine.TableMeta{OID: 2, Schema: "public", RelName: "u"}
	// relfilenode 未知（0）或文件名非数字时保留既有兜底
	if tm, err := resolveSingleTargetTable(map[string]*engine.TableMeta{tableMetaKey(unknown): unknown}, "/data/custom.img", ""); err != nil || tm != unknown {
		t.Fatalf("非数字文件名应保留兜底: tm=%v err=%v", tm, err)
	}
	if tm, err := resolveSingleTargetTable(map[string]*engine.TableMeta{tableMetaKey(unknown): unknown}, "/data/base/1/77777", ""); err != nil || tm != unknown {
		t.Fatalf("relfilenode 未知时应保留兜底: tm=%v err=%v", tm, err)
	}
}
