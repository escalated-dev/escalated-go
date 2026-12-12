package ai

import (
	"context"
	"database/sql"
	"fmt"
	"html"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/escalated-dev/escalated-go/internal/sqldialect"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/store"
)

// DefaultMaxContextCharacters is the ticket context budget.
const DefaultMaxContextCharacters = 24000

const (
	maxArticles       = 3
	articleCharacters = 1500
)

// TicketContext builds the ticket text a prompt carries: subject, status,
// priority, department, requester name (email only when the admin allows
// it), the public conversation oldest first, internal notes only when the
// admin allows them, and for suggest-reply up to three matching published
// knowledge base articles. The oldest messages are dropped first to stay
// under MaxCharacters.
type TicketContext struct {
	Store    store.Store
	DB       *sql.DB
	Prefix   string
	Settings *Settings
	// Names and Emails look up host users; both optional.
	Names  func(ctx context.Context, id models.UserID) string
	Emails func(ctx context.Context, id models.UserID) (string, error)
	// KnowledgeBaseEnabled reports the knowledge_base_enabled setting.
	KnowledgeBaseEnabled func(ctx context.Context) bool
	// MaxCharacters is the budget; DefaultMaxContextCharacters when zero.
	MaxCharacters int
}

// Build returns the context for t. kbLink, when set, turns an article slug
// into a link to the article.
func (c *TicketContext) Build(ctx context.Context, t *models.Ticket, withKnowledgeBase bool, kbLink func(slug string) string) string {
	limit := c.MaxCharacters
	if limit <= 0 {
		limit = DefaultMaxContextCharacters
	}
	if limit < 2000 {
		limit = 2000
	}

	header := c.header(ctx, t)
	articles := ""
	if withKnowledgeBase {
		articles = c.articles(ctx, t, kbLink)
	}
	budget := limit - utf8.RuneCountInString(header) - utf8.RuneCountInString(articles)

	messages := c.messages(ctx, t)
	dropped := 0
	// Drop the oldest messages until the rest fit; the newest one always
	// stays, cut down if it alone is too long.
	for len(messages) > 1 && messagesLength(messages) > budget {
		messages = messages[1:]
		dropped++
	}
	if len(messages) > 0 && messagesLength(messages) > budget {
		cut := budget
		if cut < 500 {
			cut = 500
		}
		messages[0] = limitRunes(messages[0], cut, " [cut]")
	}

	conversation := "Conversation, oldest first:\n"
	if dropped > 0 {
		conversation += fmt.Sprintf("(%d earlier message(s) left out for length.)\n", dropped)
	}
	if len(messages) == 0 {
		conversation += "(no messages)\n"
	} else {
		conversation += strings.Join(messages, "\n")
	}
	out := header + "\n" + conversation
	if articles != "" {
		out += "\n" + articles
	}
	return strings.TrimSpace(out)
}

// requesterName is the guest's name for a guest ticket, the host user's
// otherwise (the name the ticket pages show).
func (c *TicketContext) requesterName(ctx context.Context, t *models.Ticket) string {
	if t.RequesterID == nil || t.RequesterID.Empty() {
		if t.GuestName != nil && *t.GuestName != "" {
			return *t.GuestName
		}
		return "Guest"
	}
	if c.Names != nil {
		if name := c.Names(ctx, *t.RequesterID); name != "" {
			return name
		}
	}
	return "Unknown"
}

func (c *TicketContext) requesterEmail(ctx context.Context, t *models.Ticket) string {
	if t.RequesterID == nil || t.RequesterID.Empty() {
		if t.GuestEmail != nil {
			return *t.GuestEmail
		}
		return ""
	}
	if c.Emails == nil {
		return ""
	}
	email, err := c.Emails(ctx, *t.RequesterID)
	if err != nil {
		return ""
	}
	return email
}

