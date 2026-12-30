# The shared pages

With `UIEnabled` (the default), the routes under `/agent`, `/admin` and
`/tickets` render the Vue pages of `@escalated-dev/escalated` through Inertia.
Each page gets the props escalated-laravel's controller passes it, with the same
key names and shapes, so the shared frontend works here as it does on Laravel:

- Lists are Laravel's paginator: `tickets.data`, `current_page`, `last_page`,
  `per_page` (15 by default, `?per_page=` up to 100), `total`, `links`, `from`,
  `to`, `path` and the page URLs. `?page=` picks the page.
- Status and priority are slugs (`"open"`, `"urgent"`), not the integers the
  JSON API uses. List filters accept either.
- Relations are nested objects: `requester {name, email}`, `assignee {id, name,
  email}`, `department {id, name}`, `tags [{id, name, color}]`.
- A ticket page path takes the ticket's reference, which is what the pages put
  in their links, or its id.

Props are built field by field, so nothing a model holds for internal use
(guest tokens, storage paths) reaches a page.

## Names and emails

Escalated owns no users table. Set `Config.UserName` to show people by name, and
`Config.UserEmail` (also used by the notification emails) to show their address:

```go
cfg.UserName = func(ctx context.Context, id models.UserID) string {
    u, err := users.Find(ctx, string(id))
    if err != nil {
        return ""
    }
    return u.Name
}
```

Without them, staff show as "Support", a signed-in requester as "Unknown", and
no email is shown. Guests are named from their ticket. A customer never sees a
staff member's email or id, only a display name.

## Writes from the pages

The pages post with Inertia (`X-Inertia: true`), as JSON or a form, to the
routes escalated-laravel names. A page visit is answered the Inertia way: a
`303` back to the page it came from (the `Referer`, same host only), or the
page again with an `errors` prop when validation fails. A client without
`X-Inertia` keeps getting JSON (`422 {message, errors}` on validation errors).
Status and priority are taken as slugs or integers. File uploads are refused
with an `attachments` error: this package stores no uploads yet.

