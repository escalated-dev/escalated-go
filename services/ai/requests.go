package ai

import (
	"context"
	"database/sql"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sealbox"
	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
)

// Usage log statuses.
const (
	StatusSuccess = "success"
	StatusError   = "error"
)

// contentSealLabel separates sealed prompts and responses from other sealed
// values.
const contentSealLabel = "escalated ai request content"

// UsageLimit is how many usage rows the admin page shows.
const UsageLimit = 100

// Request is one usage log row.
type Request struct {
	UserID         *models.UserID
	TicketID       *int64
	ConnectionID   int64
	Feature        string
	Model          string
	InputTokens    *int
	OutputTokens   *int
	DurationMS     int
	Status         string
	Error          string
	Prompt         string
	Response       string
	StoreContent   bool
	ConnectionName *string
	ID             int64
	CreatedAt      time.Time
}

// Requests keeps the usage log in {prefix}ai_requests: one row per request
// an agent makes. Prompt and response are stored (sealed) only when the
// admin turns ai_log_content on.
type Requests struct {
	DB     *sql.DB
	Prefix string
	Secret []byte
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

func (s *Requests) table() string { return s.Prefix + "ai_requests" }

// Log writes one usage row.
func (s *Requests) Log(ctx context.Context, r *Request) error {
	now := time.Now().UTC()
	if s.Now != nil {
		now = s.Now().UTC()
	}
	var userID, prompt, response, errText any
	if r.UserID != nil && !r.UserID.Empty() {
		userID = string(*r.UserID)
	}
	if r.Error != "" {
		errText = truncateRunes(r.Error, 500)
	}
	if r.StoreContent && len(s.Secret) > 0 {
		if sealed, err := sealbox.Seal(contentSealLabel, s.Secret, []byte(r.Prompt)); err == nil {
			prompt = sealed
		}
		if r.Response != "" {
			if sealed, err := sealbox.Seal(contentSealLabel, s.Secret, []byte(r.Response)); err == nil {
				response = sealed
			}
		}
	}
	var model any
	if r.Model != "" {
		model = truncateRunes(r.Model, 200)
	}
	_, err := sqldialect.ExecInsertContext(ctx, s.DB,
		`INSERT INTO `+s.table()+` (user_id, ticket_id, ai_connection_id, feature, model, input_tokens, output_tokens, duration_ms, status, error, prompt, response, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		userID, r.TicketID, r.ConnectionID, r.Feature, model, r.InputTokens, r.OutputTokens, r.DurationMS, r.Status, errText, prompt, response, now, now)
	return err
}

// Recent returns the newest UsageLimit rows, newest first, without the
// prompt or response text.
func (s *Requests) Recent(ctx context.Context) ([]*Request, error) {
	rows, err := s.DB.QueryContext(ctx, sqldialect.Rebind(s.DB, `SELECT r.id, r.created_at, r.user_id, r.feature, c.name, r.model, r.input_tokens, r.output_tokens, r.duration_ms, r.status, r.error
		FROM `+s.table()+` r LEFT JOIN `+s.Prefix+`ai_connections c ON c.id = r.ai_connection_id
		ORDER BY r.id DESC LIMIT ?`), UsageLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Request{}
	for rows.Next() {
		var (
			r                  Request
			userID, connection sql.NullString
			model, errText     sql.NullString
			input, output, dur sql.NullInt64
		)
		if err := rows.Scan(&r.ID, &r.CreatedAt, &userID, &r.Feature, &connection, &model, &input, &output, &dur, &r.Status, &errText); err != nil {
			return nil, err
		}
		if userID.Valid && userID.String != "" {
			id := models.UserID(userID.String)
			r.UserID = &id
		}
		if connection.Valid {
			name := connection.String
			r.ConnectionName = &name
		}
		r.Model = model.String
		r.Error = errText.String
		if input.Valid {
			n := int(input.Int64)
			r.InputTokens = &n
		}
		if output.Valid {
			n := int(output.Int64)
			r.OutputTokens = &n
		}
		r.DurationMS = int(dur.Int64)
		out = append(out, &r)
	}
	return out, rows.Err()
}

// OpenContent decrypts a prompt or response stored with ai_log_content on.
func (s *Requests) OpenContent(sealed string) (string, error) {
	plain, err := sealbox.Open(contentSealLabel, s.Secret, sealed)
	return string(plain), err
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
