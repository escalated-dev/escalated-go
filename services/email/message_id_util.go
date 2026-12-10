// Package email contains pure helpers for RFC 5322 Message-ID threading
// and signed Reply-To addresses.
//
// Mirrors the NestJS reference escalated-nestjs/src/services/email/message-id.ts
// and the Spring / WordPress / .NET / Phoenix / Laravel / Rails /
// Django / Adonis ports.
//
// Message-ID format:
//
//	<ticket-{ticketID}@{domain}>             initial ticket email
//	<ticket-{ticketID}-reply-{replyID}@{domain}>  agent reply
//
// Signed Reply-To format:
//
//	reply+{ticketID}.{hmac8}@{domain}
//
// The signed Reply-To carries ticket identity even when clients strip
// our Message-ID / In-Reply-To headers — the inbound provider webhook
// verifies the 8-char HMAC-SHA256 prefix before routing a reply to its
// ticket.
//
// Agent Reply-To format (agent reply by email):
//
//	reply+{ticketID}.a{userID}.{mac16}@{domain}
//
// Given only to a staff member's notifications. It names the ticket and
// the recipient, and the MAC (the first 16 hex characters of HMAC-SHA256
// over "{ticketID}|{userID}|agent") binds the two, so it cannot be edited
// to point at another ticket or another person. The requester format
// above is unchanged.
package email

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	ticketIDPattern   = regexp.MustCompile(`(?i)ticket-(\d+)(?:-reply-\d+)?@`)
	replyLocalPattern = regexp.MustCompile(`(?i)^reply\+(\d+)\.([a-f0-9]{8})$`)

	agentUserIDPattern     = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	agentReplyLocalPattern = regexp.MustCompile(`(?i)^reply\+(\d+)\.a([A-Za-z0-9-]{1,64})\.([a-f0-9]{16})$`)
)

// AgentMACLength is the number of hex characters of HMAC-SHA256 kept in an
// agent Reply-To (64 bits): long enough that guessing one is not practical,
// short enough that the local part stays under 64 characters for most ids.
const AgentMACLength = 16

// BuildMessageID builds an RFC 5322 Message-ID. Pass 0 for replyID to
// indicate the initial ticket email (only ticket-{id} form); pass a
// positive replyID to get the reply form.
func BuildMessageID(ticketID int64, replyID int64, domain string) string {
	if replyID > 0 {
		return fmt.Sprintf("<ticket-%d-reply-%d@%s>", ticketID, replyID, domain)
	}
	return fmt.Sprintf("<ticket-%d@%s>", ticketID, domain)
}

// ParseTicketIDFromMessageID extracts the ticket id from a Message-ID
// we issued. Accepts the header value with or without angle brackets.
// Returns 0 and ok=false when the input doesn't match our shape.
func ParseTicketIDFromMessageID(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	match := ticketIDPattern.FindStringSubmatch(raw)
	if match == nil {
		return 0, false
	}
	n, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// BuildReplyTo builds a signed Reply-To address of the form
// reply+{ticketID}.{hmac8}@{domain}.
func BuildReplyTo(ticketID int64, secret, domain string) string {
	return fmt.Sprintf("reply+%d.%s@%s", ticketID, sign(ticketID, secret), domain)
}

// VerifyReplyTo verifies a reply-to address (full local@domain or just
// the local part). Returns the ticket id on match and ok=true, or 0
// and ok=false otherwise. Uses crypto/hmac.Equal for timing-safe
// comparison.
func VerifyReplyTo(address, secret string) (int64, bool) {
	if address == "" {
		return 0, false
	}
	local := address
	if at := strings.IndexByte(address, '@'); at > 0 {
		local = address[:at]
	}
	match := replyLocalPattern.FindStringSubmatch(local)
	if match == nil {
		return 0, false
	}
	ticketID, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, false
	}
	expected := sign(ticketID, secret)
	if hmac.Equal([]byte(strings.ToLower(expected)), []byte(strings.ToLower(match[2]))) {
		return ticketID, true
	}
	return 0, false
}

// sign returns the 8-character HMAC-SHA256 prefix over the ticket id.
func sign(ticketID int64, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ticketID, 10)))
	return hex.EncodeToString(mac.Sum(nil))[:8]
}

// BuildAgentReplyTo builds an agent Reply-To address of the form
// reply+{ticketID}.a{userID}.{mac16}@{domain}. ok is false when the user id
// cannot be written into an address (it must match [A-Za-z0-9-]{1,64}) or
// the secret is empty; such a recipient keeps the ticket's Reply-To.
func BuildAgentReplyTo(ticketID int64, userID, secret, domain string) (string, bool) {
	if secret == "" || !agentUserIDPattern.MatchString(userID) {
		return "", false
	}
	return fmt.Sprintf("reply+%d.a%s.%s@%s", ticketID, userID, signAgent(ticketID, userID, secret), domain), true
}

// IsAgentReplyTo reports whether an address has the agent Reply-To shape.
// It says nothing about whether the MAC is valid: use VerifyAgentReplyTo
// for that.
func IsAgentReplyTo(address string) bool {
	_, _, _, ok := parseAgentReplyTo(address)
	return ok
}

// VerifyAgentReplyTo verifies an agent Reply-To (full address or local
// part). It returns the ticket id and the user id, spelled as in the
// address (ids may be integers, UUIDs or ULIDs), when the MAC matches. The
// MAC is compared in constant time and without regard to case.
func VerifyAgentReplyTo(address, secret string) (int64, string, bool) {
	if secret == "" {
		return 0, "", false
	}
	ticketID, userID, mac, ok := parseAgentReplyTo(address)
	if !ok {
		return 0, "", false
	}
	expected := signAgent(ticketID, userID, secret)
	if !hmac.Equal([]byte(expected), []byte(strings.ToLower(mac))) {
		return 0, "", false
	}
	return ticketID, userID, true
}

func parseAgentReplyTo(address string) (int64, string, string, bool) {
	if address == "" {
		return 0, "", "", false
	}
	local := address
	if at := strings.LastIndexByte(address, '@'); at >= 0 {
		local = address[:at]
	}
	match := agentReplyLocalPattern.FindStringSubmatch(local)
	if match == nil {
		return 0, "", "", false
	}
	ticketID, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return 0, "", "", false
	}
	return ticketID, match[2], match[3], true
}

// signAgent is the MAC of an agent Reply-To: HMAC-SHA256 over
// "{ticketID}|{userID}|agent", first AgentMACLength hex characters. The
// "agent" suffix keeps it from equalling a MAC made for another purpose
// with the same key.
func signAgent(ticketID int64, userID, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ticketID, 10) + "|" + userID + "|agent"))
	return hex.EncodeToString(mac.Sum(nil))[:AgentMACLength]
}
