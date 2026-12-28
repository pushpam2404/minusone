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
	// Missing is the name that was not found. An enclosing query may know it.
	Missing *Column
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
	CodeForeignKey    = "23503"
	CodeCheck         = "23514"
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
		Default string // the expression as written, or empty
	}
	CreateTable struct {
		Name       string
		Columns    []ColumnDef
		Key        []string
		Uniques    [][]string
		Checks     []string // conditions as written
		References []Reference
	}
	// Reference is a foreign key. No Key means the primary key of Table.
	Reference struct {
		Columns  []string
		Table    string
		Key      []string
		OnDelete string // "cascade", "set null" or empty to refuse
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
		Table     string
		Columns   []string
		Rows      [][]Expr
		Query     *Query // INSERT ... SELECT, instead of Rows
		Conflict  *Conflict
		Returning []SelectItem
	}
	AlterTable struct {
		Table    string
		IfExists bool
		Actions  []AlterAction
	}
	// AlterAction adds the one column of Add, with its constraints, or drops a column.
	// With To it renames Column, or the table if there is none. Otherwise it gives
	// Column a new Default, which is empty for DROP DEFAULT.
	AlterAction struct {
		Add      *CreateTable
		Drop     string
		IfExists bool // or IF NOT EXISTS
		Column   string
		To       string
		Default  string
	}
	// Conflict is ON CONFLICT. Without Set the new row is skipped.
	Conflict struct {
		Columns []string
		Set     []Assignment
		Where   Expr
	}
	Assignment struct {
		Column string
		Value  Expr
	}
	Update struct {
		Table string
		Set   []Assignment
		Where Expr

		Returning []SelectItem
	}
	Delete struct {
		Table     string
		Where     Expr
		Returning []SelectItem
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
func (*AlterTable) statement()  {}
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

// Query is one or more SELECTs glued by UNION ALL, plus ordering. When Op is
// "except" or "intersect" there are two of them, combined by that.
type Query struct {
	With    []CTE
	Selects []*Select
	Op      string
	All     bool // EXCEPT ALL, INTERSECT ALL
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
	Distinct   bool
	DistinctOn []Expr
	Items      []SelectItem
	From       []FromItem // the first has no join kind
	Where      Expr
	GroupBy    []Expr
	Having     Expr
	Windows    map[string]*Window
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
	// LEFT JOIN, RIGHT JOIN, both for FULL JOIN, neither for an inner one.
	Left, Right bool
	On          Expr
	Using       []string // instead of On
	Natural     bool     // USING every name the two sides share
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
		Want    value.Type // set by the planner once it knows what an Untyped one is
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
		Sub  *Query // IN (SELECT ...), instead of List
	}
	// Exists is EXISTS (SELECT ...).
	Exists struct{ Query *Query }
	// Scalar is a subquery that stands for one value.
	Scalar struct{ Query *Query }
	Like   struct {
		X, Pattern Expr
		Fold       bool
	}
	// Default is DEFAULT in place of a value.
	Default struct{}
	When    struct{ Cond, Then Expr }
	Case    struct {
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
		Over     *Window
		Pos      int
	}
)

// Window is what follows OVER.
type Window struct {
	Name      string // of the window in the WINDOW clause this one starts from
	Whole     bool   // OVER name, without parentheses
	Partition []Expr
	OrderBy   []OrderItem
	Frame     *Frame // nil is the default frame
}

// Frame is BETWEEN From AND To relative to the current row, counted by Mode:
// "rows", "groups" of ties, or "range" of the ORDER BY value.
type Frame struct {
	Mode     string
	From, To int
}

// Unbounded reaches past the end of any partition.
const Unbounded = 1 << 40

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
func (*Exists) expr()  {}
func (*Scalar) expr()  {}
func (*Default) expr() {}

// Children returns the expressions directly inside x. The queries of subqueries
// are not looked into.
func Children(x Expr) []Expr {
	var out []Expr
	Rewrite(x, func(c Expr) Expr {
		out = append(out, c)
		return c
	})
	return out
}

// Rewrite returns a copy of x with f applied to every expression directly inside.
func Rewrite(x Expr, f func(Expr) Expr) Expr {
	each := func(xs []Expr) []Expr {
		var out []Expr
		for _, x := range xs {
			out = append(out, f(x))
		}
		return out
	}
	switch x := x.(type) {
	case *Unary:
		return &Unary{x.Op, f(x.X)}
	case *Binary:
		return &Binary{x.Op, f(x.L), f(x.R)}
	case *IsNull:
		return &IsNull{f(x.X), x.Not}
	case *In:
		return &In{f(x.X), each(x.List), x.Sub}
	case *Like:
		return &Like{f(x.X), f(x.Pattern), x.Fold}
	case *Case:
		c := &Case{}
		for _, w := range x.Whens {
			c.Whens = append(c.Whens, When{f(w.Cond), f(w.Then)})
		}
		if x.Else != nil {
			c.Else = f(x.Else)
		}
		return c
	case *Cast:
		return &Cast{f(x.X), x.To}
	case *Call:
		c := *x
		c.Args = each(x.Args)
		if x.Over != nil {
			w := *x.Over
			w.Partition = each(w.Partition)
			w.OrderBy = nil
			for _, o := range x.Over.OrderBy {
				o.Expr = f(o.Expr)
				w.OrderBy = append(w.OrderBy, o)
			}
			c.Over = &w
		}
		return &c
	}
	return x
}
