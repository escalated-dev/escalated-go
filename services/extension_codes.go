package services

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"regexp"
	"time"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
)

var extensionVerifier = regexp.MustCompile("^[A-Za-z0-9._~-]{43,128}$")

// ApproveExtension stores only the digest of a one-minute grant.
func (s *APITokenService) ApproveExtension(ctx context.Context, user models.UserID, challenge, uri, id, name string) (string, error) {
	table := s.Prefix + "extension_codes"
	now := s.now().UTC()
	if _, err := s.DB.ExecContext(ctx, sqldialect.Rebind(s.DB, "DELETE FROM "+table+" WHERE expires_at < ?"), now); err != nil {
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	_, err := s.DB.ExecContext(ctx, sqldialect.Rebind(s.DB, "INSERT INTO "+table+" (digest,user_id,challenge,redirect_uri,extension_id,client_name,expires_at) VALUES (?,?,?,?,?,?,?)"), HashAPIToken(code), string(user), challenge, uri, id, name, now.Add(time.Minute))
	if err != nil {
		return "", err
	}
	return code, nil
}

// ExchangeExtension consumes the grant even on a verifier mismatch. Empty text
// means an invalid grant. Reuse revokes the token issued by the first request.
func (s *APITokenService) ExchangeExtension(ctx context.Context, code, uri, verifier string, staff func(models.UserID) (bool, error)) (string, models.UserID, error) {
	table := s.Prefix + "extension_codes"
	bind := func(q string) string { return sqldialect.Rebind(s.DB, q) }
	digest := HashAPIToken(code)
	var user models.UserID
	var challenge, redirect, id, name string
	var expiry time.Time
	err := s.DB.QueryRowContext(ctx, bind("SELECT user_id,challenge,redirect_uri,extension_id,client_name,expires_at FROM "+table+" WHERE digest=?"), digest).Scan(&user, &challenge, &redirect, &id, &name, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	// A host resolver may need the same connection on SQLite.
	allowed, err := staff(user)
	if err != nil {
		return "", "", err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback() }()
	claim, err := tx.ExecContext(ctx, bind("UPDATE "+table+" SET used=TRUE WHERE digest=? AND used=FALSE"), digest)
	if err != nil {
		return "", "", err
	}
	count, err := claim.RowsAffected()
	if err != nil {
		return "", "", err
	}
	if count == 0 {
		_, err = tx.ExecContext(ctx, bind("DELETE FROM "+s.table()+" WHERE kind=? AND id=(SELECT issued_token_id FROM "+table+" WHERE digest=?)"), models.APITokenKindExtension, digest)
		if err != nil {
			return "", "", err
		}
		return "", "", tx.Commit()
	}
	now := s.now().UTC()
	sum := sha256.Sum256([]byte(verifier))
	actual := base64.RawURLEncoding.EncodeToString(sum[:])
	if !allowed || !now.Before(expiry) || uri != redirect || !extensionVerifier.MatchString(verifier) || subtle.ConstantTimeCompare([]byte(actual), []byte(challenge)) != 1 {
		return "", "", tx.Commit()
	}
	label := "Browser extension"
	if name != "" {
		label += " (" + name + ")"
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", "", err
	}
	plain := hex.EncodeToString(raw)
	token, err := sqldialect.ExecInsertOn(ctx, s.DB, tx, "INSERT INTO "+s.table()+" (user_id,name,token,abilities,kind,extension_id,created_at,updated_at) VALUES (?,?,?,?,?,?,?,?)", string(user), label, HashAPIToken(plain), `["agent"]`, models.APITokenKindExtension, id, now, now)
	if err != nil {
		return "", "", err
	}
	rowID, err := token.LastInsertId()
	if err != nil {
		return "", "", err
	}
	if _, err = tx.ExecContext(ctx, bind("UPDATE "+table+" SET issued_token_id=? WHERE digest=?"), rowID, digest); err != nil {
		return "", "", err
	}
	if err = tx.Commit(); err != nil {
		return "", "", err
	}
	return plain, user, nil
}
