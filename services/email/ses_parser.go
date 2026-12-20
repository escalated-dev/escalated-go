package email

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
)

// ErrSESSubscriptionConfirmation is returned by SESInboundParser when
// the webhook receives an SNS subscription-confirmation envelope. The
// host app must fetch the SubscribeURL (surfaced via
// SESSubscriptionConfirmation) out-of-band to activate the
// subscription. Callers can distinguish this from a parse failure via
// errors.Is.
var ErrSESSubscriptionConfirmation = errors.New("SES subscription confirmation received")

// SESSubscriptionConfirmation carries the SubscribeURL that host apps
// must GET to activate the SNS subscription. Returned wrapped in
// ErrSESSubscriptionConfirmation via errors.As.
type SESSubscriptionConfirmation struct {
	TopicARN     string
	SubscribeURL string
	Token        string
}

func (s *SESSubscriptionConfirmation) Error() string {
	return fmt.Sprintf("SES subscription confirmation for topic %s; GET %s to confirm", s.TopicARN, s.SubscribeURL)
}

func (s *SESSubscriptionConfirmation) Unwrap() error { return ErrSESSubscriptionConfirmation }

// SESInboundParser parses AWS SES inbound mail delivered via SNS HTTP
// subscription. SES receipt rules publish a JSON envelope containing
// either:
//
//   - Type: "SubscriptionConfirmation" — one-time on subscription
//     setup. Parse returns ErrSESSubscriptionConfirmation wrapped in
//     an *SESSubscriptionConfirmation carrying the SubscribeURL the
//     host must GET to activate the subscription.
//   - Type: "Notification" — the actual inbound delivery. The inner
//     Message is a JSON-encoded SES notification with mail.commonHeaders
//     and optionally a raw MIME content field (base64 when the SNS action's
//     encoding is BASE64).
//
// Parse extracts the threading metadata (from / to / subject / the
// Message-ID triple) from commonHeaders and best-effort-decodes the
// body from inline MIME or an explicitly configured SES S3 bucket.
// As with receipt verdicts, the relay must authenticate SNS before parsing.
type SESInboundParser struct{}

// Name returns the adapter label — matches the ?adapter= query param
// or X-Escalated-Adapter header value.
func (SESInboundParser) Name() string { return "ses" }

// Parse normalizes the SNS envelope into an InboundMessage. Accepts
// the raw JSON body (or an already-decoded map).
func (SESInboundParser) Parse(rawPayload interface{}) (InboundMessage, error) {
	envelope, err := coerceToMap(rawPayload)
	if err != nil {
		return InboundMessage{}, err
	}

	snsType := stringAt(envelope, "Type")
	switch snsType {
	case "SubscriptionConfirmation":
		return InboundMessage{}, &SESSubscriptionConfirmation{
			TopicARN:     stringAt(envelope, "TopicArn"),
			SubscribeURL: stringAt(envelope, "SubscribeURL"),
			Token:        stringAt(envelope, "Token"),
		}
	case "Notification":
		// fall through
	default:
		return InboundMessage{}, fmt.Errorf("unsupported SNS envelope type: %q", snsType)
	}

	// SNS wraps the SES payload in a JSON string at Message.
	messageJSON := stringAt(envelope, "Message")
	if messageJSON == "" {
		return InboundMessage{}, errors.New("SES notification has no Message body")
	}

	var notification map[string]interface{}
	if err := json.Unmarshal([]byte(messageJSON), &notification); err != nil {
		return InboundMessage{}, fmt.Errorf("SES notification Message is not valid JSON: %w", err)
	}

	mailObj, _ := notification["mail"].(map[string]interface{})
	common, _ := mailObj["commonHeaders"].(map[string]interface{})

	fromEmail, fromName := parseFirstAddressList(common["from"])
	toEmail, _ := parseFirstAddressList(common["to"])

	subject := stringAt(common, "subject")
	messageID := stringAt(common, "messageId")
	inReplyTo := stringAt(common, "inReplyTo")
	references := stringAt(common, "references")

	headers := extractSESHeaders(mailObj)
	// Fallbacks from the headers array when commonHeaders is missing
	// the threading fields (SES only populates commonHeaders for
	// well-known headers — In-Reply-To / References aren't always
	// surfaced there).
	if messageID == "" {
		messageID = headers["Message-ID"]
	}
	if inReplyTo == "" {
		inReplyTo = headers["In-Reply-To"]
	}
	if references == "" {
		references = headers["References"]
	}

	raw, err := sesContent(notification)
	if err != nil {
		return InboundMessage{}, err
	}
	bodyText, bodyHTML, attachments := extractSESBody(raw)

	return InboundMessage{
		FromEmail:   fromEmail,
		FromName:    fromName,
		ToEmail:     toEmail,
		Subject:     subject,
		BodyText:    bodyText,
		BodyHTML:    bodyHTML,
		MessageID:   messageID,
		InReplyTo:   inReplyTo,
		References:  references,
		Headers:     headers,
		Attachments: attachments,
		// The receipt verdicts, from the notification AWS signs. Any
		// Authentication-Results header inside the message is not read.
		Authentication: sesAuthentication(notification, mailObj),
	}, nil
}

