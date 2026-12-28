package sql

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

type tokenKind uint8

const (
	tEOF tokenKind = iota
	tWord
	tQuoted // "identifier"
	tString
	tNumber
	tParam
	tOp
)

type token struct {
	kind tokenKind
	text string // words are lower case
	pos  int
}

func syntax(pos int, format string, args ...any) *Error {
	e := Errorf(CodeSyntax, format, args...)
	e.Pos = pos + 1
	return e
}

func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

var operators = []string{"<=", ">=", "<>", "!=", "||", "::", "<", ">", "=", "+", "-", "*", "/", "%", "(", ")", ",", ".", ";"}

// maxTokens keeps a message of tiny tokens from taking many times its size in memory.
const maxTokens = 4_000_000

func lex(s string) ([]token, error) {
	var out []token
	for i := 0; i < len(s); {
		if len(out) == maxTokens {
			return nil, Errorf("54000", "statement has more than %d words and symbols, split it up", maxTokens)
		}
		c, start := s[i], i
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case strings.HasPrefix(s[i:], "--"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case strings.HasPrefix(s[i:], "/*"):
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return nil, syntax(start, "unterminated comment")
			}
			i += end + 4
		case (c == 'e' || c == 'E') && i+1 < len(s) && s[i+1] == '\'':
			text, end, err := escaped(s, i+2)
			if err != nil {
				return nil, err
			}
			i = end
			out = append(out, token{tString, text, start})
		case isLetter(c):
			for i < len(s) && (isLetter(s[i]) || isDigit(s[i])) {
				i++
			}
			out = append(out, token{tWord, strings.ToLower(s[start:i]), start})
		case isDigit(c) || c == '.' && i+1 < len(s) && isDigit(s[i+1]):
			for i < len(s) && (isDigit(s[i]) || s[i] == '.') {
				i++
			}
			if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
				j := i + 1
				if j < len(s) && (s[j] == '+' || s[j] == '-') {
					j++
				}
				if j < len(s) && isDigit(s[j]) {
					for i = j; i < len(s) && isDigit(s[i]); i++ {
					}
				}
			}
			out = append(out, token{tNumber, s[start:i], start})
		case c == '\'' || c == '"':
			var sb strings.Builder
			for i++; ; i++ {
				if i >= len(s) {
					return nil, syntax(start, "unterminated quoted string")
				}
				if s[i] == c {
					if i+1 >= len(s) || s[i+1] != c {
						break
					}
					i++
				}
				sb.WriteByte(s[i])
			}
			i++
			kind := tString
			if c == '"' {
				if sb.Len() == 0 {
					return nil, syntax(start, "zero-length delimited identifier")
				}
				kind = tQuoted
			}
			out = append(out, token{kind, sb.String(), start})
		case c == '$' && i+1 < len(s) && isDigit(s[i+1]):
			for i++; i < len(s) && isDigit(s[i]); i++ {
			}
			out = append(out, token{tParam, s[start+1 : i], start})
		default:
			for _, op := range operators {
				if strings.HasPrefix(s[i:], op) {
					out = append(out, token{tOp, op, start})
					i += len(op)
					break
				}
			}
			if i == start {
				return nil, syntax(start, "unexpected character %s", strconv.QuoteRune([]rune(s[i:])[0]))
			}
		}
	}
	return append(out, token{tEOF, "", len(s)}), nil
}

// escaped reads the rest of an E'...' string and returns where it ends.
func escaped(s string, i int) (string, int, error) {
	start := i - 2
	var sb strings.Builder
	for i < len(s) {
		c := s[i]
		i++
		if c == '\'' {
			if i == len(s) || s[i] != '\'' {
				if !utf8.ValidString(sb.String()) || strings.Contains(sb.String(), "\x00") {
					return "", 0, syntax(start, "invalid byte sequence in an escape string")
				}
				return sb.String(), i, nil
			}
			i++
		}
		if c != '\\' || i == len(s) {
			sb.WriteByte(c)
			continue
		}
		c = s[i]
		i++
		digits, base := 0, 16
		switch c {
		case 'b', 'f', 'n', 'r', 't':
			sb.WriteByte(map[byte]byte{'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t'}[c])
			continue
		case 'x':
			digits = 2
		case 'u':
			digits = 4
		case 'U':
			digits = 8
		default:
			if c < '0' || c > '7' {
				sb.WriteByte(c)
				continue
			}
			digits, base = 3, 8
			i--
		}
		end := i
		for end < len(s) && end < i+digits {
			if _, err := strconv.ParseUint(s[end:end+1], base, 8); err != nil {
				break
			}
			end++
		}
		n, err := strconv.ParseUint(s[i:end], base, 32)
		if err != nil || digits >= 4 && end != i+digits {
			return "", 0, syntax(start, "invalid escape in an E'...' string")
		}
		if digits >= 4 {
			sb.WriteRune(rune(n))
		} else {
			sb.WriteByte(byte(n))
		}
		i = end
	}
	return "", 0, syntax(start, "unterminated quoted string")
}
