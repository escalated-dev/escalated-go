package services

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"slices"
	"strconv"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/store"
)

// retentionDaysMap maps a retention setting value to a window in days.
// Mirrors the Laravel/Phoenix retention day map. "never" (and unknown
// values) mean retention is disabled.
var retentionDaysMap = map[string]int{
	"90_days":  90,
	"180_days": 180,
	"365_days": 365,
	"1_year":   365,
	"2_years":  730,
	"3_years":  1095,
	"5_years":  1825,
}

// RetentionDays returns the retention window in days for a setting value and
// whether retention is enabled (false for "never" or any unknown value). Pure.
func RetentionDays(setting string) (int, bool) {
	days, ok := retentionDaysMap[setting]
	if !ok || days <= 0 {
		return 0, false
	}
	return days, true
}

// RetentionCutoff returns the cutoff time for a setting (records older than
// this are expired) and whether retention is enabled. Pure.
func RetentionCutoff(setting string, now time.Time) (time.Time, bool) {
	days, ok := RetentionDays(setting)
	if !ok {
		return time.Time{}, false
	}
	return now.AddDate(0, 0, -days), true
}

// RetentionReport summarizes a purge run. On a dry run the *Deleted counts
// are what a real run would delete.
type RetentionReport struct {
	DryRun                    bool `json:"dry_run"`
	ClosedTicketsDeleted      int  `json:"closed_tickets_deleted"`
	AttachmentsDeleted        int  `json:"attachments_deleted"`
	AuditLogsDeleted          int  `json:"audit_logs_deleted"`
	GuestVerificationsDeleted int  `json:"guest_verifications_deleted"`

	// ClosedTicketCandidates is ClosedTicketsDeleted under its old name, kept
	// for clients of the purge endpoint that read it.
	ClosedTicketCandidates int `json:"closed_ticket_candidates"`
}

// RetentionPreview is what the configured retention periods would purge now:
// the data retention page's purgePreview.
type RetentionPreview struct {
	Tickets     int `json:"tickets"`
	Attachments int `json:"attachments"`
	AuditLogs   int `json:"audit_logs"`
}

// RetentionService applies the data retention settings (retention_closed_tickets,
// retention_attachments, retention_audit_logs; each "never" unless set). Ports
// Laravel's escalated:purge-expired command.
//
// Tickets have no soft delete in this package, so a closed ticket past its
// period is deleted outright, with the rows that point at it; there is no
// 30-day grace period and no --force. Attachment rows are deleted with their
// files, through the AttachmentDeleter (WithFiles). Without one the files are
// the host's to delete and are left alone.
type RetentionService struct {
	db     *sql.DB
	store  store.Store
	prefix string
	files  AttachmentDeleter
}

// AttachmentDeleter is the optional half of an attachment storage
// (email.AttachmentStorage, ImportAttachmentStorage) that data retention
// needs. Delete removes the file at a path Put returned. A file that is gone
// already is not an error; a path that is not this storage's is one wrapping
// errors.ErrUnsupported. It runs inside a database transaction, so it should
// not use the same database. Delete is called once for a path, when the last
// attachment with it is gone, so a storage that gives several uploads the same
// path must not keep its own count per upload. Put must return a new path for every
// upload, though: one stored while the last attachment with the same path is
// purged would lose its file.
type AttachmentDeleter interface {
	Delete(ctx context.Context, path string) error
}

// NewRetentionService creates a RetentionService over tables prefixed
// "escalated_". Use WithPrefix for another Config.TablePrefix.
func NewRetentionService(db *sql.DB, s store.Store) *RetentionService {
	return &RetentionService{db: db, store: s, prefix: "escalated_"}
}

// WithPrefix sets the table prefix (Config.TablePrefix) and returns rs.
func (rs *RetentionService) WithPrefix(prefix string) *RetentionService {
	if prefix != "" {
		rs.prefix = prefix
	}
	return rs
}

// WithFiles sets where the files of purged attachments are deleted and
// returns rs. Nil leaves the files.
func (rs *RetentionService) WithFiles(files AttachmentDeleter) *RetentionService {
	rs.files = files
	return rs
}

func (rs *RetentionService) t(name string) string { return rs.prefix + name }

func (rs *RetentionService) q(query string) string { return sqldialect.Rebind(rs.db, query) }

