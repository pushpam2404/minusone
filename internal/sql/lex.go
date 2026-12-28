package sql

import (
	"strconv"
	"strings"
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

func lex(s string) ([]token, error) {
	var out []token
	for i := 0; i < len(s); {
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
