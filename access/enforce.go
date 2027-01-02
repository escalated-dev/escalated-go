package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/escalated-dev/escalated-go/internal/mountpath"
	"github.com/escalated-dev/escalated-go/models"
	"github.com/escalated-dev/escalated-go/renderer"
)

// StatusResolver turns a submitted status (a slug, a number or a custom
// status's slug) into its base status (models.Status*).
type StatusResolver func(ctx context.Context, value any) (status int, ok bool)

// Enforcer requires each admin, agent and staff API route's permission
// (RoutePermissions) from the signed-in user's roles while roles &
// permissions is on. Otherwise staff API routes can use the host resolver.
//
// It runs under the route prefix after the API token middleware, so an API
// token request is checked as the token's owner. The admin and agent gates
// still decide who reaches those areas at all; this adds the permission on
// top, so both must pass.
type Enforcer struct {
	// Prefix is Config.RoutePrefix.
	Prefix           string
	Features         Features
	Store            *Store
	UserID           func(*http.Request) models.UserID
	Status           StatusResolver
	StaffPermissions func(context.Context, models.UserID) ([]string, error)
	// Logf reports a failure to read permissions. Nil uses the log package.
	Logf func(format string, args ...any)
}

// Middleware is the enforcement as net/http middleware.
func (e *Enforcer) Middleware(next http.Handler) http.Handler {
	if e == nil || (!e.Features.RolesPermissions && e.StaffPermissions == nil) {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, routes := mountpath.Routes(r, e.Prefix)
		if !slices.ContainsFunc(routes, e.guards) {
			next.ServeHTTP(w, r)
			return
		}
		var uid models.UserID
		if e.UserID != nil {
			uid = e.UserID(r)
		}
		if uid.Empty() {
			forbid(w, r, "Unauthorized.")
			return
		}
		required, ok, err := e.required(r, method, routes)
		if err != nil {
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}
		if !ok {
			forbid(w, r, "This route has no permission mapping.")
			return
		}
		if len(required) > 0 {
			resolve := e.StaffPermissions
			if e.Features.RolesPermissions {
				resolve = e.Store.PermissionsOf
			}
			granted, err := resolve(r.Context(), uid)
			if err != nil {
				e.logf("escalated: reading permissions of user %s: %v", uid, err)
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				return
			}
			have := map[string]bool{}
			for _, slug := range granted {
				have[slug] = true
			}
			for _, slug := range required {
				if !have[slug] {
					forbid(w, r, "You do not have the required permission: "+slug)
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// guards reports whether the enforcer decides about the route.
func (e *Enforcer) guards(route string) bool {
	return Governed(route) && (e.Features.RolesPermissions || strings.HasPrefix(normalize(route), "/api/"))
}

func (e *Enforcer) logf(format string, args ...any) {
	if e.Logf != nil {
		e.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// required is Mapped plus what the request body decides: a bulk action's own
// permission, ticket.close for a change to a resolved, closed or reopened
// status, and reply.create_internal for an internal reply.
func (e *Enforcer) required(r *http.Request, method string, routes []string) ([]string, bool, error) {
	var all []string
	for _, route := range routes {
		if !e.guards(route) {
			continue
		}
		required, ok, err := e.requiredFor(r, method, route)
		if !ok || err != nil {
			return nil, ok, err
		}
		all = append(all, required...)
	}
	return dedupe(all), true, nil
}

func (e *Enforcer) requiredFor(r *http.Request, method, path string) ([]string, bool, error) {
	required, ok := Mapped(method, path)
	if !ok {
		return nil, false, nil
	}
	route := normalize(path)
	bulk := compile(staff + "/tickets/bulk").MatchString(route)
	replies := method == http.MethodPost && compile("/{admin,agent,api}/tickets/*/{replies,reply}").MatchString(route)
	if !bulk && !replies && !contains(required, "ticket.edit") {
		return required, true, nil
	}
	in, err := peekInput(r)
	if err != nil {
		return nil, false, err
	}
	switch {
	case bulk:
		seen := map[string]bool{}
		for _, action := range in.values("action") {
			action = strings.TrimSpace(action)
			if seen[action] {
				continue
			}
			seen[action] = true
			required = append(required, BulkActions[action]...)
			if action == "status" {
				required = append(required, e.closing(r.Context(), in, "value")...)
			}
		}
	case replies:
		required = replyPermissions(in, route)
	default:
		required = append(required, e.closing(r.Context(), in, "status")...)
	}
	return dedupe(required), true, nil
}

// replyPermissions is reply.create_internal when any value asks for an internal
// reply, and reply.create unless the route's handler makes it one.
func replyPermissions(in *input, route string) []string {
	var asked, mixed bool
	for _, name := range []string{"is_internal", "is_internal_note"} {
		var yes, no bool
		for _, v := range in.values(name) {
			if truthy(v) {
				yes = true
			} else {
				no = true
			}
		}
		asked, mixed = asked || yes, mixed || yes && no
	}
	var internal bool
	switch api, reply := strings.HasPrefix(route, "/api/"), strings.HasSuffix(route, "/reply"); {
	case api && reply:
		var body map[string]any
		_ = json.Unmarshal(in.json, &body)
		internal, _ = body["is_internal_note"].(bool)
	case api:
		var body struct {
			IsInternal bool `json:"is_internal"`
		}
		_ = json.Unmarshal(in.json, &body)
		internal = body.IsInternal
	case reply:
		// Always public; an internal one goes to /note.
	default:
		internal = truthy(in.page("is_internal")) || truthy(in.page("is_internal_note"))
	}
	var required []string
	if !internal || mixed {
		required = append(required, "reply.create")
	}
	if internal || asked {
		required = append(required, "reply.create_internal")
	}
	return required
}

// maxStatusValues is how many different values of one field closing looks up.
const maxStatusValues = 10

// closing is ticket.close when any value of the field is a status that needs it,
// or when there are more values than a real request has.
func (e *Enforcer) closing(ctx context.Context, in *input, key string) []string {
	seen := map[string]bool{}
	for _, value := range in.values(key) {
		value = strings.TrimSpace(value)
		if seen[value] {
			continue
		}
		if len(seen) == maxStatusValues {
			return []string{"ticket.close"}
		}
		seen[value] = true
		if e.Status != nil {
			if status, ok := e.Status(ctx, value); ok && ClosingStatuses[status] {
				return []string{"ticket.close"}
			}
			continue
		}
		n, err := strconv.Atoi(value)
		if value == "resolved" || value == "closed" || value == "reopened" || err == nil && ClosingStatuses[n] {
			return []string{"ticket.close"}
		}
	}
	return nil
}

// input is what the handlers may read from a request. Some decode JSON whatever
// the content type, some read a form when the content type says so.
type input struct {
	json   json.RawMessage // the first JSON value, when it is an object
	fields []field         // of the JSON object, repeated names included
	form   url.Values
	isForm bool
}

type field struct {
	name  string
	value any
}

// values are all values given for the field, in the JSON and in the form. As
// encoding/json does for structs, it ignores letter case.
func (in *input) values(name string) []string {
	var out []string
	match := func(k string) bool { return strings.EqualFold(strings.TrimSuffix(k, "[]"), name) }
	for _, f := range in.fields {
		if match(f.name) {
			out = append(out, texts(f.value)...)
		}
	}
	for k, vs := range in.form {
		if match(k) {
			out = append(out, vs...)
		}
	}
	return out
}

// page is the field as the pages' handlers read it (handlers.readInput).
func (in *input) page(name string) string {
	if in.isForm {
		return in.form.Get(name)
	}
	value := ""
	for _, f := range in.fields {
		if f.name == name {
			value = ""
			if v := texts(f.value); len(v) > 0 {
				value = v[0]
			}
		}
	}
	return value
}

// texts are the values as text; a list has one for each item.
func texts(v any) []string {
	switch val := v.(type) {
	case nil:
		return []string{""}
	case string:
		return []string{val}
	case bool:
		return []string{strconv.FormatBool(val)}
	case json.Number:
		if f, err := val.Float64(); err == nil {
			return []string{strconv.FormatFloat(f, 'f', -1, 64)}
		}
		return []string{val.String()}
	case []any:
		var out []string
		for _, item := range val {
			out = append(out, texts(item)...)
		}
		return out
	}
	return nil
}

// peekInput reads the request's fields and puts the body back for the handler.
// It fails only for a body that no handler of the route could read.
func peekInput(r *http.Request) (*input, error) {
	in := &input{form: url.Values{}}
	// The host may have parsed the form already.
	add := func(values url.Values) {
		for k, vs := range values {
			in.form[k] = append(in.form[k], vs...)
		}
	}
	add(r.PostForm)
	if r.MultipartForm != nil {
		add(r.MultipartForm.Value)
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	in.isForm = ct == "application/x-www-form-urlencoded" || ct == "multipart/form-data"
	if r.Body == nil || r.Body == http.NoBody {
		return in, nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	_ = r.Body.Close()
	r.Body = io.NopCloser(bytes.NewReader(raw))

	jsonErr := in.readJSON(raw)
	var formErr error
	switch ct {
	case "application/x-www-form-urlencoded":
		var values url.Values
		values, formErr = url.ParseQuery(string(raw))
		add(values)
	case "multipart/form-data":
		if r.MultipartForm != nil {
			break
		}
		clone := r.Clone(r.Context())
		clone.Body = io.NopCloser(bytes.NewReader(raw))
		if formErr = clone.ParseMultipartForm(32 << 20); clone.MultipartForm != nil {
			add(clone.MultipartForm.Value)
			_ = clone.MultipartForm.RemoveAll()
		}
	}
	if in.isForm && in.json == nil {
		return in, formErr
	}
	if in.json == nil {
		return in, jsonErr
	}
	return in, nil
}

// readJSON reads the first JSON value, as a json.Decoder does: what follows it
// does not count.
func (in *input) readJSON(raw []byte) error {
	var first json.RawMessage
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&first); err != nil {
		if errors.Is(err, io.EOF) {
			return nil // no body
		}
		return err
	}
	if string(first) == "null" {
		return nil
	}
	if first[0] != '{' {
		return errors.New("the body is not a JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(first))
	dec.UseNumber()
	if _, err := dec.Token(); err != nil {
		return err
	}
	for dec.More() {
		name, err := dec.Token()
		if err != nil {
			return err
		}
		f := field{}
		f.name, _ = name.(string)
		if err := dec.Decode(&f.value); err != nil {
			return err
		}
		in.fields = append(in.fields, f)
	}
	in.json = first
	return nil
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

func contains(list []string, slug string) bool {
	for _, s := range list {
		if s == slug {
			return true
		}
	}
	return false
}

func dedupe(list []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, s := range list {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// forbid answers 403: {message} for a JSON client, plain text otherwise.
func forbid(w http.ResponseWriter, r *http.Request, message string) {
	if r.Header.Get("X-Inertia") == "" && strings.Contains(r.Header.Get("Accept"), "json") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
		return
	}
	http.Error(w, message, http.StatusForbidden)
}

// Sharer shares escalated.features and escalated.permissions with every
// page: with roles & permissions on, the signed-in user's slugs; with it
// off, ["*"] for staff (the gates decide everything) and [] for anyone else.
type Sharer struct {
	Features Features
	Store    *Store
	IsStaff  func(*http.Request) bool
	UserID   func(*http.Request) models.UserID
	// TwoFactorRequired is escalated.two_factor_required: whether the
	// signed-in staff user must still enrol. Nil is false.
	TwoFactorRequired func(*http.Request) bool
}

// Middleware adds the shared props, computed only when a page renders.
func (s *Sharer) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := renderer.WithShared(r.Context(), "escalated", func() any {
			return map[string]any{
				"features":            s.Features.Shared(),
				"permissions":         s.permissions(r),
				"two_factor_required": s.TwoFactorRequired != nil && s.TwoFactorRequired(r),
			}
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// Permissions is what the shared `permissions` prop holds for the request.
func (s *Sharer) permissions(r *http.Request) []string {
	if !s.Features.RolesPermissions {
		if s.IsStaff != nil && s.IsStaff(r) {
			return []string{"*"}
		}
		return []string{}
	}
	if s.UserID == nil || s.Store == nil {
		return []string{}
	}
	slugs, err := s.Store.PermissionsOf(r.Context(), s.UserID(r))
	if err != nil {
		return []string{}
	}
	return slugs
}

// Allows reports whether the request's user holds the permission: always
// while roles & permissions is off, else from their roles.
func (s *Sharer) Allows(r *http.Request, slug string) bool {
	if !s.Features.RolesPermissions {
		return true
	}
	return contains(s.permissions(r), slug)
}
