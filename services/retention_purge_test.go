package services

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/models"
)

// retentionFixture is a migrated database with a RetentionService over it.
type retentionFixture struct {
	t        *testing.T
	ctx      context.Context
	db       *sql.DB
	rs       *RetentionService
	set      func(key, value string)
	workflow int64
	field    int64
}

func newRetentionFixture(t *testing.T) *retentionFixture {
	t.Helper()
	db := testdb.Open(t)
	s := testdb.Store(t, db)
	ctx := context.Background()
	f := &retentionFixture{t: t, ctx: ctx, db: db, rs: NewRetentionService(db, s), set: func(key, value string) {
		t.Helper()
		if err := s.SetSetting(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}}
	f.workflow = f.insert(`INSERT INTO escalated_workflows (name, trigger_event) VALUES ('wf', 'ticket.created')`)
	f.field = f.insert(`INSERT INTO escalated_custom_fields (name, slug, field_type) VALUES ('Order', 'order', 'text')`)
	return f
}

func (f *retentionFixture) insert(q string, args ...any) int64 {
	f.t.Helper()
	res, err := sqldialect.ExecInsertContext(f.ctx, f.db, q, args...)
	if err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (f *retentionFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.ctx, sqldialect.Rebind(f.db, q), args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *retentionFixture) count(table, where string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.db.QueryRowContext(f.ctx, sqldialect.Rebind(f.db, "SELECT COUNT(1) FROM escalated_"+table+" WHERE "+where), args...).Scan(&n); err != nil {
		f.t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// ticket inserts a ticket with the given status and closed_at, plus a row in
// every table that points at a ticket.
func (f *retentionFixture) ticket(ref string, status int, closedAt *time.Time) int64 {
	f.t.Helper()
	now := time.Now()
	id := f.insert(`INSERT INTO escalated_tickets (reference, subject, description, status, priority, closed_at, created_at, updated_at)
		 VALUES (?, 'Retention', 'body', ?, 2, ?, ?, ?)`, ref, status, closedAt, now, now)

	f.exec(`INSERT INTO escalated_replies (ticket_id, body, is_internal, is_system, is_pinned, created_at, updated_at) VALUES (?, 'hi', false, false, false, ?, ?)`, id, now, now)
	f.exec(`INSERT INTO escalated_attachments (ticket_id, original_filename, mime_type, storage_path, created_at) VALUES (?, 'f', 'text/plain', '/p', ?)`, id, now)
	f.exec(`INSERT INTO escalated_ticket_followers (ticket_id, user_id) VALUES (?, '7')`, id)
	f.exec(`INSERT INTO escalated_satisfaction_ratings (ticket_id, rating) VALUES (?, 5)`, id)
	f.exec(`INSERT INTO escalated_workflow_logs (workflow_id, ticket_id, trigger_event, status) VALUES (?, ?, 'ticket.created', 'success')`, f.workflow, id)
	f.exec(`INSERT INTO escalated_delayed_actions (workflow_id, ticket_id, execute_at) VALUES (?, ?, ?)`, f.workflow, id, now)
	f.exec(`INSERT INTO escalated_chat_sessions (ticket_id) VALUES (?)`, id)
	f.exec(`INSERT INTO escalated_chat_messages (chat_session_id, sender_type, body) SELECT id, 'visitor', 'hello' FROM escalated_chat_sessions WHERE ticket_id = ?`, id)
	f.exec(`INSERT INTO escalated_side_conversations (ticket_id, subject) VALUES (?, 'aside')`, id)
	f.exec(`INSERT INTO escalated_side_conversation_replies (side_conversation_id, body) SELECT id, 'reply' FROM escalated_side_conversations WHERE ticket_id = ?`, id)
	f.exec(`INSERT INTO escalated_custom_field_values (custom_field_id, entity_type, entity_id, value) VALUES (?, 'ticket', ?, 'v')`, f.field, id)
	return id
}

func TestPurgeExpiredNeverLeavesTicketsAlone(t *testing.T) {
	f := newRetentionFixture(t)
	old := time.Now().AddDate(-6, 0, 0)
	id := f.ticket("RET-OLD", models.StatusClosed, &old)

	rep, err := f.rs.PurgeExpired(f.ctx, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ClosedTicketsDeleted != 0 || f.count("tickets", "id = ?", id) != 1 || f.count("attachments", "ticket_id = ?", id) != 1 {
		t.Fatalf("never purged something: %+v", rep)
	}
}

func TestPurgeExpiredDeletesOldClosedTicketsWithTheirRows(t *testing.T) {
	f := newRetentionFixture(t)
	f.set("retention_closed_tickets", "1_year")
	old := time.Now().AddDate(-2, 0, 0)
	recent := time.Now().AddDate(0, -1, 0)
	expired := f.ticket("RET-OLD", models.StatusClosed, &old)    // closed two years ago
	kept := f.ticket("RET-NEW", models.StatusClosed, &recent)    // closed last month
	open := f.ticket("RET-OPEN", models.StatusOpen, &old)        // open, whatever closed_at says
	resolved := f.ticket("RET-RES", models.StatusResolved, &old) // resolved, not closed
	f.exec(`INSERT INTO escalated_ticket_links (parent_ticket_id, child_ticket_id, link_type) VALUES (?, ?, 'related')`, kept, expired)
	f.exec(`UPDATE escalated_tickets SET merged_into_id = ? WHERE id = ?`, expired, open)

	// A dry run deletes nothing but reports the candidate.
	rep, err := f.rs.PurgeExpired(f.ctx, time.Now(), true)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ClosedTicketsDeleted != 1 || f.count("tickets", "id = ?", expired) != 1 || f.count("replies", "ticket_id = ?", expired) != 1 {
		t.Fatalf("dry run: %+v", rep)
	}

	rep, err = f.rs.PurgeExpired(f.ctx, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ClosedTicketsDeleted != 1 || rep.ClosedTicketCandidates != 1 {
		t.Fatalf("report %+v", rep)
	}
	if f.count("tickets", "id = ?", expired) != 0 {
		t.Fatal("the expired ticket is still there")
	}
	for _, id := range []int64{kept, open, resolved} {
		if f.count("tickets", "id = ?", id) != 1 || f.count("replies", "ticket_id = ?", id) != 1 {
			t.Errorf("ticket %d or its reply was purged", id)
		}
	}
	for _, table := range []string{"replies", "attachments", "ticket_followers", "satisfaction_ratings", "workflow_logs", "delayed_actions", "chat_sessions", "side_conversations"} {
		if n := f.count(table, "ticket_id = ?", expired); n != 0 {
			t.Errorf("%s keeps %d rows of the purged ticket", table, n)
		}
	}
	if n := f.count("custom_field_values", "entity_type = 'ticket' AND entity_id = ?", expired); n != 0 {
		t.Errorf("custom field values left: %d", n)
	}
	if n := f.count("ticket_links", "child_ticket_id = ?", expired); n != 0 {
		t.Errorf("links left: %d", n)
	}
	if n := f.count("chat_messages", "1 = 1"); n != 3 {
		t.Errorf("chat messages: %d, want the kept tickets' 3", n)
	}
	if n := f.count("side_conversation_replies", "1 = 1"); n != 3 {
		t.Errorf("side conversation replies: %d, want the kept tickets' 3", n)
	}
	if n := f.count("tickets", "id = ? AND merged_into_id IS NULL", open); n != 1 {
		t.Error("a ticket merged into the purged one still points at it")
	}
}

func TestPurgeExpiredAuditLogsAndGuestVerifications(t *testing.T) {
	f := newRetentionFixture(t)
	f.set("retention_audit_logs", "90_days")
	f.exec(`INSERT INTO escalated_audit_logs (action, entity_type, created_at) VALUES ('updated', 'ticket', ?)`, time.Now().AddDate(0, 0, -100))
	f.exec(`INSERT INTO escalated_audit_logs (action, entity_type, created_at) VALUES ('updated', 'ticket', ?)`, time.Now().AddDate(0, 0, -10))
	f.exec(`INSERT INTO escalated_guest_verifications (id, email, purpose, code_hash, expires_at, created_at) VALUES ('a', 'g@example.com', 'create', 'h', ?, ?)`, time.Now().Add(-time.Hour), time.Now())
	f.exec(`INSERT INTO escalated_guest_verifications (id, email, purpose, code_hash, expires_at, created_at) VALUES ('b', 'g@example.com', 'create', 'h', ?, ?)`, time.Now().Add(time.Hour), time.Now())

	rep, err := f.rs.PurgeExpired(f.ctx, time.Now(), true)
	if err != nil || rep.AuditLogsDeleted != 1 || rep.GuestVerificationsDeleted != 1 || f.count("audit_logs", "1 = 1") != 2 || f.count("guest_verifications", "1 = 1") != 2 {
		t.Fatalf("dry run %+v %v", rep, err)
	}
	rep, err = f.rs.PurgeExpired(f.ctx, time.Now(), false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.AuditLogsDeleted != 1 || f.count("audit_logs", "1 = 1") != 1 {
		t.Errorf("audit logs %+v", rep)
	}
	if rep.GuestVerificationsDeleted != 1 || f.count("guest_verifications", "id = 'b'") != 1 || f.count("guest_verifications", "1 = 1") != 1 {
		t.Errorf("guest verifications %+v", rep)
	}
}

func TestRetentionPreview(t *testing.T) {
	f := newRetentionFixture(t)
	old := time.Now().AddDate(-2, 0, 0)
	f.ticket("RET-OLD", models.StatusClosed, &old)
	if p := f.rs.Preview(f.ctx, time.Now()); p.Tickets != 0 || p.Attachments != 0 || p.AuditLogs != 0 {
		t.Fatalf("never previews nothing: %+v", p)
	}
	f.set("retention_closed_tickets", "1_year")
	f.set("retention_attachments", "1_year")
	f.exec(`UPDATE escalated_attachments SET created_at = ?`, old)
	if p := f.rs.Preview(f.ctx, time.Now()); p.Tickets != 1 || p.Attachments != 1 || p.AuditLogs != 0 {
		t.Fatalf("preview %+v", p)
	}
}

// fakeFiles is an attachment storage with these files.
type fakeFiles struct {
	files map[string]bool
	fail  map[string]error
}

func (s *fakeFiles) Delete(_ context.Context, path string) error {
	if err := s.fail[path]; err != nil {
		return err
	}
	delete(s.files, path)
	return nil
}

func (f *retentionFixture) attachment(ticket int64, path string, at time.Time) int64 {
	f.t.Helper()
	return f.insert(`INSERT INTO escalated_attachments (ticket_id, original_filename, mime_type, storage_path, created_at) VALUES (?, 'f', 'text/plain', ?, ?)`, ticket, path, at)
}

func TestPurgeExpiredDeletesTheFilesOfTickets(t *testing.T) {
	f := newRetentionFixture(t)
	f.set("retention_closed_tickets", "1_year")
	now, old := time.Now(), time.Now().AddDate(-2, 0, 0)
	stuck := f.ticket("RET-STUCK", models.StatusClosed, &old)
	expired := f.ticket("RET-OLD", models.StatusClosed, &old)
	foreign := f.ticket("RET-FOREIGN", models.StatusClosed, &old)
	kept := f.ticket("RET-OPEN", models.StatusOpen, nil)
	f.exec(`DELETE FROM escalated_attachments`)
	f.attachment(stuck, "/stuck", now)
	f.attachment(expired, "/own", now)
	f.attachment(expired, "/shared", now)
	f.attachment(foreign, "/foreign", now)
	f.attachment(kept, "/shared", now)
	files := &fakeFiles{
		files: map[string]bool{"/stuck": true, "/own": true, "/shared": true, "/foreign": true},
		fail:  map[string]error{"/stuck": errors.New("offline"), "/foreign": errors.ErrUnsupported},
	}
	f.rs.WithFiles(files)

	if _, err := f.rs.PurgeExpired(f.ctx, now, true); err != nil || len(files.files) != 4 {
		t.Fatalf("dry run: %v, files %v", err, files.files)
	}
	rep, err := f.rs.PurgeExpired(f.ctx, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ClosedTicketsDeleted != 2 || f.count("tickets", "id IN (?, ?)", expired, foreign) != 0 {
		t.Errorf("report %+v", rep)
	}
	if files.files["/own"] || !files.files["/shared"] {
		t.Errorf("files left: %v", files.files)
	}
	// A ticket whose file cannot be deleted now stays whole for the next run.
	if f.count("tickets", "id = ?", stuck) != 1 || f.count("replies", "ticket_id = ?", stuck) != 1 || f.count("attachments", "ticket_id = ?", stuck) != 1 {
		t.Error("the ticket whose file could not be deleted was purged")
	}
	delete(files.fail, "/stuck")
	if _, err := f.rs.PurgeExpired(f.ctx, now, false); err != nil {
		t.Fatal(err)
	}
	if files.files["/stuck"] || f.count("tickets", "id = ?", stuck) != 0 {
		t.Error("the next run did not purge it")
	}
}

// A deletion that succeeded stays done when the next file fails, so no kept
// attachment points at a file that is gone.
func TestPurgeExpiredKeepsNoAttachmentWithoutItsFile(t *testing.T) {
	f := newRetentionFixture(t)
	f.set("retention_closed_tickets", "1_year")
	now, old := time.Now(), time.Now().AddDate(-2, 0, 0)
	ticket := f.ticket("RET-HALF", models.StatusClosed, &old)
	f.exec(`DELETE FROM escalated_attachments`)
	f.attachment(ticket, "/first", now)
	f.attachment(ticket, "/stuck", now)
	files := &fakeFiles{files: map[string]bool{"/first": true, "/stuck": true}, fail: map[string]error{"/stuck": errors.New("offline")}}
	rep, err := f.rs.WithFiles(files).PurgeExpired(f.ctx, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ClosedTicketsDeleted != 0 || f.count("tickets", "id = ?", ticket) != 1 || files.files["/first"] ||
		f.count("attachments", "storage_path = '/first'") != 0 || f.count("attachments", "storage_path = '/stuck'") != 1 {
		t.Errorf("report %+v, files %v, %d attachments", rep, files.files, f.count("attachments", "1 = 1"))
	}
}

// Tickets are checked again when they are deleted, as deleting files between
// listing and deleting them can take long.
func TestDeleteTicketsChecksThemAgain(t *testing.T) {
	f := newRetentionFixture(t)
	now, old := time.Now(), time.Now().AddDate(-2, 0, 0)
	reopened := f.ticket("RET-REOPENED", models.StatusOpen, &old)
	recent := f.ticket("RET-RECENT", models.StatusClosed, &now)
	attached := f.ticket("RET-ATTACHED", models.StatusClosed, &old)
	expired := f.ticket("RET-OLD", models.StatusClosed, &old)
	f.exec(`DELETE FROM escalated_attachments`)
	f.attachment(attached, "/new", now)
	ids := []any{reopened, recent, attached, expired}
	cutoff := now.AddDate(-1, 0, 0)

	n, err := f.rs.WithFiles(&fakeFiles{}).deleteTickets(f.ctx, cutoff, ids)
	if err != nil || n != 1 || f.count("tickets", "id = ?", expired) != 0 || f.count("tickets", "1 = 1") != 3 || f.count("attachments", "1 = 1") != 1 {
		t.Errorf("with files: %d %v, %d tickets left", n, err, f.count("tickets", "1 = 1"))
	}
	n, err = f.rs.WithFiles(nil).deleteTickets(f.ctx, cutoff, ids)
	if err != nil || n != 1 || f.count("tickets", "id IN (?, ?)", reopened, recent) != 2 {
		t.Errorf("without files: %d %v, %d tickets left", n, err, f.count("tickets", "1 = 1"))
	}
}

// An attachment listed for the purge is deleted only while it is the one that
// was listed, and its file only while no other attachment uses it.
func TestDeleteAttachmentChecksItAgain(t *testing.T) {
	f := newRetentionFixture(t)
	now, old := time.Now(), time.Now().AddDate(0, 0, -200)
	ticket := f.ticket("RET-OPEN", models.StatusOpen, nil)
	f.exec(`DELETE FROM escalated_attachments`)
	files := &fakeFiles{files: map[string]bool{"/a": true, "/b": true, "/c": true, "/d": true}}
	f.rs.WithFiles(files)
	where, args := "created_at < ?", []any{now.AddDate(0, 0, -90)}
	list := func(path string) expiredAttachment {
		id := f.attachment(ticket, path, old)
		batch, err := f.rs.attachmentBatch(f.ctx, where, args, id-1)
		if err != nil || len(batch) != 1 {
			t.Fatalf("list: %v %v", batch, err)
		}
		return batch[0]
	}
	remove := func(what string, a expiredAttachment, want bool) {
		t.Helper()
		if ok, err := f.rs.deleteAttachment(f.ctx, a, where, args, nil); err != nil || ok != want {
			t.Errorf("%s: %v %v", what, ok, err)
		}
	}

	// The id went to another attachment since.
	a := list("/a")
	f.exec(`UPDATE escalated_attachments SET created_at = ? WHERE id = ?`, now, a.id)
	remove("newer one", a, false)
	b := list("/b")
	f.exec(`UPDATE escalated_attachments SET storage_path = '/other' WHERE id = ?`, b.id)
	remove("another file", b, false)
	c := list("/c")
	f.exec(`UPDATE escalated_attachments SET ticket_id = ? WHERE id = ?`, f.ticket("RET-OTHER", models.StatusOpen, nil), c.id)
	remove("another ticket", c, false)
	if n := f.count("attachments", "id IN (?, ?, ?)", a.id, b.id, c.id); n != 3 || len(files.files) != 4 {
		t.Errorf("%d attachments, files %v", n, files.files)
	}

	// Another attachment started to use the file.
	d := list("/d")
	f.attachment(ticket, "/d", now)
	remove("shared since", d, true)
	if !files.files["/d"] {
		t.Error("a file in use was deleted")
	}
}

// cancelling stops the purge while it deletes a file.
type cancelling struct {
	*fakeFiles
	cancel func()
}

func (s cancelling) Delete(ctx context.Context, path string) error {
	s.cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.fakeFiles.Delete(ctx, path)
}

func TestCancelledPurgeFinishesTheAttachmentItIsAt(t *testing.T) {
	f := newRetentionFixture(t)
	f.set("retention_attachments", "90_days")
	now, old := time.Now(), time.Now().AddDate(0, 0, -200)
	ticket := f.ticket("RET-OPEN", models.StatusOpen, nil)
	f.exec(`DELETE FROM escalated_attachments`)
	f.attachment(ticket, "/first", old)
	f.attachment(ticket, "/second", old)
	files := &fakeFiles{files: map[string]bool{"/first": true, "/second": true}}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()

	if _, err := f.rs.WithFiles(cancelling{files, cancel}).PurgeExpired(ctx, now, false); !errors.Is(err, context.Canceled) {
		t.Errorf("purge: %v", err)
	}
	if files.files["/first"] || !files.files["/second"] || f.count("attachments", "storage_path = '/first'") != 0 || f.count("attachments", "storage_path = '/second'") != 1 {
		t.Errorf("files %v, %d attachments", files.files, f.count("attachments", "1 = 1"))
	}
}

func TestPurgeExpiredDeletesTheFilesOfAttachments(t *testing.T) {
	f := newRetentionFixture(t)
	f.set("retention_attachments", "90_days")
	now, old := time.Now(), time.Now().AddDate(0, 0, -200)
	ticket := f.ticket("RET-OPEN", models.StatusOpen, nil)
	f.exec(`DELETE FROM escalated_attachments`)
	for _, path := range []string{"/stuck", "/own", "/twice", "/twice", "/shared"} {
		f.attachment(ticket, path, old)
	}
	f.attachment(ticket, "/shared", now)
	files := &fakeFiles{
		files: map[string]bool{"/stuck": true, "/own": true, "/twice": true, "/shared": true},
		fail:  map[string]error{"/stuck": errors.New("offline")},
	}
	rep, err := f.rs.WithFiles(files).PurgeExpired(f.ctx, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if rep.AttachmentsDeleted != 4 || f.count("attachments", "1 = 1") != 2 {
		t.Errorf("report %+v, %d rows left", rep, f.count("attachments", "1 = 1"))
	}
	if len(files.files) != 2 || !files.files["/stuck"] || !files.files["/shared"] {
		t.Errorf("files left: %v", files.files)
	}
}

// hanging is a storage that does not answer.
type hanging struct{}

func (hanging) Delete(ctx context.Context, _ string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(10 * time.Second):
		return nil
	}
}

// Two purges may each delete one of the last two attachments of a file.
func TestPurgesAtOnceDoNotLeaveASharedFile(t *testing.T) {
	f := newRetentionFixture(t)
	if f.rs.q("?") == "?" {
		t.Skip("SQLite has one writer")
	}
	now, old := time.Now(), time.Now().AddDate(0, 0, -200)
	ticket := f.ticket("RET-SHARED", models.StatusOpen, nil)
	f.exec(`DELETE FROM escalated_attachments`)
	first, second := f.attachment(ticket, "/shared", old), f.attachment(ticket, "/shared", old)
	files := &fakeFiles{files: map[string]bool{"/shared": true}}
	f.rs.WithFiles(files)

	// One connection for the other purge and one for this, whose database has
	// a stricter default.
	f.db.SetMaxOpenConns(2)
	other, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Rollback() }()
	f.exec(`SET SESSION CHARACTERISTICS AS TRANSACTION ISOLATION LEVEL REPEATABLE READ`)
	for _, q := range []string{"SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "DELETE FROM escalated_attachments WHERE storage_path = $1 AND id = " + strconv.FormatInt(first, 10)} {
		if _, err := other.Exec(q, "/shared"); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() {
		ok, err := f.rs.deleteAttachment(f.ctx, expiredAttachment{id: second, ticket: ticket, path: "/shared"}, "created_at < ?", []any{now}, nil)
		if err == nil && !ok {
			err = errors.New("not deleted")
		}
		done <- err
	}()
	for waiting, end := 0, time.Now().Add(10*time.Second); waiting == 0; {
		select {
		case err := <-done:
			t.Fatalf("did not wait for the other purge: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(end) {
			t.Fatal("the purge neither waits nor ends")
		}
		if err := other.QueryRow(`SELECT COUNT(1) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
	}
	if err := other.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("still waiting after the other purge ended")
	}
	if len(files.files) != 0 {
		t.Error("the file was left without an attachment")
	}
}

// slow is a storage that ignores ctx and takes longer than the step limit.
type slow struct{}

func (slow) Delete(context.Context, string) error {
	time.Sleep(3 * attachmentStepLimit)
	return nil
}

func TestPurgeDoesNotWaitWithoutEnd(t *testing.T) {
	f := newRetentionFixture(t)
	now, old := time.Now(), time.Now().AddDate(0, 0, -200)
	ticket := f.ticket("RET-OPEN", models.StatusOpen, nil)
	f.exec(`DELETE FROM escalated_attachments`)
	a := expiredAttachment{id: f.attachment(ticket, "/a", old), ticket: ticket, path: "/a"}
	f.rs.WithFiles(hanging{})
	where, args := "created_at < ?", []any{now}

	// For the storage: the row stays for the next run.
	defer func(d time.Duration) { attachmentStepLimit = d }(attachmentStepLimit)
	attachmentStepLimit = 50 * time.Millisecond
	if ok, err := f.rs.deleteAttachment(f.ctx, a, where, args, nil); ok || err != nil || f.count("attachments", "1 = 1") != 1 {
		t.Errorf("hanging storage: %v %v", ok, err)
	}

	// A slow storage that deletes the file after all: the row goes too.
	f.rs.WithFiles(slow{})
	if ok, err := f.rs.deleteAttachment(f.ctx, a, where, args, nil); !ok || err != nil || f.count("attachments", "1 = 1") != 0 {
		t.Errorf("slow storage: %v %v", ok, err)
	}
	f.rs.WithFiles(hanging{})

	// For the database: the caller can still cancel.
	f.db.SetMaxOpenConns(1)
	busy, err := f.db.Conn(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := f.rs.deleteAttachment(ctx, a, where, args, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("deleted without a connection")
		}
	case <-time.After(10 * time.Second):
		t.Error("cancelling does not end the wait for a connection")
	}
	_ = busy.Close()
}

// Attachments an earlier merge left on the merged ticket belong to the ticket
// their reply is on, and are purged with that one only.
func TestPurgeKeepsAttachmentsOfRepliesThatMoved(t *testing.T) {
	for name, storage := range map[string]bool{"with files": true, "without files": false} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			f.set("retention_closed_tickets", "1_year")
			now, old := time.Now(), time.Now().AddDate(-2, 0, 0)
			target := f.ticket("RET-TARGET", models.StatusOpen, nil)
			source := f.ticket("RET-SOURCE", models.StatusClosed, &old)
			f.exec(`DELETE FROM escalated_attachments`)
			moved, own := f.attachment(source, "/moved", now), f.attachment(source, "/own", now)
			f.exec(`UPDATE escalated_attachments SET reply_id = (SELECT MIN(id) FROM escalated_replies WHERE ticket_id = ?) WHERE id = ?`, target, moved)
			// Merged into a ticket that was merged into the target.
			between := f.ticket("RET-BETWEEN", models.StatusClosed, &now)
			f.exec(`DELETE FROM escalated_attachments WHERE ticket_id = ?`, between)
			f.exec(`UPDATE escalated_tickets SET merged_into_id = ? WHERE id = ?`, between, source)
			f.exec(`UPDATE escalated_tickets SET merged_into_id = ? WHERE id = ?`, target, between)
			// Not merged: the id of its reply went to one of another ticket.
			reused := f.attachment(f.ticket("RET-REUSED", models.StatusOpen, nil), "/reused", now)
			f.exec(`DELETE FROM escalated_attachments WHERE storage_path = '/p'`)
			f.exec(`UPDATE escalated_attachments SET reply_id = (SELECT MIN(id) FROM escalated_replies WHERE ticket_id = ?) WHERE id = ?`, target, reused)
			files := &fakeFiles{files: map[string]bool{"/moved": true, "/own": true, "/reused": true}}
			if storage {
				f.rs.WithFiles(files)
			}

			rep, err := f.rs.PurgeExpired(f.ctx, now, false)
			if err != nil || rep.ClosedTicketsDeleted != 1 {
				t.Fatalf("%+v %v", rep, err)
			}
			if f.count("attachments", "id = ? AND ticket_id = ?", moved, target) != 1 || !files.files["/moved"] {
				t.Errorf("the attachment of a reply that stays was purged, files %v", files.files)
			}
			if f.count("attachments", "id = ?", own) != 0 || files.files["/own"] == storage {
				t.Errorf("the ticket's own attachment: files %v", files.files)
			}

			// It goes with the ticket its reply is on.
			f.exec(`UPDATE escalated_tickets SET status = ?, closed_at = ? WHERE id = ?`, models.StatusClosed, old, target)
			if _, err := f.rs.PurgeExpired(f.ctx, now, false); err != nil || f.count("attachments", "id = ?", moved) != 0 || files.files["/moved"] == storage {
				t.Errorf("target purged: %v, files %v", err, files.files)
			}
			if f.count("attachments", "id = ? AND reply_id IS NULL", reused) != 1 || !files.files["/reused"] {
				t.Error("an attachment went with the reply of another ticket")
			}
		})
	}
}

// The merged ticket may outlive the one its replies moved to.
func TestPurgeTakesAttachmentsLeftOnAnotherTicket(t *testing.T) {
	f := newRetentionFixture(t)
	f.set("retention_closed_tickets", "1_year")
	now, old := time.Now(), time.Now().AddDate(-2, 0, 0)
	target := f.ticket("RET-TARGET", models.StatusClosed, &old)
	source := f.ticket("RET-SOURCE", models.StatusClosed, &now)
	f.exec(`DELETE FROM escalated_attachments`)
	moved := f.attachment(source, "/moved", now)
	f.exec(`UPDATE escalated_attachments SET reply_id = (SELECT MIN(id) FROM escalated_replies WHERE ticket_id = ?) WHERE id = ?`, target, moved)
	f.exec(`UPDATE escalated_tickets SET merged_into_id = ? WHERE id = ?`, target, source)
	files := &fakeFiles{files: map[string]bool{"/moved": true}}
	if _, err := f.rs.WithFiles(files).PurgeExpired(f.ctx, now, false); err != nil || len(files.files) != 0 || f.count("attachments", "1 = 1") != 0 || f.count("tickets", "id = ?", source) != 1 {
		t.Errorf("%v, files %v", err, files.files)
	}
}

// A ticket can be merged again after a merge that left attachments on it.
func TestMergeAgainKeepsAttachmentsWithTheirReplies(t *testing.T) {
	f := newRetentionFixture(t)
	now := time.Now()
	first := f.ticket("MRG-FIRST", models.StatusOpen, nil)
	second := f.ticket("MRG-SECOND", models.StatusOpen, nil)
	source := f.ticket("MRG-SOURCE", models.StatusClosed, &now)
	f.exec(`DELETE FROM escalated_attachments`)
	moved := f.attachment(source, "/moved", now)
	f.exec(`UPDATE escalated_attachments SET reply_id = (SELECT MIN(id) FROM escalated_replies WHERE ticket_id = ?) WHERE id = ?`, first, moved)
	f.exec(`UPDATE escalated_tickets SET merged_into_id = ? WHERE id = ?`, first, source)
	if _, _, err := (&TicketMergeService{DB: f.db}).Merge(f.ctx, source, "MRG-SECOND", nil); err != nil {
		t.Fatal(err)
	}
	if f.count("attachments", "id = ? AND ticket_id = ?", moved, first) != 1 || f.count("attachments", "ticket_id = ?", second) != 0 {
		t.Error("the attachment is not on the ticket of its reply")
	}
}

func TestMergeTakesTheAttachmentsOfRepliesAlong(t *testing.T) {
	f := newRetentionFixture(t)
	now := time.Now()
	target := f.ticket("MRG-TARGET", models.StatusOpen, nil)
	source := f.ticket("MRG-SOURCE", models.StatusOpen, nil)
	f.exec(`DELETE FROM escalated_attachments`)
	ofReply, own := f.attachment(source, "/reply", now), f.attachment(source, "/own", now)
	f.exec(`UPDATE escalated_attachments SET reply_id = (SELECT MIN(id) FROM escalated_replies WHERE ticket_id = ?) WHERE id = ?`, source, ofReply)
	if _, _, err := (&TicketMergeService{DB: f.db}).Merge(f.ctx, source, "MRG-TARGET", nil); err != nil {
		t.Fatal(err)
	}
	if f.count("attachments", "id = ? AND ticket_id = ?", ofReply, target) != 1 || f.count("attachments", "id = ? AND ticket_id = ?", own, source) != 1 {
		t.Error("attachments are not on the ticket of their reply")
	}
}

func TestDeletingAReplyClearsItFromItsAttachments(t *testing.T) {
	f := newRetentionFixture(t)
	ticket := f.ticket("DEL-REPLY", models.StatusOpen, nil)
	f.exec(`UPDATE escalated_attachments SET reply_id = (SELECT MIN(id) FROM escalated_replies)`)
	var reply int64
	if err := f.db.QueryRow(`SELECT MIN(id) FROM escalated_replies`).Scan(&reply); err != nil {
		t.Fatal(err)
	}
	if testdb.Dialect(t) == "sqlite" {
		// A reply that cannot be deleted keeps its attachments.
		f.exec(`CREATE TRIGGER keep_replies BEFORE DELETE ON escalated_replies BEGIN SELECT RAISE(ABORT, 'kept'); END`)
		if err := testdb.Store(t, f.db).DeleteReply(f.ctx, reply); err == nil {
			t.Error("no error")
		}
		if f.count("attachments", "reply_id = ?", reply) != 1 {
			t.Error("the attachment lost a reply that is still there")
		}
		f.exec(`DROP TRIGGER keep_replies`)
	}
	if err := testdb.Store(t, f.db).DeleteReply(f.ctx, reply); err != nil {
		t.Fatal(err)
	}
	if f.count("replies", "id = ?", reply) != 0 || f.count("attachments", "ticket_id = ? AND reply_id IS NULL", ticket) != 1 {
		t.Error("the attachment still names the reply")
	}
}
