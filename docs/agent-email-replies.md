# Agent replies by email

Staff can answer a ticket notification from their own mailbox. The reply
posts on the ticket as them, and the customer is emailed as for a reply
typed in the app. Off by default.

This is the Go port of escalated-laravel's reply-by-email feature. The
address format, the checks, their order and the rejection codes are the
same in every Escalated backend.

## Turning it on

Agent replies need the inbound email webhook (a `handlers.InboundEmailHandler`
your app mounts), an inbound secret, and a way to tell who is staff:

```go
cfg.Notifications.InboundSecret = os.Getenv("ESCALATED_INBOUND_SECRET")
cfg.Notifications.Domain = "support.example.com" // the domain your inbound provider receives
cfg.Notifications.Replies.AgentRepliesEnabled = true // or ESCALATED_AGENT_EMAIL_REPLIES=true
cfg.UserEmail = users.EmailByID                       // the agent's stored address
cfg.TicketAccessUserResolver = users.TicketAccessUser // Agent / Admin flags; else APITokenOwner

esc, _ := escalated.New(cfg)
service := esc.InboundEmailService(myTicketWriter) // email.TicketWriter over esc.NewTicketService()
http.Handle("/escalated/webhook/email/inbound",
    handlers.NewInboundEmailHandler(service, cfg.Notifications.InboundSecret,
        email.PostmarkInboundParser{}, email.MailgunInboundParser{}, email.SESInboundParser{}))
```

`Escalated.InboundEmailService` wires everything below from `Config`. A host
that builds `email.NewInboundEmailService` itself adds
`WithReplySettings(esc.ReplySettings())` and `WithAgentReplies(...)` with its
own `email.AgentDirectory`.

Who is staff comes from `Config.TicketAccessUserResolver` (`Agent` or
`Admin`), else `Config.APITokenOwner` (which defaults to `UserDirectory`).
With neither set, every agent reply is rejected as `no_access`.

The inbound secret signs the reply addresses, so without it no agent address
is issued and the switch on the Settings page is hidden with a note
(`agent_replies_notice`). The other options can be set in
`NotificationConfig.Replies` (or the environment variables below) or on
**Admin > Settings > Replies by Email**; a value saved there wins.

| Setting key | `NotificationConfig.Replies` field | Environment variable | Default |
|---|---|---|---|
| `agent_replies_enabled` | `AgentRepliesEnabled` | `ESCALATED_AGENT_EMAIL_REPLIES` | `false` |
| `agent_replies_require_authentication` | `AgentRepliesRequireAuthentication` | `ESCALATED_AGENT_EMAIL_REPLIES_REQUIRE_AUTH` | `true` |
| `agent_replies_allowed_domains` | `AgentRepliesAllowedDomains` | | empty (any domain) |
| `agent_replies_notify_on_rejection` | `AgentRepliesNotifyOnRejection` | | `true` |
| `agent_replies_trusted_authserv_ids` | `AgentRepliesTrustedAuthservIDs` | `ESCALATED_AGENT_EMAIL_REPLIES_TRUSTED_AUTHSERV_IDS` (comma-separated) | empty (no header trusted) |
| `reopen_on_requester_reply` | `ReopenOnRequesterReply` | `ESCALATED_REOPEN_ON_REQUESTER_REPLY` | `always` |
| `reopen_on_agent_reply` | `ReopenOnAgentReply` | `ESCALATED_REOPEN_ON_AGENT_REPLY` | `never` |
| `strip_quoted_requester_replies` | `StripQuotedRequesterReplies` | `ESCALATED_STRIP_QUOTED_REQUESTER_REPLIES` | `false` |

Environment variables are read through `Config.Getenv` only for fields left
unset. The settings table cannot tell an empty value from a missing one, so
a list saved empty on the Settings page falls back to the configured list.

## What changes in outgoing mail

While the option is on, every ticket notification sent to a staff member
(the assignee or a follower who is staff) who is not the ticket's requester
carries a Reply-To bound to that person:

```
reply+{ticketId}.a{userId}.{mac}@{domain}
mac = first 16 hex characters of HMAC-SHA256("{ticketId}|{userId}|agent", inbound secret)
```

Customers, and staff who are the requester, keep the ticket's Reply-To
(`reply+{ticketId}.{hmac8}@{domain}`), unchanged. With the option off, every
notification is exactly what it was before.

Notifications also start with a marker line, `##- Reply above this line -##`,
and staff copies add: "Reply to this email to answer the customer, or start
with #note for an internal note." Staff copies of the new ticket, assignment,
escalation and SLA breach emails also quote the ticket description, so there
is something to answer. The marker is added only while agent replies or
requester stripping are on. The wording is English.

