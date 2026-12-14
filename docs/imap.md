# Poll an IMAP mailbox

Run the inbound receipt migration first. Use one scheduler per mailbox and a dedicated account with access to that mailbox. Polling only starts when the host calls `PollIMAP` on the configured inbound service.

```go
service := app.InboundEmailService(writer)
completed, err := service.PollIMAP(ctx, email.IMAPConfig{
    Host: "imap.example.com",
    Username: os.Getenv("SUPPORT_IMAP_USER"),
    Password: os.Getenv("SUPPORT_IMAP_PASSWORD"),
    StoreAttachments: saveFiles,
})
```

The host supplies its usual ticket writer and a function matching
`func(context.Context, email.InboundMessage, email.ProcessResult) error`.
Store files privately, validate file types, and use a key based on the message,
ticket or reply, and attachment index so retries can safely repeat the callback.
When no callback is provided a message with attachments that created a record
remains unread and the poll reports an error.

The default is port 993 with verified TLS, folder INBOX, and 25 unread messages
per call. Set `Port`, `Mailbox` and `BatchSize` (1–100) as needed. A poll has a
five-minute timeout. Messages over 10 MiB stay unread. Check the mailbox for
oversized messages and persistent failures that could fill a batch.

Each message is fetched with BODY.PEEK. The service uses the same routing and
sender verification as the webhook. If a message lacks a Message-ID, a hash
of the mailbox identity, UIDVALIDITY and UID keeps retries stable. A completed
or deliberately rejected delivery is marked seen only after processing.
Parsing, storage and routing failures stay unread. If flagging fails after a
write, the next poll reuses the original ticket or reply.
