package objects

import (
	"encoding/binary"
	"encoding/hex"
	"reflect"
	"testing"
)

func TestParseLargeObjectACLLowerBoundAndPrivilegeOrder(t *testing.T) {
	payload := make([]byte, 32)
	binary.LittleEndian.PutUint32(payload[0:], 1)
	binary.LittleEndian.PutUint32(payload[8:], 1033)
	binary.LittleEndian.PutUint32(payload[12:], 1)
	binary.LittleEndian.PutUint32(payload[16:], 2)
	binary.LittleEndian.PutUint32(payload[20:], 42)
	binary.LittleEndian.PutUint32(payload[28:], 0x000f000f)
	raw := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(raw, uint32(len(payload)+4)<<2)
	copy(raw[4:], payload)

	got, err := parseLargeObjectACL(raw, 12)
	if err != nil {
		t.Fatal(err)
	}
	want := []LargeObjectGrant{{
		GranteeOID:   42,
		Privileges:   []string{"INSERT", "SELECT", "UPDATE", "DELETE"},
		GrantOptions: []string{"INSERT", "SELECT", "UPDATE", "DELETE"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ACL layout/order mismatch: got=%+v want=%+v", got, want)
	}
}

func TestParseLargeObjectACLPG17SeparateGrantOptions(t *testing.T) {
	payload := make([]byte, 36)
	binary.LittleEndian.PutUint32(payload[0:], 1)
	binary.LittleEndian.PutUint32(payload[8:], 1033)
	binary.LittleEndian.PutUint32(payload[12:], 1)
	binary.LittleEndian.PutUint32(payload[16:], 1)
	binary.LittleEndian.PutUint32(payload[20:], 42)
	binary.LittleEndian.PutUint32(payload[28:], 0x00000006) // SELECT | UPDATE
	binary.LittleEndian.PutUint32(payload[32:], 0x00000008) // DELETE grant option
	raw := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint32(raw, uint32(len(payload)+4)<<2)
	copy(raw[4:], payload)

	got, err := parseLargeObjectACL(raw, 18)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !reflect.DeepEqual(got[0].Privileges, []string{"SELECT", "UPDATE"}) ||
		!reflect.DeepEqual(got[0].GrantOptions, []string{"DELETE"}) {
		t.Fatalf("PG17+ ACL privilege split mismatch: %+v", got)
	}
}

// PG18 真实 pg_largeobject_metadata 行：owner 与 reader 均被授予 SELECT、UPDATE。
// 该 aclitem[] 使用 1B 短 varlena 头（总长 0x6b），权限位为 0x06；旧映射误输出
// UPDATE、INSERT，无法回灌为源库 ACL。
func TestParseLargeObjectACLPG18ShortVarlenaAndModeBits(t *testing.T) {
	raw, err := hex.DecodeString("6b01000000000000000904000002000000010000000140000001400000060000000000000002400000014000000600000000000000")
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseLargeObjectACL(raw, 18)
	if err != nil {
		t.Fatal(err)
	}
	want := []LargeObjectGrant{
		{GranteeOID: 16385, Privileges: []string{"SELECT", "UPDATE"}},
		{GranteeOID: 16386, Privileges: []string{"SELECT", "UPDATE"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PG18 real ACL mismatch: got=%+v want=%+v", got, want)
	}
}
