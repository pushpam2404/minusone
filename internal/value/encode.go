package value

import (
	"encoding/binary"
	"errors"
	"math/big"
	"math/bits"
	"strings"
)

// Encoded values are self-delimiting, and comparing the bytes compares the
// values. That lets one ordered store serve lookups, prefix scans and MIN.
//
//	0x02 0x03      false, true
//	0x08 .. 0x18   integers: the tag holds sign and length, small numbers stay small
//	0x20 0x21      negative and non-negative numeric
//	0x30           text, with 0x00 escaped
//	0x40           time
//	0x50           NULL, which sorts last
const (
	tagFalse  = 0x02
	tagTrue   = 0x03
	tagInt    = 0x10 // tagInt+n: non-negative of n bytes; tagInt-1-n: negative
	tagNumNeg = 0x20
	tagNumPos = 0x21
	tagText   = 0x30
	tagTime   = 0x40
	tagNull   = 0x50
)

var errEncoding = errors.New("malformed row encoding")

// Append adds the encoding of v to b.
func Append(b []byte, v Value) []byte {
	switch v.Kind {
	case Null:
		return append(b, tagNull)
	case Bool:
		return append(b, tagFalse+byte(v.I))
	case Int:
		u, flip := uint64(v.I), byte(0)
		if v.I < 0 {
			u, flip = ^u, 0xff
		}
		n := (bits.Len64(u) + 7) / 8
		if v.I < 0 {
			b = append(b, byte(tagInt-1-n))
		} else {
			b = append(b, byte(tagInt+n))
		}
		for i := n - 1; i >= 0; i-- {
			b = append(b, byte(u>>(8*i))^flip)
		}
		return b
	case Numeric:
		mag := v.N.Bytes()
		size := [2]byte{byte(len(mag) >> 8), byte(len(mag))}
		if v.N.Sign() >= 0 {
			return append(append(b, tagNumPos, size[0], size[1]), mag...)
		}
		b = append(b, tagNumNeg, ^size[0], ^size[1])
		for _, c := range mag {
			b = append(b, ^c)
		}
		return b
	case Text:
		b = append(b, tagText)
		s := v.S
		for {
			i := strings.IndexByte(s, 0)
			if i < 0 {
				break
			}
			b = append(append(b, s[:i]...), 0, 0xff)
			s = s[i+1:]
		}
		return append(append(b, s...), 0, 1)
	default:
		return binary.BigEndian.AppendUint64(append(b, tagTime), uint64(v.I)^1<<63)
	}
}

// AppendRow adds every value of the row to b.
func AppendRow(b []byte, r Row) []byte {
	for _, v := range r {
		b = Append(b, v)
	}
	return b
}

// Key encodes a row on its own.
func Key(r Row) string { return string(AppendRow(make([]byte, 0, 16*len(r)), r)) }

// AppendDesc adds v so that larger values sort first.
func AppendDesc(b []byte, v Value) []byte {
	from := len(b)
	b = Append(b, v)
	invert(b[from:])
	return b
}

func invert(b []byte) {
	for i := range b {
		b[i] = ^b[i]
	}
}

// DecodeDesc reads one value written by AppendDesc that fills all of s.
func DecodeDesc(s string) (Value, error) {
	b := []byte(s)
	invert(b)
	v, _, err := Decode(string(b))
	return v, err
}

// Decode reads one value and returns what follows it.
func Decode(s string) (Value, string, error) {
	if s == "" {
		return Value{}, "", errEncoding
	}
	tag := s[0]
	s = s[1:]
	switch {
	case tag == tagNull:
		return Value{}, s, nil
	case tag == tagFalse || tag == tagTrue:
		return OfBool(tag == tagTrue), s, nil
	case tag >= tagInt-1-8 && tag <= tagInt+8:
		n, flip := int(tag)-tagInt, byte(0)
		if tag < tagInt {
			n, flip = tagInt-1-int(tag), 0xff
		}
		if len(s) < n {
			return Value{}, "", errEncoding
		}
		var u uint64
		for i := range n {
			u = u<<8 | uint64(s[i]^flip)
		}
		if tag < tagInt {
			u = ^u
		}
		return OfInt(int64(u)), s[n:], nil
	case tag == tagNumPos || tag == tagNumNeg:
		if len(s) < 2 {
			return Value{}, "", errEncoding
		}
		var flip byte
		if tag == tagNumNeg {
			flip = 0xff
		}
		n := int(s[0]^flip)<<8 | int(s[1]^flip)
		s = s[2:]
		if len(s) < n {
			return Value{}, "", errEncoding
		}
		mag := []byte(s[:n])
		out := new(big.Int)
		if tag == tagNumNeg {
			invert(mag)
			out.Neg(out.SetBytes(mag))
		} else {
			out.SetBytes(mag)
		}
		return OfBig(out), s[n:], nil
	case tag == tagText:
		var sb strings.Builder
		for {
			i := strings.IndexByte(s, 0)
			if i < 0 || i+1 >= len(s) {
				return Value{}, "", errEncoding
			}
			end := s[i+1] == 1
			if end && sb.Len() == 0 {
				return OfText(s[:i]), s[i+2:], nil
			}
			sb.WriteString(s[:i])
			s = s[i+2:]
			if end {
				return OfText(sb.String()), s, nil
			}
			sb.WriteByte(0)
		}
	case tag == tagTime:
		if len(s) < 8 {
			return Value{}, "", errEncoding
		}
		var u uint64
		for i := range 8 {
			u = u<<8 | uint64(s[i])
		}
		return OfTime(int64(u ^ 1<<63)), s[8:], nil
	}
	return Value{}, "", errEncoding
}

// DecodeRow reads values until s is empty.
func DecodeRow(s string) (Row, error) {
	row := make(Row, 0, 8)
	for s != "" {
		v, rest, err := Decode(s)
		if err != nil {
			return nil, err
		}
		row, s = append(row, v), rest
	}
	return row, nil
}