| Laravel route name | Route |
|---|---|
| `escalated.agent.tickets.update` | `PUT /agent/tickets/{ticket}` (subject, description, ticket_type) |
| `escalated.agent.tickets.reply` / `.note` | `POST /agent/tickets/{ticket}/reply`, `/note` |
| `escalated.agent.tickets.assign` | `POST /agent/tickets/{ticket}/assign` |
| `escalated.agent.tickets.status` / `.priority` | `POST /agent/tickets/{ticket}/status`, `/priority` |
| `escalated.agent.tickets.tags` | `POST /agent/tickets/{ticket}/tags` (`tag_ids` is the whole set) |
| `escalated.agent.tickets.department` | `POST /agent/tickets/{ticket}/department` |
| `escalated.agent.tickets.macro` | `POST /agent/tickets/{ticket}/macro` |
| `escalated.agent.tickets.follow` | `POST /agent/tickets/{ticket}/follow` (toggles) |
| `escalated.agent.tickets.pin` | `POST /agent/tickets/{ticket}/replies/{reply}/pin` (internal notes) |
| `escalated.agent.tickets.custom-action` | `POST /agent/tickets/{ticket}/actions/{action}` |
| `escalated.admin.chat.end` | `POST /agent/chat/{session}/end` (`{session}` is the chat session id, the page's `chat_session_id`; agents only; 422 once ended) |
| `escalated.admin.chat.transfer` | `POST /agent/chat/{session}/transfer` (`{session}` is the chat session id, the page's `chat_session_id`; body `{"agent_id"}` or `{"department_id"}`; agents only; 422 once ended). Not `/agent/chat/sessions/{id}/transfer`, whose `{id}` is the chat ticket's id |
| `escalated.customer.tickets.store` | `POST /tickets` (303 to the new ticket) |
| `escalated.customer.tickets.reply` | `POST /tickets/{ticket}/reply` |
| `escalated.customer.tickets.close` / `.reopen` | `POST /tickets/{ticket}/close`, `/reopen` |
| `escalated.customer.tickets.rate` | `POST /tickets/{ticket}/rate` |

The admin ticket screen has the same writes under `/admin/tickets/{ticket}`
(`escalated.admin.tickets.*`), plus `split` (`reply_id`, optional `subject`;
a page visit goes to the new ticket) and `merge` (`target_reference`). Bulk
actions are at `POST /agent/tickets/bulk` and `POST /admin/tickets/bulk`
(`ticket_ids`, `action` = status, priority, assign, tags, department or
delete, and `value`); only admins may delete. The ticket panels (subjects,
links, side conversations) are mounted under both.

The admin pages list agents for their assignee controls from
`Config.SkillAgentDirectory`; without it the list is empty.

`{ticket}` is the reference or the id.

## Route names

The pages build their links and form targets with Ziggy's `route(name,
params)`. Every Escalated page carries the route list as a `ziggy` prop in the
shape ziggy-js reads (`{url, port, defaults, routes, location}`, each route
`{uri, methods}` with the URI under your `RoutePrefix`, no leading slash and
`{param}` placeholders), so you no longer map the names by hand. To install a
`route()` that reads it, add one line to the root template you pass to
`renderer.NewInertiaRenderer`, after the page's data script:

```html
<script>{{ .escalatedRouteHelper }}</script>
```

With your own `Renderer`, print `renderer.RouteHelperScript` there instead,
and build each page's props with `renderer.SharedProps(r, props)`: it adds
the props Escalated shares with every page (`ziggy`, the `escalated` object
and anything added with `renderer.WithShared`), merged as
`InertiaRenderer` merges them, so your renderer (a host framework's own
Inertia adapter, say) need not render through `InertiaRenderer` to get them.
The helper does nothing when `window.route` is already a function (ziggy-js,
or your own), reads `window.Ziggy.routes` first when you set it, and answers
`#` (with a console warning) for a name it does not know.

Your mapping wins over the built-in one:

- `Config.RouteOverrides` replaces or adds a name (a URI such as `"login"` or
  `"/sign-in"`, and its methods, GET when empty); an override with an empty
  URI removes the name. `Escalated.RouteList()` is the resulting list.
- A `ziggy` prop you share yourself with `renderer.WithShared`, in middleware
  that runs before the mount, wins name by name; the built-in names you leave
  out are kept.
- A `window.route` function or `window.Ziggy` of your own wins in the browser.

`login` is not in the list: Escalated has no sign-in screen. Map it to yours
with `RouteOverrides`. The names the pages call that this package does not
serve yet (plugin upload, presence) are listed in
`router/route_list_test.go`; `route()` answers `#` for them. The names are
kept in `testdata/frontend-route-names.txt`, taken from the frontend.

## Pages rendered

| Page | Route |
|------|-------|
| `Agent/Dashboard` | `GET /agent/` |
| `Agent/TicketIndex` | `GET /agent/tickets` |
| `Agent/TicketShow` | `GET /agent/tickets/{reference}` |
| `Agent/ConnectAiAssistant` | `GET /agent/ai-assistants` (404 while MCP is off, docs/mcp.md) |
| `Customer/Index` | `GET /tickets` |
| `Customer/Create` | `GET /tickets/create` |
| `Customer/Show` | `GET /tickets/{reference}` |
| `Admin/SlaPolicies/Index` | `GET /admin/sla-policies` |
| `Admin/Tickets/Index` | `GET /admin/tickets` |
| `Admin/Tickets/Show` | `GET /admin/tickets/{reference}` |
| `Admin/SlaPolicies/Form` | `GET /admin/sla-policies/create`, `/{id}/edit` |
| `Admin/EscalationRules/Index`, `Form` | `GET /admin/escalation-rules`, `/create`, `/{id}/edit` |
| `Admin/KnowledgeBase/Articles/Index`, `Form` | `GET /admin/kb-articles`, `/create`, `/{id}/edit` |
| `Admin/KnowledgeBase/Categories/Index` | `GET /admin/kb-categories` |
| `Customer/KnowledgeBase/Index`, `Article` | `GET /kb`, `/kb/{slug}` (and `POST /kb/{slug}/feedback`) |
| `Guest/Create`, `Guest/Show` | `GET /guest/create`, `/guest/{token}` (and `POST /guest`, `/guest/{token}/reply`, `/rate`) |
| `Admin/Workflows/Index`, `Form`, `Logs` | `GET /admin/workflows`, `/create`, `/{id}`, `/logs` |
| `Admin/Reports` and `Reports/Dashboard`, `AgentMetrics`, `SlaReport`, `CsatReport`, `SlaTrends`, `ResponseTimes`, `ResolutionTimes`, `AgentRanking`, `Cohorts`, `Comparison` | `GET /admin/reports`, `/reports/dashboard`, `/agents`, `/sla`, `/csat`, `/sla-trends`, `/response-times` (`/frt`), `/resolution-times` (`/resolution`), `/agent-ranking`, `/cohorts`, `/comparison` (`?days=`) |
| `Reports/AgentDetail` | `GET /admin/reports/agent/{id}/detail` (`?days=`; the agent against the period before) |
| `Admin/Departments/Index`, `Form` | `GET /admin/departments`, `/create`, `/{id}/edit` |
| `Admin/Tags/Index` | `GET /admin/tags` |
| `Admin/Automations/Index`, `Form` | `GET /admin/automations`, `/create`, `/{id}/edit` |
| `Admin/Capacity/Index` | `GET /admin/capacity` |
| `Admin/Settings` | `GET /admin/settings` (and `POST`): `knowledge_base_enabled`, `knowledge_base_public` and `widget_allowed_origins` only, listed in `supported_settings`; the page hides its other controls, which Config sets here |
| `Admin/Settings/PublicTickets` | `GET /admin/settings/public-tickets` |
| `Admin/Settings/AiAssist` | `GET /admin/settings/ai` (see [AI assist](ai-assist.md)) |
| `Admin/Settings/CsatSettings` | `GET /admin/settings/csat` (and `POST`) |
| `Admin/Settings/DataRetention` | `GET /admin/settings/data-retention` (and `POST`) |
| `Admin/Settings/DatabaseConnection` | `GET /admin/settings/database` (and `POST`, `POST /database/test`) |
| `Admin/Settings/EmailSettings` | `GET /admin/settings/email` (and `POST`) |
| `Admin/Settings/Mcp` | `GET /admin/settings/mcp` (and `POST`) |
| `Admin/Users/Index` | `GET /admin/users` (needs `Config.UserDirectory`) |
| `Admin/Macros/Index` | `GET /admin/macros` |
| `Admin/CannedResponses/Index` | `GET /admin/canned-responses` |
| `Admin/CustomFields/Index`, `Form` | `GET /admin/custom-fields`, `/create`, `/{id}/edit` |
| `Admin/Statuses/Index`, `Form` | `GET /admin/statuses`, `/create`, `/{id}/edit` |
| `Admin/CustomObjects/Index`, `Form`, `Records` | `GET /admin/custom-objects`, `/create`, `/{id}/edit`, `/{id}/records` |
| `Admin/ApiTokens/Index` | `GET /admin/api-tokens` (see [API tokens](api-tokens.md)) |
| `Admin/Webhooks/Index`, `Form`, `DeliveryLog` | `GET /admin/webhooks`, `/create`, `/{id}/edit`, `/{id}/deliveries` |
| `Admin/Roles/Index`, `Form` | `GET /admin/roles`, `/create`, `/{id}/edit`, only while roles & permissions is on (see [access control](access-control.md)) |
| `Admin/Settings/SsoSettings` | `GET /admin/settings/sso`, only while SSO is on (see [access control](access-control.md)) |
| `Admin/Settings/TwoFactor`, `Auth/TwoFactorChallenge` | `GET /admin/settings/two-factor`, `GET /two-factor/challenge`, only while two-factor is on (see [access control](access-control.md)) |

The admin config lists (escalation rules, macros, canned responses, webhooks
and the delivery log) answer the same URL two ways: the page for a page visit
(`X-Inertia`) or a browser asking for HTML, and the JSON they always returned
for anyone else. Their writes (`store`, `update` as `PUT` or `PATCH`,
`destroy`, delivery `retry`) answer a page visit with a 303 to the list (or
back, for a retry), or the page again with an `errors` prop; API clients get
the answers they always had.

A webhook's signing secret is never sent back: the pages and the JSON list
carry `has_secret` instead. On update a blank or missing `secret` keeps the
stored one, a non-blank one replaces it and `clear_secret: true` removes it.

The knowledge base admin pages are at Laravel's resource paths
(`/admin/kb-articles`, `/admin/kb-categories`); the older `/admin/kb/...` JSON
routes stay. Their forms send ids as `""` when unset, which is read as none.
The reader pages follow the `knowledge_base_enabled` (404 when off) and
`knowledge_base_public` (403 for a visitor when off) settings, and
`knowledge_base_feedback_enabled` switches the helpfulness vote.

The guest pages run on the verified guest flow (`docs/guest-access.md`): the
form asks `/api/guest/verification` for an email code and posts it with the
ticket; the ticket page opens by the expiring grant the ticket is created
with (a legacy token while those are accepted), and the grant is the guest's
proof for replies and the rating. Guest pages carry no file list: guests have
no attachment access here.

The workflow pages follow the workflow admin contract
(escalated-developer-context `domain-model/workflow-admin-contract.md`): the
form lists the events this package fires, the actions its runner carries out
and the operators it evaluates; the builder saves with `POST` / `PUT`
(`name`, `trigger_event` and at least one action required for a page visit),
and the list toggles (`POST /{id}/toggle`) and reorders
(`POST /reorder` with `workflow_ids`). `Admin/Workflows/Builder` is not
rendered on its own, as in Laravel: the form hosts the builder.

The report pages read the tickets and ratings in the period (`?days=`,
30 by default). `/admin/reports`, `/reports/agent-ranking`, `/reports/sla`
and `/reports/csat` render the page for a page visit and keep their JSON for
API clients. Agents are named through `Config.UserName`. A ticket here has one
`sla_breached` flag, so the first-response / resolution split is read off its
due dates; tickets keep no channel, so the channel groupings have one
"unknown" group.

The Settings sub-pages keep their values in the settings store, under
Laravel's keys. CSAT settings and email addresses (`email_addresses`,
`default_reply_address`) are stored only, as in Laravel: survey sending and
outbound mail do not read them yet. Public tickets saves the guest policy keys
the widget reads, over `POST` (what the page sends) or `PUT`. The data retention
periods are applied by `Escalated.PurgeExpired` (or `StartRetentionPurger`,
daily); every period defaults to `never`. Tickets have no soft delete here, so a
closed ticket past its period is deleted with its replies, attachment rows and
the other rows pointing at it, without Laravel's 30-day grace period. Attachment
files are deleted with their rows when `Config.AttachmentFiles` is set (or
`Config.ImportAttachmentStorage` has a `Delete` method, as
`email.LocalFileStorage` does), unless another attachment uses the same file.
`Delete` is called once for a path, when the last attachment with it is gone, so
a storage must not keep its own count per upload. Its `Put` must return a new path
for every upload, also of the same file. A file that cannot be deleted keeps its row for the next run. Without either, the
files are left alone. The database page is read-only:
Escalated's connection is the `Config.DB` the host passes, so it lists that one
connection (`default`), `pinnedByConfig` is true and a switch is refused.
Saves have no `success` flash: flash messages are the host's session, so a
save is a 303 back to the page like the other admin forms.

