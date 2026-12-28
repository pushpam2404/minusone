package pgwire

import (
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

const (
	oidName      = 19
	oidJSON      = 114
	oidFloat4    = 700
	oidFloat8    = 701
	oidBpchar    = 1042
	oidDate      = 1082
	oidTimestamp = 1114

	numericNegative = 0x4000
)

// Binary timestamps and dates count from 2000-01-01.
var postgresEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// binaryValue encodes a value that is neither NULL nor text.
func binaryValue(v value.Value, t value.Type) []byte {
	switch {
	case v.Kind == value.Bool:
		return []byte{byte(v.I)}
	case v.Kind == value.Numeric:
		return binaryNumeric(value.Format(v, t), t.Mod)
	case v.Kind == value.Time:
		return binary.BigEndian.AppendUint64(nil, uint64(v.I-postgresEpoch.UnixMicro()))
	case t.Mod == 4:
		return buffer{}.int32(int(v.I))
	}
	return binary.BigEndian.AppendUint64(nil, uint64(v.I))
}

// binaryNumeric turns decimal text into Postgres's digits of base 10000: a
// count, the power of the first digit, the sign, the scale, then the digits.
func binaryNumeric(s string, scale int) []byte {
	s, negative := strings.CutPrefix(s, "-")
	whole, frac, _ := strings.Cut(s, ".")
	whole = strings.Repeat("0", (4-len(whole)%4)%4) + whole
	frac += strings.Repeat("0", (4-len(frac)%4)%4)
	all, weight := whole+frac, len(whole)/4-1
	var digits []int
	for i := 0; i < len(all); i += 4 {
		d, _ := strconv.Atoi(all[i : i+4])
		if d == 0 && len(digits) == 0 {
			weight--
			continue
		}
		digits = append(digits, d)
	}
	for len(digits) > 0 && digits[len(digits)-1] == 0 {
		digits = digits[:len(digits)-1]
	}
	sign := 0
	if negative {
		sign = numericNegative
	}
	if len(digits) == 0 {
		weight, sign = 0, 0
	}
	m := buffer{}.int16(len(digits)).int16(weight).int16(sign).int16(scale)
	for _, d := range digits {
		m = m.int16(d)
	}
	return m
}

func badBinary() error {
	return sql.Errorf("22P03", "incorrect binary data format in a parameter")
}

// binaryText reads a binary parameter as the text of the same value.
func binaryText(raw []byte, oid int) (string, error) {
	switch oid {
	case oidText, oidVarchar, oidBpchar, oidName, oidJSON, oidUnknown:
		return string(raw), nil
	case oidNumeric:
		return numericText(raw)
	}
	width := map[int]int{
		oidBool: 1, oidInt2: 2, oidInt4: 4, oidInt8: 8, oidFloat4: 4, oidFloat8: 8,
		oidDate: 4, oidTimestamp: 8, oidTimestamptz: 8,
	}[oid]
	if width == 0 {
		return "", sql.Errorf(sql.CodeUnsupported, "binary parameters of type OID %d are not supported, send text format", oid)
	}
	if len(raw) != width {
		return "", badBinary()
	}
	var bits uint64
	for _, b := range raw {
		bits = bits<<8 | uint64(b)
	}
	n := int64(bits) << (64 - 8*width) >> (64 - 8*width) // sign extended
	switch oid {
	case oidBool:
		return strconv.FormatBool(n != 0), nil
	case oidFloat4:
		return strconv.FormatFloat(float64(math.Float32frombits(uint32(bits))), 'f', -1, 32), nil
	case oidFloat8:
		return strconv.FormatFloat(math.Float64frombits(bits), 'f', -1, 64), nil
	case oidDate:
		return inRange(postgresEpoch.AddDate(0, 0, int(n)), "2006-01-02")
	case oidTimestamp, oidTimestamptz:
		// The sum wraps for infinity and other values far out, and so lands
		// outside the years that can be written.
		if n > math.MaxInt64-postgresEpoch.UnixMicro() {
			return "", sql.Errorf("22008", "timestamp out of range")
		}
		return inRange(time.UnixMicro(n+postgresEpoch.UnixMicro()).UTC(), "2006-01-02 15:04:05.999999Z07:00")
	}
	return strconv.FormatInt(n, 10), nil
}

func inRange(t time.Time, layout string) (string, error) {
	if t.Year() < 1 || t.Year() > 9999 {
		return "", sql.Errorf("22008", "timestamp out of range")
	}
	return t.Format(layout), nil
}

func numericText(raw []byte) (string, error) {
	d := &decoder{b: raw}
	count, weight, sign, scale := d.int16(), int(int16(d.int16())), d.int16(), d.int16()
	if d.bad || len(d.b) != 2*count || scale > 0x3fff {
		return "", badBinary()
	}
	if sign != 0 && sign != numericNegative {
		return "", sql.Errorf(sql.CodeUnsupported, "NaN and infinity are not supported")
	}
	digits := make([]int, count)
	for i := range digits {
		if digits[i] = d.int16(); digits[i] > 9999 {
			return "", badBinary()
		}
	}
	// group writes the digit worth 10000 to the power of e.
	var s strings.Builder
	group := func(e int) {
		n := 0
		if i := weight - e; i >= 0 && i < count {
			n = digits[i]
		}
		s.Write([]byte{byte('0' + n/1000), byte('0' + n/100%10), byte('0' + n/10%10), byte('0' + n%10)})
	}
	if sign == numericNegative {
		s.WriteByte('-')
	}
	s.WriteByte('0')
	for e := weight; e >= 0; e-- {
		group(e)
	}
	if scale > 0 {
		s.WriteByte('.')
		end := s.Len() + scale
		for e := -1; s.Len() < end; e-- {
			group(e)
		}
		return s.String()[:end], nil
	}
	return s.String(), nil
}
