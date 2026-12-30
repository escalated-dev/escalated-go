package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/escalated-dev/escalated-go/internal/testdb"
	"github.com/escalated-dev/escalated-go/models"
)

// A chat session and its ticket are saved together: when either is not there to
// be saved, the other stays as it was.
func TestUpdateChatSessionAndTicketNeedsBoth(t *testing.T) {
	ctx := context.Background()
	s := testdb.Store(t, testdb.Open(t))
	both := s.(interface {
		UpdateChatSessionAndTicket(context.Context, *models.ChatSession, *models.Ticket) error
	})
	ticket := &models.Ticket{Subject: "Before", Description: "Hello", TicketType: "question"}
	if err := s.CreateTicket(ctx, ticket); err != nil {
		t.Fatal(err)
	}
	session := &models.ChatSession{TicketID: ticket.ID, Status: models.ChatStatusActive}
	if err := s.CreateChatSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"ticket", "session"} {
		cs, tk := *session, *ticket
		cs.Status, tk.Subject = models.ChatStatusWaiting, "After"
		if gone == "ticket" {
			tk.ID = 999999
		} else {
			cs.ID = 999999
		}
		if err := both.UpdateChatSessionAndTicket(ctx, &cs, &tk); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("without the %s: %v, want sql.ErrNoRows", gone, err)
		}
		if got, err := s.GetChatSession(ctx, session.ID); err != nil || got.Status != models.ChatStatusActive {
			t.Errorf("without the %s the session changed: %+v %v", gone, got, err)
		}
		if got, err := s.GetTicket(ctx, ticket.ID); err != nil || got.Subject != "Before" {
			t.Errorf("without the %s the ticket changed: %+v %v", gone, got, err)
		}
	}
}