Macros created in the shared editor use its action names (`status`,
`priority`, `assign`, `tags`, `department`, `reply`, `note`), which now run
alongside this package's own (`change_status`, `add_note`, ...). Tags and
departments are taken by id or by name.

The others this package renders are the departments, tags, skills, users, audit
log and newsletter screens. `notYetRendered` in `page_name_parity_test.go` lists
every shipped page not rendered yet.

## Error page

An Inertia visit (`X-Inertia`) to a page under the prefix that ends in 403,
404, 419, 429, 500 or 503 gets the shared `Escalated/Error` page with the
props Rails and Laravel send: `status` and a generic `message` (the handler's
own error text never reaches it). A panic in such a request is a 500 and is
logged with its stack. Full page loads, the JSON API, webhooks, the widget,
single sign-on, newsletter tracking, redirects, responses that are already
Inertia pages and the host's own routes are left alone, and so is a full page
load's panic (it reaches the host's recoverer). Mounted only with
`UIEnabled`; see `middleware.InertiaErrorPage`.

While developing, set `Config.Debug` (default `false`): a 500 on an Inertia
visit then skips the page. The handler's own 500 response goes out as written
and a panic is re-raised for the host's recoverer, the way escalated-laravel
leaves a 500 to the framework's debug page under `APP_DEBUG`. The other
statuses still get the page. Leave it off in production: a handler's 500 text
can name tables and queries.