func (c *TicketContext) header(ctx context.Context, t *models.Ticket) string {
	department := "none"
	if t.DepartmentID != nil && c.Store != nil {
		if d, err := c.Store.GetDepartment(ctx, *t.DepartmentID); err == nil && d != nil {
			department = d.Name
		}
	}
	lines := []string{
		"Subject: " + Plain(t.Subject),
		"Status: " + readable(models.StatusName[t.Status]),
		"Priority: " + readable(models.PriorityName[t.Priority]),
		"Department: " + department,
		"Customer: " + Plain(c.requesterName(ctx, t)),
	}
	if c.Settings.Bool(ctx, "ai_include_customer_email") {
		if email := c.requesterEmail(ctx, t); email != "" {
			lines = append(lines, "Customer email: "+email)
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func readable(slug string) string {
	if slug == "" {
		return "none"
	}
	return strings.ReplaceAll(slug, "_", " ")
}

func (c *TicketContext) messages(ctx context.Context, t *models.Ticket) []string {
	type entry struct {
		at   string
		who  string
		body string
	}
	requester := c.requesterName(ctx, t)
	entries := []entry{}
	if strings.TrimSpace(t.Description) != "" {
		entries = append(entries, entry{stamp(t.CreatedAt), "Customer (" + Plain(requester) + ")", t.Description})
	}

	filters := models.ReplyFilters{TicketID: t.ID}
	if !c.Settings.Bool(ctx, "ai_include_internal_notes") {
		public := false
		filters.Internal = &public
	}
	if c.Store != nil {
		replies, err := c.Store.ListReplies(ctx, filters)
		if err == nil {
			sort.SliceStable(replies, func(i, j int) bool {
				if !replies[i].CreatedAt.Equal(replies[j].CreatedAt) {
					return replies[i].CreatedAt.Before(replies[j].CreatedAt)
				}
				return replies[i].ID < replies[j].ID
			})
			for _, r := range replies {
				entries = append(entries, entry{stamp(r.CreatedAt), c.author(ctx, t, r, requester), r.Body})
			}
		}
	}

	out := []string{}
	for _, e := range entries {
		text := Plain(e.body)
		if text == "" {
			continue
		}
		out = append(out, "["+e.at+"] "+e.who+":\n"+text+"\n")
	}
	return out
}

func (c *TicketContext) author(ctx context.Context, t *models.Ticket, r *models.Reply, requester string) string {
	customer := r.AuthorID == nil || r.AuthorID.Empty() || (t.RequesterID != nil && *t.RequesterID == *r.AuthorID)
	var name string
	switch {
	case r.IsSystem && (r.AuthorID == nil || r.AuthorID.Empty()):
		customer = false
		name = "System"
	case r.AuthorID == nil || r.AuthorID.Empty():
		name = requester
	case customer:
		name = requester
		if c.Names != nil {
			if n := c.Names(ctx, *r.AuthorID); n != "" {
				name = n
			}
		}
	default:
		name = "Agent"
		if r.AuthorName != nil && *r.AuthorName != "" {
			name = *r.AuthorName
		} else if c.Names != nil {
			if n := c.Names(ctx, *r.AuthorID); n != "" {
				name = n
			}
		}
	}
	if r.IsInternal {
		return "Internal note by agent (" + Plain(name) + "), not visible to the customer"
	}
	if customer {
		return "Customer (" + Plain(name) + ")"
	}
	return "Agent (" + Plain(name) + ")"
}

var nonWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// searchWords are the subject words of four or more characters, longest
// first, at most five.
func searchWords(subject string) []string {
	seen := map[string]bool{}
	words := []string{}
	for _, w := range nonWord.Split(strings.ToLower(subject), -1) {
		if utf8.RuneCountInString(w) >= 4 && !seen[w] {
			seen[w] = true
			words = append(words, w)
		}
	}
	sort.SliceStable(words, func(i, j int) bool {
		return utf8.RuneCountInString(words[i]) > utf8.RuneCountInString(words[j])
	})
	if len(words) > 5 {
		words = words[:5]
	}
	return words
}

func likePattern(word string) string {
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(word) + "%"
}

func (c *TicketContext) articles(ctx context.Context, t *models.Ticket, kbLink func(string) string) string {
	if c.DB == nil || !c.Settings.Bool(ctx, "ai_knowledge_base") {
		return ""
	}
	if c.KnowledgeBaseEnabled != nil && !c.KnowledgeBaseEnabled(ctx) {
		return ""
	}
	words := searchWords(t.Subject)
	if len(words) == 0 {
		return ""
	}
	where := make([]string, 0, len(words))
	args := []any{models.ArticleStatusPublished}
	for _, w := range words {
		where = append(where, "LOWER(title) LIKE ? ESCAPE '!' OR LOWER(body) LIKE ? ESCAPE '!'")
		args = append(args, likePattern(w), likePattern(w))
	}
	args = append(args, likePattern(words[0]))
	query := fmt.Sprintf(`SELECT title, slug, body FROM %sarticles WHERE status = ? AND (%s)
		ORDER BY CASE WHEN LOWER(title) LIKE ? ESCAPE '!' THEN 0 ELSE 1 END, updated_at DESC, id DESC LIMIT %d`,
		c.Prefix, strings.Join(where, " OR "), maxArticles)
	rows, err := c.DB.QueryContext(ctx, sqldialect.Rebind(c.DB, query), args...)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var b strings.Builder
	found := 0
	for rows.Next() {
		var title, slug string
		var body sql.NullString
		if err := rows.Scan(&title, &slug, &body); err != nil {
			return ""
		}
		if found == 0 {
			b.WriteString("Knowledge base articles that may help:\n")
		}
		found++
		b.WriteString("\nTitle: " + Plain(title) + "\n")
		if kbLink != nil {
			b.WriteString("Link: " + kbLink(slug) + "\n")
		}
		b.WriteString(limitRunes(Plain(body.String), articleCharacters, " [cut]") + "\n")
	}
	if rows.Err() != nil {
		return ""
	}
	return b.String()
}

func messagesLength(messages []string) int {
	n := len(messages)
	for _, m := range messages {
		n += utf8.RuneCountInString(m)
	}
	return n
}

// limitRunes cuts s to n characters plus end, as Laravel's Str::limit.
func limitRunes(s string, n int, end string) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimRightFunc(string([]rune(s)[:n]), unicode.IsSpace) + end
}

var (
	brTag       = regexp.MustCompile(`(?i)<\s*br\s*/?>`)
	blockEnd    = regexp.MustCompile(`(?i)</\s*(p|div|li|h[1-6]|blockquote|tr)\s*>`)
	htmlTag     = regexp.MustCompile(`(?s)<!--.*?-->|<[^>]*>`)
	spaceRun    = regexp.MustCompile(`[ \t]+`)
	lineSpaces  = regexp.MustCompile(` *\n *`)
	blankLines  = regexp.MustCompile(`\n{3,}`)
	fenceTagsRe = regexp.MustCompile(`(?i)<\s*(/?)\s*(ticket|draft)\b`)
)

// Plain turns HTML into plain text: block ends become line breaks, tags go,
// entities are decoded, runs of blank lines collapse.
func Plain(text string) string {
	text = brTag.ReplaceAllString(text, "\n")
	text = blockEnd.ReplaceAllString(text, "\n")
	text = html.UnescapeString(htmlTag.ReplaceAllString(text, ""))
	text = strings.ReplaceAll(text, " ", " ")
	text = spaceRun.ReplaceAllString(text, " ")
	text = lineSpaces.ReplaceAllString(text, "\n")
	text = blankLines.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}

// Fence keeps untrusted text from opening or closing the blocks that mark
// it as data.
func Fence(text string) string {
	return fenceTagsRe.ReplaceAllString(text, "[$1$2")
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04")
}
