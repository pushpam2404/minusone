// Package sql turns text into syntax trees for the subset of SQL that minusone
// can keep up to date. Everything else is refused with a clear message.
package sql

import (
	"fmt"

	"github.com/pushpam2404/minusone/internal/value"
)

// Error carries the Postgres error code that drivers look at.
type Error struct {
	Code string
	Msg  string
	Pos  int // 1-based character offset, 0 when unknown
}

func (e *Error) Error() string { return e.Msg }

// Postgres error codes used across the engine.
const (
	CodeSyntax        = "42601"
	CodeUnsupported   = "0A000"
	CodeNoTable       = "42P01"
	CodeNoColumn      = "42703"
	CodeAmbiguous     = "42702"
	CodeDuplicate     = "42P07"
	CodeNoFunction    = "42883"
	CodeTypeMismatch  = "42804"
	CodeGrouping      = "42803"
	CodeUnique        = "23505"
	CodeNotNull       = "23502"
	CodeDivByZero     = "22012"
	CodeOutOfRange    = "22003"
	CodeBadText       = "22P02"
	CodeDependent     = "2BP01"
	CodeWrongObject   = "42809"
	CodeSerialization = "40001"
	CodeInTx          = "25001"
	CodeReadOnly      = "25006"
	CodeInternal      = "XX000"
	CodeCorrupt       = "XX001"
)

// Errorf builds an Error.
func Errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Statement is any parsed statement.
type Statement interface{ statement() }

type (
	// ColumnDef is a column in CREATE TABLE.
	ColumnDef struct {
		Name    string
		Type    value.Type
		NotNull bool
	}
	CreateTable struct {
		Name    string
		Columns []ColumnDef
		Key     []string
	}
	CreateView struct {
		Name  string
		Query *Query
		Text  string // the query as written, stored in the catalog
	}
	Drop struct {
		Name     string
		View     bool
		IfExists bool
	}
	Insert struct {
		Table   string
		Columns []string
		Rows    [][]Expr
	}
	Assignment struct {
		Column string
		Value  Expr
	}
	Update struct {
		Table string
		Set   []Assignment
		Where Expr
	}
	Delete struct {
		Table string
		Where Expr
	}
	Begin    struct{}
	Commit   struct{}
	Rollback struct{}
	// Set is accepted and ignored: drivers send it on connect.
	Set struct{}
	// Show answers SHOW TABLES, SHOW VIEWS and SHOW <setting>.
	Show    struct{ What string }
	Explain struct{ Query *Query }
	// Subscribe streams the changes of a table or view.
	Subscribe struct{ Name string }
)

func (*CreateTable) statement() {}
func (*CreateView) statement()  {}
func (*Drop) statement()        {}
func (*Insert) statement()      {}
func (*Update) statement()      {}
func (*Delete) statement()      {}
func (*Begin) statement()       {}
func (*Commit) statement()      {}
func (*Rollback) statement()    {}
func (*Set) statement()         {}
func (*Show) statement()        {}
func (*Explain) statement()     {}
func (*Subscribe) statement()   {}
func (*Query) statement()       {}

// Query is one or more SELECTs glued by UNION ALL, plus ordering.
type Query struct {
	With    []CTE
	Selects []*Select
	OrderBy []OrderItem
	Limit   Expr
	Offset  Expr
}

type CTE struct {
	Name  string
	Query *Query
}

type OrderItem struct {
	Expr       Expr
	Desc       bool
	NullsFirst bool
}

type Select struct {
	Distinct bool
	Items    []SelectItem
	From     []FromItem // the first has no join kind
	Where    Expr
	GroupBy  []Expr
	Having   Expr
}

// SelectItem is an expression, or * when Expr is nil.
type SelectItem struct {
	Expr  Expr
	Alias string
	Table string // for table.*
}

type FromItem struct {
	Table string
	Sub   *Query
	Alias string
	Left  bool // LEFT JOIN; otherwise inner
	On    Expr
}

// Expr is a scalar or aggregate expression.
type Expr interface{ expr() }

type (
	Column struct {
		Table, Name string
		Pos         int
	}
	// Literal is a constant. A quoted string is Untyped until something next to
	// it decides what it is.
	Literal struct {
		Value   value.Value
		Type    value.Type
		Untyped bool
	}
	Unary struct {
		Op string // "-" or "not"
		X  Expr
	}
	Binary struct {
		Op   string
		L, R Expr
	}
	IsNull struct {
		X   Expr
		Not bool
	}
	In struct {
		X    Expr
		List []Expr
	}
	Like struct {
		X, Pattern Expr
		Fold       bool
	}
	When struct{ Cond, Then Expr }
	Case struct {
		Whens []When
		Else  Expr
	}
	Cast struct {
		X  Expr
		To value.Type
	}
	Call struct {
		Name     string
		Args     []Expr
		Star     bool
		Distinct bool
		Pos      int
	}
)

func (*Column) expr()  {}
func (*Literal) expr() {}
func (*Unary) expr()   {}
func (*Binary) expr()  {}
func (*IsNull) expr()  {}
func (*In) expr()      {}
func (*Like) expr()    {}
func (*Case) expr()    {}
func (*Cast) expr()    {}
func (*Call) expr()    {}