User ids are written into the address as they are, so they must match
`[A-Za-z0-9-]{1,64}`; a user whose id does not keeps the ticket's Reply-To.
With UUID ids the local part is about 70 characters, over the 64 that RFC
5321 allows. Send a test reply through your inbound provider and your
agents' mail clients before relying on it.

## What happens to an incoming reply

A message whose recipient (the parser's `ToEmail`, or the `To`,
`Delivered-To` or `X-Original-To` header) has the agent address shape is
handled here and never opens a ticket. An automatic reply (out of office:
`Auto-Submitted`, `Precedence: bulk|junk|auto_reply`, `X-Autoreply`) is
ignored first, with outcome `ignored` and no notice. Then, in order:

| Check | Rejection reason | Notice |
|---|---|---|
| The address MAC verifies | `invalid_address` | no |
| The user it names exists (`UserEmail` returns an address) | `unknown_user` | no |
| The ticket it names exists | `ticket_not_found` | yes |
| `From` equals the user's stored email (case-insensitive) | `sender_mismatch` | yes |
| The user is staff and may see the ticket (visibility, departments, accounts); with roles and permissions on, they hold `reply.create` (`reply.create_internal` for a `#note`) | `no_access` | yes |
| The `From` domain is in `allowed_domains`, when the list is set | `domain_not_allowed` | yes |
| Sender authentication passes, when `require_authentication` is on | `not_authenticated`, or `authentication_not_configured` for header results with no trusted authserv-id set | yes |
| Text is left after the quoted history is cut | `empty_body` | yes |

Identity comes from the signed address. `From` and sender authentication only
confirm it.

A rejected message gets outcome `rejected` with the code in
`ProcessResult.Reason`; the webhook answers 200 with `status: "rejected"` and
`reason`, so the provider does not retry, and the rejection is logged. The notice
goes to the address stored on the user's account, never to the `From`
address, at most three per person per hour (counted in
`Config.GuestRateLimit.Store` when set, else in memory), and only while
`notify_on_rejection` is on and `Config.Mailer` is set. It is marked
`Auto-Submitted: auto-generated` and has no Reply-To, so answering it cannot
post anything.

### Provider retries

Run the package migrations before upgrading. The configured inbound service
stores a receipt in `<prefix>inbound_receipts` for mail with a Message-ID.
The key hashes the normalized sender and trimmed ID. Receipts keep the outcome
and record IDs without storing message bodies. Retries return the recorded
result without sending another notice or queuing more attachment downloads.
Messages without IDs remain independent.

Overlapping deliveries return `skipped`. A failed attempt before the insert
releases its claim. If a worker disappears, another delivery can reclaim it
after ten minutes. The built-in stores commit the receipt and ticket or reply
together. Forward the incoming context to the store. Custom writers using an
external database must handle retries around their own writes. If constructing
the service directly, call `WithReceipts(db, prefix)` to enable the same log.

An accepted reply is posted through the `TicketWriter` (`TicketService.AddReply`)
as author type `User` and the agent's id, so `reply.created` fires and the
requester is emailed as usual. Provider-hosted attachments are returned in
`PendingAttachmentDownloads`, as for requester replies. The ticket's status
then follows `reopen_on_agent_reply` (default `never`).

A plain-text part is preferred. An HTML-only reply is cut, then reduced to a
short list of formatting tags (links and images keep `http`, `https` and
`mailto` URLs only).

### Internal notes

If the first non-empty line of the reply is `#note` (on its own, any case),
that line is removed and the rest is saved as an internal note. Notes email
no customer and never reopen the ticket.

### An agent writing to the ticket's address

A staff member who replies to the ticket's own Reply-To (for example a copy
they received before the option was on) gets the behaviour from before: the
message opens a new ticket. Only the agent address posts.

## Sender authentication