// PurgeExpired applies the retention settings as of now: closed tickets
// (status closed, closed_at before the cutoff) are deleted with their rows,
// then attachments and audit log rows created before their cutoffs, then
// expired guest verification codes. When dryRun is true nothing is deleted;
// the counts are still reported.
func (rs *RetentionService) PurgeExpired(ctx context.Context, now time.Time, dryRun bool) (*RetentionReport, error) {
	report := &RetentionReport{DryRun: dryRun}

	n, err := rs.purgeClosedTickets(ctx, now, dryRun)
	if err != nil {
		return nil, err
	}
	report.ClosedTicketsDeleted = n
	report.ClosedTicketCandidates = n

	n, err = rs.purgeAttachments(ctx, now, dryRun)
	if err != nil {
		return nil, err
	}
	report.AttachmentsDeleted = n

	n, err = rs.purgeWith(ctx, "retention_audit_logs",
		"SELECT COUNT(1) FROM "+rs.t("audit_logs")+" WHERE created_at < ?",
		"DELETE FROM "+rs.t("audit_logs")+" WHERE created_at < ?", now, dryRun)
	if err != nil {
		return nil, err
	}
	report.AuditLogsDeleted = n

	n, err = rs.purgeGuestVerifications(ctx, now, dryRun)
	if err != nil {
		return nil, err
	}
	report.GuestVerificationsDeleted = n

	return report, nil
}

// Preview counts what each retention period would purge now. It never fails:
// a count it cannot make is 0, as Laravel's page does.
func (rs *RetentionService) Preview(ctx context.Context, now time.Time) RetentionPreview {
	var p RetentionPreview
	if cutoff, enabled, err := rs.cutoff(ctx, "retention_closed_tickets", now); err == nil && enabled {
		p.Tickets, _ = rs.count(ctx, "SELECT COUNT(1) FROM "+rs.t("tickets")+" WHERE status = ? AND closed_at IS NOT NULL AND closed_at < ?", models.StatusClosed, cutoff)
	}
	if cutoff, enabled, err := rs.cutoff(ctx, "retention_attachments", now); err == nil && enabled {
		p.Attachments, _ = rs.count(ctx, "SELECT COUNT(1) FROM "+rs.t("attachments")+" WHERE created_at < ?", cutoff)
	}
	if cutoff, enabled, err := rs.cutoff(ctx, "retention_audit_logs", now); err == nil && enabled {
		p.AuditLogs, _ = rs.count(ctx, "SELECT COUNT(1) FROM "+rs.t("audit_logs")+" WHERE created_at < ?", cutoff)
	}
	return p
}