## Not supported yet

- The queue's `following` and `tag_ids` filters, and the customer list's `tag`,
  `has_attachments`, `created_after` and `created_before` filters, are echoed
  back but not applied: the store has no such filters.
- Tickets keep no channel column, so a ticket shows `channel: "chat"` only
  while it is a live chat (or, on the ticket screen, when it has a chat
  session).
- Departments have no agent membership here, so `agents_count` is null.
- SLA policies have no business-hours mode: `business_hours_only` is always
  `false`.
- Shared props (`auth.user`, and `escalated.*` other than `escalated.plugins`,
  `escalated.features` and `escalated.permissions`) come from the host's
  Inertia setup.
- Presence (`escalated.*.tickets.presence`) and typing indicators are not
  served yet.
- Snooze: `POST {agent,admin}/tickets/{reference}/snooze` (`snoozed_until`, a
  future date) and `.../unsnooze` (`escalated.*.tickets.snooze` /
  `unsnooze`, permission `ticket.edit`). A snoozed ticket's status is
  `snoozed` until it wakes (`SnoozeService.StartSnoozeWaker`) or is
  unsnoozed, then it goes back to the status it had. Only an open ticket (or
  a snoozed one, to move the time) can be snoozed.
- `Agent/TicketShow` sends `agents` (`[{id, name}]`, from
  `Config.SkillAgentDirectory`, less the agents who cannot see the ticket
  under department or account visibility, which needs
  `Config.TicketAccessUserResolver`) and `ticket.requester_tickets` (the
  requester's five newest other tickets the agent may see).
