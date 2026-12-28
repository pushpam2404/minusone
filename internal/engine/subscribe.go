package engine

import (
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
)

// Update is the net change one commit made to a relation.
type Update struct {
	Commit uint64
	Rows   []flow.Change
}

// Subscription receives every change to one table or view.
type Subscription struct {
	Relation *flow.Relation
	// Updates starts with the whole relation as inserts. When the engine ends the
	// subscription it sets Err and closes Updates.
	Updates chan Update
	Err     error
	e       *Engine
}

const subscriberBacklog = 1024

// Subscribe follows a relation from its current state on, without a gap.
func (e *Engine) Subscribe(name string) (*Subscription, error) {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	s := e.state.Load()
	r, err := s.cat.need(name)
	if err != nil {
		return nil, err
	}
	if err := s.cat.copied(s.snap, r.ID); err != nil {
		return nil, err
	}
	d, err := (&flow.Source{Rel: r.ID, Counted: r.Counted()}).Step(&flow.Ctx{Tx: e.db.Fork(s.snap), Init: true})
	if err != nil {
		return nil, err
	}
	sub := &Subscription{Relation: r, Updates: make(chan Update, subscriberBacklog), e: e}
	sub.Updates <- Update{s.commit, d.Rows}
	e.subsMu.Lock()
	e.subs[sub] = true
	e.subsMu.Unlock()
	return sub, nil
}

// Close ends the subscription.
func (s *Subscription) Close() { s.e.unsubscribe(s) }

func (e *Engine) unsubscribe(s *Subscription) {
	e.subsMu.Lock()
	defer e.subsMu.Unlock()
	if e.subs[s] {
		delete(e.subs, s)
		close(s.Updates)
	}
}

func (e *Engine) publish(commit uint64, w *Writer) {
	e.subsMu.Lock()
	defer e.subsMu.Unlock()
	for s := range e.subs {
		// A view keeps its columns when it is rebuilt.
		if now := w.cat.byID[s.Relation.ID]; now == nil || now != s.Relation && !now.IsView() {
			e.end(s, "55000", "subscription ended: the relation was altered or dropped")
			continue
		}
		rows := w.tables[s.Relation.ID]
		if s.Relation.IsView() {
			rows = w.views[s.Relation.ID].Rows
		}
		if rows = flow.Net(rows); len(rows) == 0 {
			continue
		}
		select {
		case s.Updates <- Update{commit, rows}:
		default:
			e.end(s, "53400", "subscription dropped: the client fell too far behind")
		}
	}
}

// end is called with subsMu held.
func (e *Engine) end(s *Subscription, code, why string) {
	s.Err = sql.Errorf(code, "%s", why)
	delete(e.subs, s)
	close(s.Updates)
}