// sesAuthentication reads receipt.spfVerdict / dkimVerdict / dmarcVerdict.
func sesAuthentication(notification, mailObj map[string]interface{}) *SenderAuthentication {
	receipt, _ := notification["receipt"].(map[string]interface{})
	var signatures []string
	arr, _ := mailObj["headers"].([]interface{})
	for _, entry := range arr {
		obj, ok := entry.(map[string]interface{})
		if ok && strings.EqualFold(stringAt(obj, "name"), "DKIM-Signature") {
			signatures = append(signatures, stringAt(obj, "value"))
		}
	}
	if a := SenderAuthenticationFromSES(receipt, stringAt(mailObj, "source"), signatures); a != nil {
		return a
	}
	// No verdicts at all: still an SES notification, so the trusted
	// authserv-id list (meant for Authentication-Results headers) does not
	// apply, and EvaluateSenderAuthentication answers AuthNotConfigured.
	return &SenderAuthentication{Source: AuthSourceSES}
}

// parseFirstAddressList accepts a JSON array of RFC 5322 address
// strings (e.g. `["Alice <alice@example.com>"]`) and returns the
// first entry's email + display name. Returns ("", "") for missing
// or malformed inputs.
func parseFirstAddressList(raw interface{}) (string, string) {
	arr, ok := raw.([]interface{})
	if !ok || len(arr) == 0 {
		return "", ""
	}
	first, _ := arr[0].(string)
	if first == "" {
		return "", ""
	}

	addr, err := mail.ParseAddress(first)
	if err != nil {
		// Not a parseable RFC 5322 address — return the raw string as
		// the email so downstream callers have something to work with.
		return strings.TrimSpace(first), ""
	}
	return addr.Address, addr.Name
}

// extractSESHeaders pulls the `mail.headers` array (each entry:
// `{"name":"X","value":"Y"}`) into a flat map keyed by header name.
func extractSESHeaders(mailObj map[string]interface{}) map[string]string {
	out := make(map[string]string)
	arr, ok := mailObj["headers"].([]interface{})
	if !ok {
		return out
	}
	for _, entry := range arr {
		obj, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}
		name := stringAt(obj, "name")
		value := stringAt(obj, "value")
		if name != "" {
			out[name] = value
		}
	}
	return out
}

func sesContent(notification map[string]any) ([]byte, error) {
	receipt, _ := notification["receipt"].(map[string]any)
	action, _ := receipt["action"].(map[string]any)
	if content := stringAt(notification, "content"); content != "" {
		return sesInlineContent(content, stringAt(action, "encoding")), nil
	}
	if stringAt(action, "type") == "S3" {
		return sesStoredMessage(action)
	}
	return nil, nil
}

// sesInlineContent returns the raw MIME of an SNS action notification. The
// action's encoding is "BASE64" or "UTF8" (the default); the sample
// notification in the SES documentation has none and carries raw MIME.
// Base64 is decoded; anything else is raw MIME, except that content with no
// encoding which is entirely valid base64 is still decoded, as earlier
// releases did.
func sesInlineContent(content, encoding string) []byte {
	if encoding == "" || strings.EqualFold(encoding, "BASE64") {
		if raw, err := base64.StdEncoding.DecodeString(content); err == nil {
			return raw
		}
	}
	return []byte(content)
}

func extractSESBody(raw []byte) (string, string, []InboundAttachment) {
	var attachments []InboundAttachment
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return "", "", nil
	}

	contentType := msg.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		// Treat unparseable Content-Type as plain text.
		body, _ := io.ReadAll(msg.Body)
		return string(body), "", nil
	}

	if !strings.HasPrefix(mediaType, "multipart/") {
		body, _ := io.ReadAll(msg.Body)
		if isQuotedPrintable(msg.Header.Get("Content-Transfer-Encoding")) {
			body = decodeQuotedPrintable(body)
		}
		if strings.EqualFold(mediaType, "text/html") {
			return "", string(body), nil
		}
		return string(body), "", nil
	}

	boundary, ok := params["boundary"]
	if !ok || boundary == "" {
		return "", "", nil
	}

	var text, html string
	reader := multipart.NewReader(msg.Body, boundary)
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		partType, _, _ := mime.ParseMediaType(part.Header.Get("Content-Type"))
		partBody, _ := io.ReadAll(part)
		if isQuotedPrintable(part.Header.Get("Content-Transfer-Encoding")) {
			partBody = decodeQuotedPrintable(partBody)
		}

		if strings.EqualFold(part.Header.Get("Content-Transfer-Encoding"), "base64") {
			decoded, err := base64.StdEncoding.DecodeString(string(partBody))
			if err != nil {
				continue
			}
			partBody = decoded
		}
		if name := part.FileName(); name != "" {
			attachments = append(attachments, InboundAttachment{Name: name, ContentType: partType, Content: partBody, SizeBytes: int64(len(partBody))})
			continue
		}
		switch {
		case strings.EqualFold(partType, "text/plain") && text == "":
			text = string(partBody)
		case strings.EqualFold(partType, "text/html") && html == "":
			html = string(partBody)
		}
	}
	return text, html, attachments
}

func isQuotedPrintable(header string) bool {
	return strings.EqualFold(strings.TrimSpace(header), "quoted-printable")
}

func decodeQuotedPrintable(body []byte) []byte {
	decoded, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(string(body))))
	if err != nil {
		return body
	}
	return decoded
}
