// Package mailreceipt coordinates inbound deliveries across workers sharing a store.
package mailreceipt

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/ticketaccess"
)

type Log struct {
	db    *sql.DB
	table string
}

func New(db *sql.DB, prefix string) *Log { return &Log{db, prefix + "inbound_receipts"} }

type Result struct {
	Outcome, Reason   string
	TicketID, ReplyID int64
	InternalNote      bool
}

type contextKey struct{}
type claim struct {
	*Log
	key, lease string
	committed  atomic.Bool
}

// Claim returns a previous outcome or gives this worker a ten-minute lease.
// An expired lease cannot commit after a replacement has claimed the delivery.
func (l *Log) Claim(ctx context.Context, id, sender string) (context.Context, *Result, error) {
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(sender))+"\x00"+strings.TrimSpace(id))))
	var token [16]byte
	rand.Read(token[:])
	c := &claim{Log: l, key: key, lease: fmt.Sprintf("%x", token)}
	insert := sqldialect.Rebind(l.db, fmt.Sprintf(`INSERT INTO %s (delivery_key,lease,claimed_at) VALUES (?,?,?)
 ON CONFLICT (delivery_key) DO UPDATE SET lease=excluded.lease, claimed_at=excluded.claimed_at
 WHERE %s.outcome='' AND %s.claimed_at < ?`, l.table, l.table, l.table))
	for {
		now := time.Now()
		res, err := l.db.ExecContext(ctx, insert, key, c.lease, now.Unix(), now.Add(-10*time.Minute).Unix())
		if err != nil {
			return ctx, nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return ctx, nil, err
		}
		if n == 1 {
			return context.WithValue(ctx, contextKey{}, c), nil, nil
		}
		var r Result
		q := sqldialect.Rebind(l.db, "SELECT outcome,ticket_id,reply_id,reason,internal_note FROM "+l.table+" WHERE delivery_key=?")
		err = l.db.QueryRowContext(ctx, q, key).Scan(&r.Outcome, &r.TicketID, &r.ReplyID, &r.Reason, &r.InternalNote)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} // The other worker released a failed attempt.
		if err != nil {
			return ctx, nil, err
		}
		if r.Outcome == "" {
			r.Outcome = "skipped"
			r.Reason = "in_progress"
		}
		return ctx, &r, nil
	}
}

func Release(ctx context.Context) error {
	c := ctx.Value(contextKey{}).(*claim)
	if c.committed.Load() {
		return nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	q := sqldialect.Rebind(c.db, "DELETE FROM "+c.table+" WHERE delivery_key=? AND lease=? AND outcome=''")
	_, err := c.db.ExecContext(cleanup, q, c.key, c.lease)
	return err
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func (c *claim) record(ctx context.Context, on executor, r Result) error {
	q := sqldialect.Rebind(c.db, "UPDATE "+c.table+" SET outcome=?,ticket_id=?,reply_id=?,reason=?,internal_note=? WHERE delivery_key=? AND lease=? AND outcome=''")
	res, err := on.ExecContext(ctx, q, r.Outcome, r.TicketID, r.ReplyID, r.Reason, r.InternalNote, c.key, c.lease)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("inbound delivery lease lost")
	}
	return nil
}

// Finish records rejections, ignored mail and results from custom writers.
func Finish(ctx context.Context, r Result) error {
	c := ctx.Value(contextKey{}).(*claim)
	if c.committed.Load() {
		return nil
	}
	return c.record(ctx, c.db, r)
}

// Insert commits the first ticket or reply and its receipt atomically. Later
// writes by event handlers run normally, as do writes outside inbound mail.
func Insert(ctx context.Context, db *sql.DB, parentID int64, internal bool, query string, args ...any) (int64, error) {
	c, _ := ctx.Value(contextKey{}).(*claim)
	if c == nil || c.db != db || c.committed.Load() {
		res, err := ticketaccess.ExecInsertContext(ctx, db, query, args...)
		if err != nil {
			return 0, err
		}
		return res.LastInsertId()
	}
	id, err := ticketaccess.ExecInsertWith(ctx, db, func(tx *sql.Tx, id int64) error {
		r := Result{Outcome: "created_new", TicketID: id}
		if parentID != 0 {
			r = Result{Outcome: "replied_to_existing", TicketID: parentID, ReplyID: id, InternalNote: internal}
		}
		return c.record(ctx, tx, r)
	}, query, args...)
	if err == nil {
		c.committed.Store(true)
	}
	return id, err
}
