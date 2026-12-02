package engine

import "testing"

// v1.4.2（审计 P1-2）：--fields 必须按用户给定顺序投影，且剔除未知/重复列。
func TestV142OrderedFields(t *testing.T) {
	tm := &TableMeta{Columns: []ColumnDef{
		{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "gone", Dropped: true},
	}}
	got := OrderedFields(tm, []string{"b", "a", "b", "zzz", "gone"})
	want := []string{"b", "a"}
	if len(got) != len(want) {
		t.Fatalf("got %#v want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %#v want %#v", got, want)
		}
	}
	if OrderedFields(tm, nil) != nil {
		t.Fatal("未指定 --fields 时应返回 nil")
	}
}
