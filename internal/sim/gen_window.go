package sim

import "github.com/pushpam2404/minusone/internal/value"

// window writes a window function. Where ties would let the answer vary, every
// column takes part in the order.
func (g *Gen) window(sc scope) (string, value.Kind) {
	over := "over ("
	if g.chance(2) {
		over += "partition by " + g.expr(sc, pick(g, kinds...), 0) + " "
	}
	k := pick(g, value.Int, value.Numeric, value.Text, value.Time)
	order := "order by " + g.expr(sc, k, 0) + pick(g, "", " desc", " nulls first", " desc nulls last")
	arg := g.expr(sc, k, 1)
	switch g.rng.IntN(3) {
	case 0:
		return pick(g, "rank()", "dense_rank()", "count(*)") + " " + over + order + ")", value.Int
	case 1:
		if g.chance(3) {
			order = ""
		}
		frame := ""
		if order != "" {
			// Frames that take ties together.
			frame = pick(g, "", "", " range between current row and unbounded following", " groups 1 preceding", " groups between 1 following and 2 following")
			if k == value.Int || k == value.Numeric {
				frame = pick(g, frame, " range between 2 preceding and 1 following", " range 3 preceding", " range between 1 following and unbounded following")
			}
		}
		return pick(g, "min", "max") + "(" + arg + ") " + over + order + frame + ")", k
	}
	for _, c := range sc {
		order += ", " + c.name
	}
	if g.chance(2) {
		return pick(g, "lag", "lead") + "(" + arg + pick(g, "", ", 1", ", 2") + ") " + over + order + ")", k
	}
	frame := pick(g, "", " rows 1 preceding", " rows between 1 preceding and 2 following",
		" rows between current row and unbounded following", " rows between unbounded preceding and 1 preceding")
	if g.chance(2) {
		return pick(g, "first_value", "last_value", "min") + "(" + arg + ") " + over + order + frame + ")", k
	}
	n := g.expr(sc, value.Int, 0)
	return pick(g, "row_number()", "count(*)", "count("+n+")") + " " + over + order + ")", value.Int
}

