package datatype

import (
	"encoding/binary"
	"testing"
)

func int16bytes(hi int64, lo uint64) []byte {
	b := make([]byte, 16)
	binary.LittleEndian.PutUint64(b[0:8], lo)
	binary.LittleEndian.PutUint64(b[8:16], uint64(hi))
	return b
}

func TestDecodeInt16KB(t *testing.T) {
	cases := []struct {
		name string
		hi   int64
		lo   uint64
		want string
	}{
		{"int64 max", 9, 223372036854775807, "9223372036854775807"},
		{"int64 min", -9, 223372036854775808, "-9223372036854775808"},
		{"small positive", 0, 12345, "12345"},
		{"base", 0, 1000000000000000000, "1000000000000000000"},
		{"small negative", 0, 18446744073709551615 - 1000000000000000000 + 1, "-1000000000000000000"},
		{"int64 max plus one", 9, 223372036854775808, "9223372036854775808"},
		{"int64 min minus one", -9, 223372036854775809, "-9223372036854775809"},
		{"28 digit positive", 9999999999, 999999999999999999, "9999999999999999999999999999"},
		{"27 digit negative", -999999999, 999999999999999999, "-999999999999999999999999999"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := DecodeInt16KB(int16bytes(c.hi, c.lo)); got != c.want {
				t.Fatalf("got %s, want %s", got, c.want)
			}
		})
	}
}