The rule: DMARC passes for the `From` domain, or SPF and DKIM both pass for
domains aligned with it. "Aligned" is the `From` domain itself or a subdomain
of it (DMARC's relaxed mode without the public suffix list).

Which results count:

- **SES receipt verdicts** come from the signed Amazon SNS notification.
  The webhook authenticates the relay using `X-Escalated-Inbound-Secret`.
  The relay must verify the SNS signature and expected topic before adding
  that header and forwarding the notification. Use the AWS SNS message
  validator for the topic's signature version. The relay also handles SNS
  subscription confirmation.
- **An `Authentication-Results` header** (Postmark, Mailgun) counts only when
  its authserv-id, the name at the start of the header, is listed in
  `trusted_authserv_ids`. Only the first such header on the message is read.
  With the list empty no header counts: while `require_authentication` is on,
  those replies are rejected as `authentication_not_configured` and the agent
  is told an administrator has to finish the setup.

This fails closed on purpose. A provider that does not add an
`Authentication-Results` header of its own passes on the headers that came
with the message, so the first one can be one the sender wrote, saying
`dmarc=pass`.

| Parser | Source |
|---|---|
| `SESInboundParser` | The receipt verdicts (`receipt.spfVerdict`, `dkimVerdict`, `dmarcVerdict`). The SPF domain is the envelope sender (`mail.source`); a DKIM domain is known only when the message has exactly one `DKIM-Signature`, so in practice SES replies pass on DMARC. |
| `PostmarkInboundParser` | The first `Authentication-Results` in the payload's `Headers` list. |
| `MailgunInboundParser` | The first `Authentication-Results` in `message-headers`. |

A host parser fills `InboundMessage.Authentication` with
`email.ParseAuthenticationResults`, `email.SenderAuthenticationFromHeaders`
or `email.SenderAuthenticationFromSES`.

### Setting up sender checks

- **SES:** configure the verifying relay described above. A notification with no SPF, DKIM or DMARC verdict
  at all is rejected as `authentication_not_configured`.
- **Postmark and Mailgun:** they may not add an `Authentication-Results`
  header that can be trusted. Either put a receiving mail server of your own
  in front that writes `Authentication-Results` and list its authserv-id
  under Trusted Mail Servers, or keep `require_authentication` on and take
  agent replies through SES. Turning `require_authentication` off leaves the
  signed address and the `From` check as the only protection.

## Quoted history

An agent's emailed reply is always cut at the quoted message. A requester's
is cut when `strip_quoted_requester_replies` is on; new tickets are never
cut, so a forwarded message keeps its history.

The cut is made at the first of:

1. the marker line (any line between `##-` and `-##`);
2. `-----Original Message-----`;
3. `On <date>, <name> wrote:`, also wrapped over two or three lines or quoted with `>`;
4. Outlook's `From:` line followed within four lines by `Sent:` or `Date:`, with the `____` rule above it.

Items 2 to 4 are also recognised in German, French, Spanish, Dutch and
Italian. HTML-only replies are cut at Gmail's `gmail_quote`, Apple Mail's
`blockquote type="cite"`, Outlook's `divRplyFwdMsg` / `appendonsend` or
border-top header block, or text matching the lines above; markup above the
cut is kept. If nothing is left above the cut, a requester's reply is kept
whole and an agent's is rejected (`empty_body`).

## Reopening

What an emailed reply does to a resolved or closed ticket, set separately for
requester and agent replies: `always` reopens both, `resolved_only` reopens a
resolved ticket and leaves a closed one closed, `never` leaves the status
alone. The defaults, `always` for requesters and `never` for agents, keep
requester replies working as before.

## Package pieces

In `services/email`: `BuildAgentReplyTo`, `VerifyAgentReplyTo`,
`IsAgentReplyTo` (address and MAC), `SenderAuthentication` and
`EvaluateSenderAuthentication`, `StripQuotedText` / `StripQuotedHTML`,
`ReplySettings` (setting key, config field and default for every option),
and `InboundEmailService.processAgentReply` (the checks above).

## SES mail stored in S3

Keep SNS signature and topic validation on the relay before it adds the inbound secret.
For an SES receipt rule that stores raw MIME in S3, send its notifications to the
configured SNS topic. Restrict who can publish to that topic. Grant the reader
`s3:GetObject` only on the mail prefix. Use a dedicated bucket with no unrelated
files. The reader expects raw MIME and cannot decrypt SES client-side encryption.

Set `ESCALATED_SES_S3_BUCKET` to that exact bucket and `ESCALATED_SES_S3_REGION`
to its region. Use `ESCALATED_SES_S3_KEY`, `ESCALATED_SES_S3_SECRET` and optionally
`ESCALATED_SES_S3_SESSION_TOKEN`, or the standard `AWS_ACCESS_KEY_ID`,
`AWS_SECRET_ACCESS_KEY` and `AWS_SESSION_TOKEN`. Keep credentials outside source control.

Inline content takes precedence. With no bucket or a different bucket, the
adapter makes no S3 request and retains its previous behavior. For the configured
bucket, a failed, incomplete, empty or oversized read (over 40 MiB) returns HTTP
500 so SNS can retry before a ticket is created.
