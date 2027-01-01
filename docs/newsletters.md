# Newsletters

## Newsletters (optional, partial port)

This PR establishes the schema, models, and renderer for the newsletter system. The DB-bound planner / dispatcher / tracker services need integration with the host's `store/` layer, which is a follow-up.

```go
import (
    "github.com/escalated-dev/escalated-go/services/newsletter"
    "github.com/yuin/goldmark"
    "bytes"
)

cfg := newsletter.Config{
    BaseURL:             "https://support.example.com",
    DefaultTheme:        "default",
    TrackingEnabled:     true,
    ThemesDir:           "/path/to/templates/newsletter_themes",
    MarkdownToHTML:      func(md string) string {
        var buf bytes.Buffer
        _ = goldmark.Convert([]byte(md), &buf)
        return buf.String()
    },
    Brand: newsletter.Brand{
        Name:            "Acme",
        Accent:          "#2563eb",
        PhysicalAddress: "Acme Inc. · 123 Main St",
    },
    EnableNewsletters:   true,
}

r := newsletter.NewRenderer(cfg)
html, _ := r.Render(&delivery, &n, &contact, nil)
```

The package ships:
- `models/newsletter.go` — 5 entity structs + Contact gains `MarketingOptOutAt`
- `services/newsletter/renderer.go` — Markdown → theme → click rewrite → pixel injection
- `migrations/20260522000001_create_escalated_newsletter_system.sql` — goose SQL migration

Follow-up PR will add the Store interfaces for newsletters (postgres + sqlite) and the planner/dispatcher/tracker services that consume them.

## Click tracking

Links in sent mail go through `/n/c/{token}` and are signed with a key kept in
the settings table (`newsletter.link_key`, made on first use). An unsigned link,
from mail sent by an older version, still redirects when the newsletter contains
that address and its template has not changed since; any other address gets a
short "not valid" page. If you build your own `newsletter.Renderer`, pass
`Config.LinkKey: store.LinkKey`; without it links are unsigned and follow the
same rule. Previews, test mails and the browser page link directly.

## Sending

With `Config.EnableNewsletters` on and a `Config.NewsletterMailer`, call
`esc.DispatchNewsletters(ctx)` from your scheduler every minute: it plans the
scheduled newsletters that are due, sends the next batch within
`Newsletters.RateLimitPerMinute`, and returns. Or start
`esc.StartNewsletterDispatcher(ctx)` once, which runs it every minute until
`esc.Close()`. Both use one worker per instance, so they share the rate limit.
