package pgwire

import (
	"encoding/binary"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

const (
	oidBool        = 16
	oidInt8        = 20
	oidInt2        = 21
	oidInt4        = 23
	oidText        = 25
	oidUnknown     = 705
	oidVarchar     = 1043
	oidTimestamptz = 1184
	oidNumeric     = 1700

	textFormat   = 0
	binaryFormat = 1
)

// wireType gives the OID, size and type modifier a column is described with.
func wireType(t value.Type) (oid, size, mod int) {
	switch t.Kind {
	case value.Bool:
		return oidBool, 1, -1
	case value.Int:
		if t.Mod == 4 {
			return oidInt4, 4, -1
		}
		return oidInt8, 8, -1
	case value.Numeric:
		return oidNumeric, -1, (38<<16 | t.Mod) + 4
	case value.Time:
		return oidTimestamptz, 8, -1
	}
	return oidText, -1, -1
}

// formatOf applies the protocol's rule for format codes: none means text, one
// covers every column.
func formatOf(formats []int, i int) int {
	switch len(formats) {
	case 0:
		return textFormat
	case 1:
		return formats[0]
	}
	return formats[i]
}

func checkFormats(cols []flow.Column, formats []int) error {
	if cols == nil {
		return nil
	}
	if len(formats) > 1 && len(formats) != len(cols) {
		return sql.Errorf("08P01", "%d result formats for %d columns", len(formats), len(cols))
	}
	for i, c := range cols {
		switch {
		case formatOf(formats, i) == textFormat:
		case c.Type.Kind != value.Bool && c.Type.Kind != value.Int && c.Type.Kind != value.Text:
			return sql.Errorf(sql.CodeUnsupported,
				"binary results are not supported for %s (column %q), ask for text format", c.Type, c.Name)
		}
	}
	return nil
}

func rowDescription(cols []flow.Column, formats []int) buffer {
	m := buffer{}.int16(len(cols))
	for i, c := range cols {
		oid, size, mod := wireType(c.Type)
		m = m.str(c.Name).int32(0).int16(0).int32(oid).int16(size).int32(mod).int16(formatOf(formats, i))
	}
	return m
}

func dataRow(cols []flow.Column, row value.Row, formats []int) buffer {
	m := buffer{}.int16(len(row))
	for i, v := range row {
		switch {
		case v.IsNull():
			m = m.int32(-1)
		case formatOf(formats, i) == textFormat || v.Kind == value.Text:
			s := value.Format(v, cols[i].Type)
			m = append(m.int32(len(s)), s...)
		case v.Kind == value.Bool:
			m = append(m.int32(1), byte(v.I))
		case cols[i].Type.Mod == 4:
			m = m.int32(4).int32(int(v.I))
		default:
			m = binary.BigEndian.AppendUint64(m.int32(8), uint64(v.I))
		}
	}
	return m
}

// param turns a bound parameter into the untyped text the parser accepts.
func param(raw []byte, format, oid int) (value.Value, error) {
	if format == textFormat {
		return textParam(raw)
	}
	width := map[int]int{oidBool: 1, oidInt2: 2, oidInt4: 4, oidInt8: 8}[oid]
	switch {
	case oid == oidText || oid == oidVarchar || oid == oidUnknown:
		return textParam(raw)
	case width == 0:
		return value.Value{}, sql.Errorf(sql.CodeUnsupported,
			"binary parameters of type OID %d are not supported, send text format", oid)
	case len(raw) != width:
		return value.Value{}, sql.Errorf("22P03", "incorrect binary data format in a parameter")
	case oid == oidBool:
		return value.OfText(strconv.FormatBool(raw[0] != 0)), nil
	}
	var n int64
	switch width {
	case 2:
		n = int64(int16(binary.BigEndian.Uint16(raw)))
	case 4:
		n = int64(int32(binary.BigEndian.Uint32(raw)))
	default:
		n = int64(binary.BigEndian.Uint64(raw))
	}
	return value.OfText(strconv.FormatInt(n, 10)), nil
}

func textParam(raw []byte) (value.Value, error) {
	s := string(raw)
	if !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return value.Value{}, sql.Errorf("22021", "invalid byte sequence for encoding UTF8")
	}
	return value.OfText(s), nil
}
