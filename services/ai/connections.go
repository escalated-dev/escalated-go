package ai

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sealbox"
	"github.com/escalated-dev/escalated-go/internal/sqldialect"
)

// The provider wire formats a connection can use.
const (
	DriverOpenAICompatible = "openai_compatible"
	DriverAnthropic        = "anthropic"
)

// Drivers lists the drivers in the order the admin page offers them.
var Drivers = []string{DriverOpenAICompatible, DriverAnthropic}

// keySealLabel separates sealed API keys from other sealed values.
const keySealLabel = "escalated ai api key"

// ErrNoSecret is returned when an API key would be saved but the install
// has no secret to encrypt it with.
var ErrNoSecret = errors.New("ai: no secret to encrypt the API key with")

// Connection is a provider connection: where to send prompts, with which key
// and model. APIKey is the decrypted key; it never leaves the server.
type Connection struct {
	ID        int64
	Name      string
	Driver    string
	BaseURL   string
	APIKey    string
	Model     string
	IsActive  bool
	CreatedAt time.Time
	UpdatedAt time.Time

	// HasKey reports a stored key, readable or not.
	HasKey bool
	// KeyUnreadable is set when a key is stored but does not open with the
	// install's secret (the secret changed).
	KeyUnreadable bool
}

// AdminRow is the connection as the admin page sees it: never the key.
func (c *Connection) AdminRow() map[string]any {
	return map[string]any{
		"id":          c.ID,
		"name":        c.Name,
		"driver":      c.Driver,
		"base_url":    c.BaseURL,
		"model":       c.Model,
		"is_active":   c.IsActive,
		"api_key_set": c.HasKey,
	}
}

// Connections stores the provider connections in {prefix}ai_connections,
// with each API key sealed (AES-256-GCM) under Secret.
type Connections struct {
	DB     *sql.DB
	Prefix string
	Secret []byte
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

func (s *Connections) table() string { return s.Prefix + "ai_connections" }

func (s *Connections) q(query string) string { return sqldialect.Rebind(s.DB, query) }

func (s *Connections) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

const connectionColumns = `id, name, driver, base_url, api_key, model, is_active, created_at, updated_at`

// List returns every connection, oldest first.
func (s *Connections) List(ctx context.Context) ([]*Connection, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+connectionColumns+` FROM `+s.table()+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Connection{}
	for rows.Next() {
		c, err := s.scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Get returns the connection with id, or nil.
func (s *Connections) Get(ctx context.Context, id int64) (*Connection, error) {
	return s.one(ctx, `id = ?`, id)
}

// ActiveByID returns the connection with id when it is active, or nil.
func (s *Connections) ActiveByID(ctx context.Context, id int64) (*Connection, error) {
	return s.one(ctx, `id = ? AND is_active = ?`, id, true)
}

// FirstActive returns the oldest active connection, or nil.
func (s *Connections) FirstActive(ctx context.Context) (*Connection, error) {
	return s.one(ctx, `is_active = ? ORDER BY id LIMIT 1`, true)
}

func (s *Connections) one(ctx context.Context, where string, args ...any) (*Connection, error) {
	row := s.DB.QueryRowContext(ctx, s.q(`SELECT `+connectionColumns+` FROM `+s.table()+` WHERE `+where), args...)
	c, err := s.scan(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

type scanner interface{ Scan(dest ...any) error }

func (s *Connections) scan(row scanner) (*Connection, error) {
	var (
		c   Connection
		key sql.NullString
	)
	if err := row.Scan(&c.ID, &c.Name, &c.Driver, &c.BaseURL, &key, &c.Model, &c.IsActive, &c.CreatedAt, &c.UpdatedAt); err != nil {
		return nil, err
	}
	if key.Valid && key.String != "" {
		c.HasKey = true
		plain, err := sealbox.Open(keySealLabel, s.Secret, key.String)
		if err != nil {
			c.KeyUnreadable = true
		} else {
			c.APIKey = string(plain)
		}
	}
	return &c, nil
}

// sealKey encrypts key for storage; an empty key is stored as NULL.
func (s *Connections) sealKey(key string) (any, error) {
	if key == "" {
		return nil, nil
	}
	if len(s.Secret) == 0 {
		return nil, ErrNoSecret
	}
	return sealbox.Seal(keySealLabel, s.Secret, []byte(key))
}

// Create stores a new connection, sealing c.APIKey, and sets c.ID.
func (s *Connections) Create(ctx context.Context, c *Connection) error {
	key, err := s.sealKey(c.APIKey)
	if err != nil {
		return err
	}
	now := s.now()
	res, err := sqldialect.ExecInsertContext(ctx, s.DB,
		`INSERT INTO `+s.table()+` (name, driver, base_url, api_key, model, is_active, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Name, c.Driver, c.BaseURL, key, c.Model, c.IsActive, now, now)
	if err != nil {
		return err
	}
	c.ID, err = res.LastInsertId()
	c.HasKey = c.APIKey != ""
	c.CreatedAt, c.UpdatedAt = now, now
	return err
}

// Update saves c's fields. With setKey the stored key is replaced by
// c.APIKey (cleared when it is empty); otherwise it is left alone.
func (s *Connections) Update(ctx context.Context, c *Connection, setKey bool) error {
	now := s.now()
	if !setKey {
		_, err := s.DB.ExecContext(ctx, s.q(`UPDATE `+s.table()+` SET name = ?, driver = ?, base_url = ?, model = ?, is_active = ?, updated_at = ? WHERE id = ?`),
			c.Name, c.Driver, c.BaseURL, c.Model, c.IsActive, now, c.ID)
		return err
	}
	key, err := s.sealKey(c.APIKey)
	if err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, s.q(`UPDATE `+s.table()+` SET name = ?, driver = ?, base_url = ?, api_key = ?, model = ?, is_active = ?, updated_at = ? WHERE id = ?`),
		c.Name, c.Driver, c.BaseURL, key, c.Model, c.IsActive, now, c.ID)
	if err == nil {
		c.HasKey = c.APIKey != ""
		c.KeyUnreadable = false
	}
	return err
}

// Delete removes the connection. Usage log rows keep its id (there is no
// foreign key) and show no connection name.
func (s *Connections) Delete(ctx context.Context, id int64) error {
	_, err := s.DB.ExecContext(ctx, s.q(`DELETE FROM `+s.table()+` WHERE id = ?`), id)
	return err
}

// AnyActive reports whether at least one connection is active.
func (s *Connections) AnyActive(ctx context.Context) (bool, error) {
	c, err := s.FirstActive(ctx)
	return c != nil, err
}

// Resolve is the connection every feature uses: the admin's default when it
// is active, otherwise (no default chosen) the oldest active connection. A
// default that was switched off is not replaced by another connection.
func (s *Connections) Resolve(ctx context.Context, settings *Settings) (*Connection, error) {
	if id := settings.DefaultConnectionID(ctx); id != nil {
		return s.ActiveByID(ctx, *id)
	}
	return s.FirstActive(ctx)
}