func (rs *RetentionService) count(ctx context.Context, query string, args ...any) (int, error) {
	var n int
	if err := rs.db.QueryRowContext(ctx, rs.q(query), args...).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (rs *RetentionService) purgeWith(ctx context.Context, settingKey, countQuery, deleteQuery string, now time.Time, dryRun bool) (int, error) {
	cutoff, enabled, err := rs.cutoff(ctx, settingKey, now)
	if err != nil || !enabled {
		return 0, err
	}

	count, err := rs.count(ctx, countQuery, cutoff)
	if err != nil {
		return 0, err
	}
	if count == 0 || dryRun {
		return count, nil
	}
	if _, err := rs.db.ExecContext(ctx, rs.q(deleteQuery), cutoff); err != nil {
		return 0, err
	}
	return count, nil
}

// purgeBatch is how many tickets one transaction deletes.
const purgeBatch = 200

// purgeClosedTickets deletes closed tickets past the retention_closed_tickets
// cutoff, a batch per transaction, children first: rows with a foreign key are
// deleted explicitly too, as SQLite only cascades when the host turned
// foreign_keys on.
func (rs *RetentionService) purgeClosedTickets(ctx context.Context, now time.Time, dryRun bool) (int, error) {
	cutoff, enabled, err := rs.cutoff(ctx, "retention_closed_tickets", now)
	if err != nil || !enabled {
		return 0, err
	}
	where := " WHERE status = ? AND closed_at IS NOT NULL AND closed_at < ?"
	count, err := rs.count(ctx, "SELECT COUNT(1) FROM "+rs.t("tickets")+where, models.StatusClosed, cutoff)
	if err != nil || count == 0 || dryRun {
		return count, err
	}
	if err := rs.attachmentsFollowMerges(ctx); err != nil {
		return 0, err
	}

	deleted := 0
	var last any = 0
	for {
		// Past the last id, as a ticket whose files cannot be deleted stays.
		ids, err := rs.ticketIDs(ctx, "SELECT id FROM "+rs.t("tickets")+where+" AND id > ? ORDER BY id LIMIT "+strconv.Itoa(purgeBatch), models.StatusClosed, cutoff, last)
		if err != nil {
			return deleted, err
		}
		if len(ids) == 0 {
			return deleted, nil
		}
		last = ids[len(ids)-1]
		if rs.files != nil {
			still := func(tx *sql.Tx, ticket int64) (bool, error) {
				ids, err := rs.lockExpired(ctx, tx, cutoff, []any{ticket}, false)
				return len(ids) == 1, err
			}
			if _, err := rs.purgeWithFiles(ctx, "ticket_id IN ("+placeholders(len(ids))+")", ids, still); err != nil {
				return deleted, err
			}
		}
		n, err := rs.deleteTickets(ctx, cutoff, ids)
		if err != nil {
			return deleted, err
		}
		deleted += n
	}
}

// purgeAttachments deletes attachments past the retention_attachments cutoff,
// with their files when there is an AttachmentDeleter.
func (rs *RetentionService) purgeAttachments(ctx context.Context, now time.Time, dryRun bool) (int, error) {
	if rs.files == nil || dryRun {
		return rs.purgeWith(ctx, "retention_attachments",
			"SELECT COUNT(1) FROM "+rs.t("attachments")+" WHERE created_at < ?",
			"DELETE FROM "+rs.t("attachments")+" WHERE created_at < ?", now, dryRun)
	}
	cutoff, enabled, err := rs.cutoff(ctx, "retention_attachments", now)
	if err != nil || !enabled {
		return 0, err
	}
	return rs.purgeWithFiles(ctx, "created_at < ?", []any{cutoff}, nil)
}

// purgeWithFiles deletes the attachments matching where and their files,
// except files another attachment still uses, and returns how many it deleted.
// still, when given, locks an attachment's ticket and reports whether it is
// still to be purged.
func (rs *RetentionService) purgeWithFiles(ctx context.Context, where string, args []any, still func(tx *sql.Tx, ticket int64) (bool, error)) (int, error) {
	deleted := 0
	var last int64
	for {
		batch, err := rs.attachmentBatch(ctx, where, args, last)
		if err != nil || len(batch) == 0 {
			return deleted, err
		}
		for _, a := range batch {
			last = a.id
			if err := ctx.Err(); err != nil {
				return deleted, err
			}
			ok, err := rs.deleteAttachment(ctx, a, where, args, still)
			if err != nil {
				return deleted, err
			}
			if ok {
				deleted++
			}
		}
	}
}

type expiredAttachment struct {
	id, ticket int64
	path       string
}

// attachmentBatch reads the next attachments matching where.
func (rs *RetentionService) attachmentBatch(ctx context.Context, where string, args []any, after int64) ([]expiredAttachment, error) {
	rows, err := rs.db.QueryContext(ctx, rs.q("SELECT id, COALESCE(ticket_id, 0), COALESCE(storage_path, '') FROM "+rs.t("attachments")+" WHERE "+where+" AND id > ? ORDER BY id LIMIT "+strconv.Itoa(purgeBatch)), append(slices.Clone(args), after)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []expiredAttachment
	for rows.Next() {
		var a expiredAttachment
		if err := rows.Scan(&a.id, &a.ticket, &a.path); err != nil {
			return nil, err
		}
		batch = append(batch, a)
	}
	return batch, rows.Err()
}

// attachmentStepLimit is how long deleting one file may hold its row.
var attachmentStepLimit = 30 * time.Second

// deleteAttachment deletes one attachment, and its file when no other
// attachment uses it, in a transaction of its own: a file deleted earlier keeps
// its row deleted whatever happens to the next one. When the file cannot be
// deleted the row stays for the next run, for which a file that is gone already
// counts as deleted. It reports whether the row was deleted.
//
// The row must still be the one that was listed and match where, as SQLite may
// give its id to a new attachment. Cancelling ctx works until the row is locked.
// From then on only attachmentStepLimit ends the step, so a cancelled purge does
// not bring back a row whose file is gone. A failed commit can: the next purge
// then deletes that row.
func (rs *RetentionService) deleteAttachment(ctx context.Context, a expiredAttachment, where string, args []any, still func(*sql.Tx, int64) (bool, error)) (bool, error) {
	caller := ctx
	ctx, cancel := context.WithCancel(context.WithoutCancel(caller))
	defer cancel()
	release := context.AfterFunc(caller, cancel)
	defer release()
	postgres := rs.q("?") != "?"
	var options *sql.TxOptions
	if postgres {
		// What others committed while this waited for a lock must be seen.
		options = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	tx, err := rs.db.BeginTx(ctx, options)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	if still != nil {
		if ok, err := still(tx, a.ticket); err != nil || !ok {
			return false, err
		}
	}
	if postgres && a.path != "" {
		// Two purges deleting the last two attachments of one file would each
		// still see the other's row and leave the file. SQLite has one writer.
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", a.path); err != nil {
			return false, err
		}
	}
	res, err := tx.ExecContext(ctx, rs.q("DELETE FROM "+rs.t("attachments")+" WHERE id = ? AND COALESCE(ticket_id, 0) = ? AND COALESCE(storage_path, '') = ? AND "+where), append([]any{a.id, a.ticket, a.path}, args...)...)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if !release() {
		return false, caller.Err()
	}
	limit := time.AfterFunc(attachmentStepLimit, cancel)
	defer limit.Stop()
	var others int
	if err := tx.QueryRowContext(ctx, rs.q("SELECT COUNT(1) FROM "+rs.t("attachments")+" WHERE storage_path = ?"), a.path).Scan(&others); err != nil {
		return false, err
	}
	if a.path != "" && others == 0 {
		// The storage has a limit of its own: a slow deletion that succeeds
		// after all must still be able to commit.
		limit.Stop()
		storage, done := context.WithTimeout(ctx, attachmentStepLimit)
		err := rs.files.Delete(storage, a.path)
		done()
		limit.Reset(attachmentStepLimit) // leave time to commit
		switch {
		case errors.Is(err, errors.ErrUnsupported):
			log.Printf("escalated: data retention: the file of attachment %d is not in the attachment storage and was left: %v", a.id, err)
		case err != nil:
			log.Printf("escalated: data retention: attachment %d stays, its file could not be deleted: %v", a.id, err)
			return false, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// lockExpired locks those of the tickets that are still closed since before
// the cutoff and returns them; with bare, only those without attachments.
func (rs *RetentionService) lockExpired(ctx context.Context, tx *sql.Tx, cutoff time.Time, ids []any, bare bool) ([]any, error) {
	where := " WHERE id IN (" + placeholders(len(ids)) + ") AND status = ? AND closed_at IS NOT NULL AND closed_at < ?"
	args := append(slices.Clone(ids), models.StatusClosed, cutoff)
	if rs.q("?") == "?" {
		// SQLite has no row locks: any write keeps other writers out.
		if _, err := tx.ExecContext(ctx, "UPDATE "+rs.t("tickets")+" SET status = status"+where, args...); err != nil {
			return nil, err
		}
	} else {
		// Also keeps new rows from pointing at the tickets.
		if _, err := scanIDs(tx.QueryContext(ctx, rs.q("SELECT id FROM "+rs.t("tickets")+where+" ORDER BY id FOR UPDATE"), args...)); err != nil {
			return nil, err
		}
	}
	if bare {
		where += " AND NOT EXISTS (SELECT 1 FROM " + rs.t("attachments") + " a WHERE a.ticket_id = " + rs.t("tickets") + ".id)"
	}
	return scanIDs(tx.QueryContext(ctx, rs.q("SELECT id FROM "+rs.t("tickets")+where), args...))
}

func (rs *RetentionService) ticketIDs(ctx context.Context, query string, args ...any) ([]any, error) {
	return scanIDs(rs.db.QueryContext(ctx, rs.q(query), args...))
}

func scanIDs(rows *sql.Rows, err error) ([]any, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []any
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// deleteTickets deletes the tickets and every row pointing at them in one
// transaction, and returns how many. A ticket reopened since it was listed
// stays, and so does one that has attachments while their files are deleted
// too (its file could not be, or it came in meanwhile).
func (rs *RetentionService) deleteTickets(ctx context.Context, cutoff time.Time, ids []any) (int, error) {
	tx, err := rs.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	ids, err = rs.lockExpired(ctx, tx, cutoff, ids, rs.files != nil)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := rs.deleteTicketRows(ctx, tx, ids); err != nil {
		return 0, err
	}
	return len(ids), tx.Commit()
}

// attachmentsFollowMerges puts the attachments that merges used to leave on the
// merged ticket on the ticket their reply moved to: they are to be purged with
// that one. Without a merge from the one to the other the attachment stays, as
// its reply may be gone and the id in use by another.
func (rs *RetentionService) attachmentsFollowMerges(ctx context.Context) error {
	_, err := rs.db.ExecContext(ctx, attachmentsFollowMergesSQL(rs.t("attachments"), rs.t("replies"), rs.t("tickets")))
	return err
}

// attachmentsFollowMergesSQL is that update for tables a (attachments),
// r (replies) and t (tickets).
func attachmentsFollowMergesSQL(a, r, t string) string {
	return `WITH RECURSIVE merged (source, target) AS (
			SELECT id, merged_into_id FROM ` + t + ` WHERE merged_into_id IS NOT NULL
			UNION SELECT m.source, t.merged_into_id FROM merged m JOIN ` + t + ` t ON t.id = m.target WHERE t.merged_into_id IS NOT NULL
		)
		UPDATE ` + a + ` SET ticket_id = (SELECT r.ticket_id FROM ` + r + ` r WHERE r.id = ` + a + `.reply_id)
		WHERE ticket_id IN (SELECT source FROM merged) AND EXISTS (
			SELECT 1 FROM ` + r + ` r JOIN merged m ON m.target = r.ticket_id WHERE r.id = ` + a + `.reply_id AND m.source = ` + a + `.ticket_id)`
}

// deleteTicketRows deletes the tickets and every row pointing at them.
// Tickets merged into one of them are kept and unlinked.
func (rs *RetentionService) deleteTicketRows(ctx context.Context, tx *sql.Tx, ids []any) error {
	in := "(" + placeholders(len(ids)) + ")"
	twice := append(append([]any{}, ids...), ids...)
	statements := []struct {
		query string
		args  []any
	}{
		{"DELETE FROM " + rs.t("chat_messages") + " WHERE chat_session_id IN (SELECT id FROM " + rs.t("chat_sessions") + " WHERE ticket_id IN " + in + ")", ids},
		{"DELETE FROM " + rs.t("chat_sessions") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("side_conversation_replies") + " WHERE side_conversation_id IN (SELECT id FROM " + rs.t("side_conversations") + " WHERE ticket_id IN " + in + ")", ids},
		{"DELETE FROM " + rs.t("side_conversations") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("workflow_logs") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("delayed_actions") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("satisfaction_ratings") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("ticket_links") + " WHERE parent_ticket_id IN " + in + " OR child_ticket_id IN " + in, twice},
		{"DELETE FROM " + rs.t("custom_field_values") + " WHERE entity_type = 'ticket' AND entity_id IN " + in, ids},
		{"DELETE FROM " + rs.t("attachments") + " WHERE ticket_id IN " + in, ids},
		{"UPDATE " + rs.t("attachments") + " SET reply_id = NULL WHERE reply_id IN (SELECT id FROM " + rs.t("replies") + " WHERE ticket_id IN " + in + ")", ids},
		{"DELETE FROM " + rs.t("replies") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("ticket_tags") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("ticket_followers") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("ticket_subjects") + " WHERE ticket_id IN " + in, ids},
		{"DELETE FROM " + rs.t("ticket_activities") + " WHERE ticket_id IN " + in, ids},
		{"UPDATE " + rs.t("tickets") + " SET merged_into_id = NULL WHERE merged_into_id IN " + in, ids},
		{"DELETE FROM " + rs.t("tickets") + " WHERE id IN " + in, ids},
	}

	for _, s := range statements {
		if _, err := tx.ExecContext(ctx, rs.q(s.query), s.args...); err != nil {
			return err
		}
	}
	return nil
}

// purgeGuestVerifications deletes guest verification codes that have expired.
// It runs whatever the settings say, as Laravel's command does.
func (rs *RetentionService) purgeGuestVerifications(ctx context.Context, now time.Time, dryRun bool) (int, error) {
	count, err := rs.count(ctx, "SELECT COUNT(1) FROM "+rs.t("guest_verifications")+" WHERE expires_at <= ?", now)
	if err != nil || count == 0 || dryRun {
		return count, err
	}
	if _, err := rs.db.ExecContext(ctx, rs.q("DELETE FROM "+rs.t("guest_verifications")+" WHERE expires_at <= ?"), now); err != nil {
		return 0, err
	}
	return count, nil
}

func (rs *RetentionService) cutoff(ctx context.Context, settingKey string, now time.Time) (time.Time, bool, error) {
	setting, err := rs.store.GetSetting(ctx, settingKey)
	if err != nil {
		return time.Time{}, false, err
	}
	if setting == "" {
		setting = "never"
	}
	cutoff, enabled := RetentionCutoff(setting, now)
	return cutoff, enabled, nil
}
