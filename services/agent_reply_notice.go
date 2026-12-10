package services

import (
	"context"
	"fmt"

	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/services/email"
)

// AgentReplyRejectionReasons are the notice wording for each rejection
// that tells the agent.
var AgentReplyRejectionReasons = map[string]string{
	email.RejectSenderMismatch:              "it was sent from an address that does not match your account.",
	email.RejectNotAuthenticated:            "your mail server did not prove the message came from your domain (DMARC, or SPF and DKIM, did not pass).",
	email.RejectAuthenticationNotConfigured: "sender checks for replies by email are not set up yet. An administrator needs to finish the setup under Settings > Replies by Email.",
	email.RejectDomainNotAllowed:            "replies by email are not accepted from your email domain.",
	email.RejectNoAccess:                    "you no longer have access to this ticket.",
	email.RejectTicketNotFound:              "the ticket no longer exists.",
	email.RejectEmptyBody:                   "no new text was found above the quoted message.",
}

// AgentReplyRejectionMailer tells a staff member that their emailed reply
// did not post, and why (email.AgentReplyNotifier). The notice goes to the
// address stored on their account, is marked Auto-Submitted:
// auto-generated so an out-of-office responder does not answer it, and has
// no Reply-To, so replying to it cannot post on a ticket.
type AgentReplyRejectionMailer struct {
	Mailer MailSender
	From   string
	// TicketURL returns the agent link to a ticket; nil, or "", leaves it
	// out. No link is given for a no_access rejection.
	TicketURL func(t *models.Ticket) string
}

// AgentReplyRejected sends the notice.
func (m *AgentReplyRejectionMailer) AgentReplyRejected(ctx context.Context, n email.AgentReplyRejection) error {
	if m == nil || m.Mailer == nil || n.To == "" {
		return nil
	}
	reference := fmt.Sprintf("#%d", n.TicketID)
	if n.Ticket != nil && n.Ticket.Reference != "" {
		reference = n.Ticket.Reference
	}
	reason, ok := AgentReplyRejectionReasons[n.Reason]
	if !ok {
		reason = "it could not be accepted (" + n.Reason + ")."
	}
	text := "Your emailed reply to ticket " + reference + " did not post: " + reason +
		"\n\nOpen the ticket to reply there instead."
	if n.Ticket != nil && n.Reason != email.RejectNoAccess && m.TicketURL != nil {
		if url := m.TicketURL(n.Ticket); url != "" {
			text += "\n\nView the ticket: " + url
		}
	}
	return m.Mailer.SendMail(ctx, Mail{
		To:      n.To,
		From:    m.From,
		Subject: "Your reply to " + reference + " did not post",
		Text:    text,
		Headers: map[string]string{"Auto-Submitted": "auto-generated"},
	})
}
