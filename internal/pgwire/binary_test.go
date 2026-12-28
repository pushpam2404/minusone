package pgwire

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/pushpam2404/minusone/internal/value"
)

func TestNumericBinary(t *testing.T) {
	for _, s := range []string{
		"0", "1", "-1", "10000", "-100000000.00", "0.0001", "-0.00001", "0.5", "12.34", "123456789.123", "0.00000",
		"99999999999999999999999999999999.999999",
	} {
		n, scale, _ := value.ParseDecimal(s)
		b := binaryNumeric(value.Format(value.OfBig(n), value.Decimal(scale)), scale)
		got, err := binaryText(b, oidNumeric)
		if err != nil {
			t.Fatal(s, err)
		}
		back, backScale, ok := value.ParseDecimal(got)
		if !ok || backScale != scale || back.Cmp(n) != 0 {
			t.Errorf("%s came back as %s (%x)", s, got, b)
		}
	}
	// As Postgres sends them: no zero digits at either end.
	want := string(buffer{}.int16(1).int16(-1).int16(0).int16(4).int16(1))
	if got := string(binaryNumeric("0.0001", 4)); got != want {
		t.Errorf("0.0001 is %x, want %x", got, want)
	}
	for _, bad := range [][]byte{
		nil,
		buffer{}.int16(1).int16(0).int16(0).int16(0),              // digit missing
		buffer{}.int16(1).int16(0).int16(0).int16(0).int16(10000), // not base 10000
		buffer{}.int16(0).int16(0).int16(0xC000).int16(0),         // NaN
	} {
		if _, err := binaryText(bad, oidNumeric); err == nil {
			t.Errorf("accepted %x", bad)
		}
	}
}

func TestBinaryParameters(t *testing.T) {
	eight := func(n uint64) []byte { return binary.BigEndian.AppendUint64(nil, n) }
	for _, c := range []struct {
		oid  int
		raw  []byte
		want string
	}{
		{oidInt2, []byte{0xff, 0xfe}, "-2"},
		{oidInt8, eight(math.MaxUint64), "-1"},
		{oidFloat4, buffer{}.int32(int(math.Float32bits(1.5))), "1.5"},
		{oidFloat8, eight(math.Float64bits(-0.25)), "-0.25"},
		{oidDate, buffer{}.int32(-1), "1999-12-31"},
		{oidTimestamp, eight(0), "2000-01-01 00:00:00Z"},
		{oidBool, []byte{1}, "true"},
		{oidBpchar, []byte("a "), "a "},
	} {
		if got, err := binaryText(c.raw, c.oid); err != nil || got != c.want {
			t.Errorf("oid %d: got %q, %v; want %q", c.oid, got, err, c.want)
		}
	}
	for _, n := range []uint64{math.MaxInt64, 1 << 63} { // infinity, -infinity
		if got, err := binaryText(eight(n), oidTimestamptz); err == nil {
			t.Errorf("infinity read as %s", got)
		}
	}
}
