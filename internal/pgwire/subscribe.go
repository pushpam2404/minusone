package pgwire

import (
	"strconv"
	"strings"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

var copyEscape = strings.NewReplacer(
	`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`, "\b", `\b`, "\f", `\f`, "\v", `\v`)

// subscribe streams a relation as COPY data. It only returns with an error,
// because nothing but the client or a failure ends the stream.
func (c *conn) subscribe(name string) error {
	switch c.sess.Status() {
	case 'E':
		return sql.Errorf("25P02", "current transaction is aborted, commands ignored until end of transaction block")
	case 'T':
		return sql.Errorf(sql.CodeInTx, "SUBSCRIBE cannot run inside a transaction block")
	}
	select {
	case <-c.cancel: // meant for an earlier statement
	default:
	}
	sub, err := c.srv.e.Subscribe(name)
	if err != nil {
		return err
	}
	defer sub.Close()

	cols := sub.Relation.Columns
	head := append(buffer{}, textFormat).int16(len(cols) + 2)
	for range len(cols) + 2 {
		head = head.int16(textFormat)
	}
	c.send('H', head)
	if c.w.Flush() != nil {
		return errGone
	}
	for {
		select {
		case u, ok := <-sub.Updates:
			if !ok {
				return sql.Errorf("53400", "subscription dropped: the client fell too far behind")
			}
			for _, change := range u.Rows {
				line := strconv.AppendUint(nil, u.Commit, 10)
				line = append(line, '\t')
				if change.N > 0 {
					line = append(line, '+')
				}
				line = strconv.AppendInt(line, change.N, 10)
				for i, v := range change.Row {
					line = append(line, '\t')
					if v.IsNull() {
						line = append(line, `\N`...)
					} else {
						line = append(line, copyEscape.Replace(value.Format(v, cols[i].Type))...)
					}
				}
				c.send('d', append(line, '\n'))
			}
			if c.w.Flush() != nil {
				return errGone
			}
		case <-c.cancel:
			return sql.Errorf("57014", "canceling statement due to user request")
		case m, ok := <-c.in:
			// Extended protocol clients send Sync right behind Execute.
			if !ok || m.kind == 'X' || len(c.pending) >= 16 {
				return errGone
			}
			c.pending = append(c.pending, m)
		}
	}
}
