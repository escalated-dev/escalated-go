// Package mountpath records where a request reached the package: the address
// under Config.RoutePrefix as the router routed it, and the path the host
// mounted that prefix under. Inside a chi sub-router, behind
// http.StripPrefix, or after a middleware that tidies the address, neither
// can be read from the request's URL alone.
package mountpath

import (
	"context"
	"net/http"
	"net/url"
	"path"
	"strings"
)

type key struct{}

// Info is what the routers record for a request.
type Info struct {
	// Base is the path the host mounted the package under, escaped ("" at
	// the root, "/app" for /app/escalated/...).
	Base string
	// Path is the address below Base, decoded; a slash inside one segment
	// stays "%2F". Escaped is the same address as the router read it.
	Path, Escaped string
	// Address is the path the browser asked for, escaped.
	Address string
	// Method is the method the router routed.
	Method string
	// routes are Path and, where the router compares undecoded text,
	// Escaped, both below the prefix.
	routes []string
}

// Chi records a request routed by a chi router at prefix: routed is the
// router's own path below it, which chi compares as written.
func Chi(r *http.Request, prefix, routed, method string) *http.Request {
	if r.URL.RawPath == "" {
		// chi compared the decoded path.
		return with(r, prefix, (&url.URL{Path: routed}).EscapedPath(), method, false)
	}
	return with(r, prefix, routed, method, true)
}

// Stdlib records a request routed by a ServeMux at prefix. The mux compares
// decoded segments.
func Stdlib(r *http.Request, prefix string) *http.Request {
	rest := r.URL.EscapedPath()
	for n := strings.Count(strings.TrimRight(prefix, "/"), "/"); n > 0 && rest != ""; n-- {
		if i := strings.IndexByte(rest[1:], '/'); i >= 0 {
			rest = rest[i+1:]
		} else {
			rest = ""
		}
	}
	return with(r, prefix, rest, r.Method, false)
}

func with(r *http.Request, prefix, rest, method string, literal bool) *http.Request {
	prefix = strings.TrimRight(prefix, "/")
	decoded := decode(rest)
	if method == "" {
		method = r.Method
	}
	in := &Info{Path: prefix + decoded, Escaped: prefix + rest, Method: method, routes: []string{decoded}}
	if literal && rest != decoded {
		in.routes = append(in.routes, rest)
	}
	if outer := from(r.Context()); outer != nil {
		// An embedded admin request, handed on at its standalone address.
		in.Base, in.Address = outer.Base, outer.Address
	} else {
		removed := removed(r)
		in.Address = "/" + strings.TrimLeft(removed+r.URL.EscapedPath(), "/")
		if base := head(clean(r.URL.Path), clean(prefix+unescape(rest))); removed+base != "" {
			in.Base = (&url.URL{Path: unescape(removed) + base}).EscapedPath()
		}
	}
	return r.WithContext(context.WithValue(r.Context(), key{}, in))
}

// decode unescapes each segment, keeping a slash inside one as "%2F".
func decode(p string) string {
	if !strings.Contains(p, "%") {
		return p
	}
	segments := strings.Split(p, "/")
	for i, s := range segments {
		segments[i] = strings.ReplaceAll(unescape(s), "/", "%2F")
	}
	return strings.Join(segments, "/")
}

func unescape(s string) string {
	if out, err := url.PathUnescape(s); err == nil {
		return out
	}
	return s
}

func clean(p string) string { return path.Clean("/" + p) }

// head is what address has in front of inner.
func head(address, inner string) string {
	if before, ok := strings.CutSuffix(address, inner); ok {
		return before
	}
	// A middleware took a trailing part off, such as ".json".
	if i := strings.LastIndex(address, inner); i > 0 {
		return address[:i]
	}
	return ""
}

// removed is what http.StripPrefix took off the address, escaped.
func removed(r *http.Request) string {
	asked, err := url.ParseRequestURI(r.RequestURI)
	if err != nil {
		return ""
	}
	before, ok := strings.CutSuffix(clean(asked.Path), clean(r.URL.Path))
	if !ok || before == "" {
		return ""
	}
	return (&url.URL{Path: before}).EscapedPath()
}

func from(ctx context.Context) *Info {
	in, _ := ctx.Value(key{}).(*Info)
	return in
}

// Base is the path the host mounted the package under, to put in front of a
// link under the route prefix. Empty at the root and outside a request.
func Base(ctx context.Context) string {
	if in := from(ctx); in != nil {
		return in.Base
	}
	return ""
}

// Path is the request's address from the route prefix on.
func Path(r *http.Request) string {
	if in := from(r.Context()); in != nil {
		return in.Path
	}
	return r.URL.Path
}

// EscapedPath is Path as the router read it, still escaped.
func EscapedPath(r *http.Request) string {
	if in := from(r.Context()); in != nil {
		return in.Escaped
	}
	return r.URL.EscapedPath()
}

// Address is the path the browser asked for.
func Address(r *http.Request) string {
	if in := from(r.Context()); in != nil {
		return in.Address
	}
	return r.URL.EscapedPath()
}

// RequestURI is Address with the query.
func RequestURI(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return Address(r)
	}
	return Address(r) + "?" + r.URL.RawQuery
}

// Routes are the readings of the request's route below prefix, and the
// method it was routed as. Every reading has to be allowed. Without a
// record (a host using a middleware outside the routers) it is every place
// in the address where the prefix occurs; none when it does not.
func Routes(r *http.Request, prefix string) (string, []string) {
	if in := from(r.Context()); in != nil {
		return in.Method, in.routes
	}
	prefix = strings.TrimRight(prefix, "/")
	address := clean(r.URL.Path)
	if strings.HasSuffix(r.URL.Path, "/") && address != "/" {
		address += "/"
	}
	if prefix == "" {
		return r.Method, []string{address}
	}
	var routes []string
	for at := 0; ; {
		i := strings.Index(address[at:], prefix)
		if i < 0 {
			return r.Method, routes
		}
		at += i + len(prefix)
		if rest := address[at:]; rest == "" || rest[0] == '/' {
			routes = append(routes, rest)
		}
	}
}
