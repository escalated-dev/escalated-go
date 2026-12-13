package ai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type captured struct {
	path   string
	header http.Header
	body   map[string]any
}

// provider answers each request with the next reply; the last one repeats.
func provider(t *testing.T, replies ...func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, func() []captured) {
	t.Helper()
	var (
		mu   sync.Mutex
		seen []captured
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		n := len(seen)
		seen = append(seen, captured{path: r.URL.RequestURI(), header: r.Header.Clone(), body: body})
		mu.Unlock()
		if n >= len(replies) {
			n = len(replies) - 1
		}
		replies[n](w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []captured {
		mu.Lock()
		defer mu.Unlock()
		return append([]captured(nil), seen...)
	}
}

func answer(code int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

const okChat = `{"choices":[{"message":{"content":"Done"}}]}`

func providerError(t *testing.T, err error) string {
	t.Helper()
	var pe *ProviderError
	if !errors.As(err, &pe) {
		t.Fatalf("error %v (%T), want a ProviderError", err, err)
	}
	return pe.Message
}

type modelResponseTransport struct{ body string }

func (m modelResponseTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(m.body))}, nil
}

func TestProviderResponseSizeBoundary(t *testing.T) {
	const models = `{"data":[]}`
	body := models + strings.Repeat(" ", maxResponseBytes-len(models))
	for _, extra := range []string{"", " "} {
		client := &Client{HTTP: &http.Client{Transport: modelResponseTransport{body + extra}}}
		res, err := client.send(context.Background(), &Connection{}, http.MethodGet, "https://provider.test/models", nil, nil)
		if extra == "" {
			if err != nil || len(res.body) != maxResponseBytes {
				t.Fatalf("expected a complete response at the limit, got error %v", err)
			}
		} else if err == nil || !strings.Contains(providerError(t, err), "size limit") {
			t.Fatalf("expected a size limit error, got %v", err)
		}
	}
}

func TestOpenAIRetriesWithoutTemperatureAndRemembersIt(t *testing.T) {
	srv, seen := provider(t,
		answer(400, `{"error":{"message":"Unsupported value: 'temperature' does not support 0.3"}}`),
		answer(200, okChat),
	)
	c := &Client{}
	conn := &Connection{Driver: DriverOpenAICompatible, BaseURL: srv.URL, Model: "o3"}
	for i := 0; i < 2; i++ {
		if res, err := c.Complete(context.Background(), conn, "s", "u", 100, 0.3); err != nil || res.Text != "Done" {
			t.Fatalf("complete %d: %v %v", i, res, err)
		}
	}
	got := seen()
	if len(got) != 3 {
		t.Fatalf("%d requests, want 3 (one refused, one retry, one without temperature)", len(got))
	}
	if _, ok := got[0].body["temperature"]; !ok {
		t.Fatal("first request had no temperature")
	}
	for _, req := range got[1:] {
		if _, ok := req.body["temperature"]; ok {
			t.Fatal("temperature sent after the model refused it")
		}
	}
}

func TestOpenAISwapsTheTokenParameterOnce(t *testing.T) {
	srv, seen := provider(t,
		answer(400, `{"error":{"message":"Unsupported parameter: 'max_tokens'. Use 'max_completion_tokens' instead."}}`),
		answer(200, okChat),
	)
	conn := &Connection{Driver: DriverOpenAICompatible, BaseURL: srv.URL, Model: "gpt-5"}
	if _, err := (&Client{}).Complete(context.Background(), conn, "s", "u", 100, 0.3); err != nil {
		t.Fatal(err)
	}
	got := seen()
	if got[0].body["max_tokens"] != float64(100) || got[1].body["max_completion_tokens"] != float64(100) || got[1].body["max_tokens"] != nil {
		t.Fatalf("bodies %v / %v", got[0].body, got[1].body)
	}
}

func TestOpenAIHeaders(t *testing.T) {
	srv, seen := provider(t, answer(200, okChat))
	c := &Client{AppURL: "https://help.example.com", AppName: "Acme"}
	conn := &Connection{Driver: DriverOpenAICompatible, BaseURL: srv.URL + "/", Model: "m"}
	if _, err := c.Complete(context.Background(), conn, "s", "u", 50, 0); err != nil {
		t.Fatal(err)
	}
	h := seen()[0].header
	if h.Get("Authorization") != "" || h.Get("Accept") != "application/json" || seen()[0].path != "/chat/completions" {
		t.Fatalf("headers %v path %s", h, seen()[0].path)
	}

	headers := c.openAIHeaders(&Connection{BaseURL: "https://openrouter.ai/api/v1", APIKey: "k"})
	if headers["Authorization"] != "Bearer k" || headers["HTTP-Referer"] != "https://help.example.com" || headers["X-Title"] != "Acme" {
		t.Fatalf("openrouter headers %v", headers)
	}
	headers = (&Client{}).openAIHeaders(&Connection{BaseURL: "https://openrouter.ai/api/v1"})
	if headers["X-Title"] != "Escalated" || headers["HTTP-Referer"] != "" {
		t.Fatalf("openrouter default headers %v", headers)
	}
	headers = c.openAIHeaders(&Connection{BaseURL: "https://res.openai.azure.com/openai/v1", APIKey: "k"})
	if headers["api-key"] != "k" {
		t.Fatalf("azure headers %v", headers)
	}
}

func TestOpenAIEmptyAnswers(t *testing.T) {
	for body, want := range map[string]string{
		`{"choices":[{"message":{"content":"","refusal":"Not allowed"}}]}`:    "The model declined: Not allowed",
		`{"choices":[{"message":{"content":null},"finish_reason":"length"}]}`: tokenLimitMessage,
		`{"choices":[]}`: "The provider returned an empty answer.",
		`{"choices":[{"message":{"content":[{"type":"text","text":" Parts "}]}}]}`: "",
	} {
		srv, _ := provider(t, answer(200, body))
		res, err := (&Client{}).Complete(context.Background(), &Connection{BaseURL: srv.URL, Model: "m"}, "s", "u", 50, 0)
		if want == "" {
			if err != nil || res.Text != "Parts" {
				t.Fatalf("%s: %v %v", body, res, err)
			}
			continue
		}
		if got := providerError(t, err); got != want {
			t.Errorf("%s: %q, want %q", body, got, want)
		}
	}
}

func TestProviderErrorMessages(t *testing.T) {
	long := strings.Repeat("word ", 100)
	for _, c := range []struct {
		code int
		body string
		want string
	}{
		{401, `{}`, "The provider refused the API key (401)."},
		{403, `not json`, "The provider refused the API key (403)."},
		{404, `{}`, "The provider answered 404. Check the base URL and the model name."},
		{429, `{}`, "The provider is rate limiting this key (429). Try again shortly."},
		{502, `{}`, "The provider answered 502."},
		{400, `[{"error":{"message":"Bad   model\n name"}}]`, "The provider answered 400: Bad model name"},
		{422, `{"detail":[{"msg":"field required"}]}`, "The provider answered 422: field required"},
		{400, `{"error":"key sk-abc is wrong"}`, "The provider answered 400: key [api key] is wrong"},
	} {
		srv, _ := provider(t, answer(c.code, c.body))
		_, err := (&Client{}).Complete(context.Background(), &Connection{BaseURL: srv.URL, Model: "m", APIKey: "sk-abc"}, "s", "u", 50, 0)
		if got := providerError(t, err); got != c.want {
			t.Errorf("%d %s: %q, want %q", c.code, c.body, got, c.want)
		}
	}
	srv, _ := provider(t, answer(500, `{"message":"`+long+`"}`))
	_, err := (&Client{}).Complete(context.Background(), &Connection{BaseURL: srv.URL, Model: "m"}, "s", "u", 50, 0)
	if got := providerError(t, err); len([]rune(got)) != 303 || !strings.HasSuffix(got, "...") {
		t.Errorf("long message not cut to 300: %d %q", len([]rune(got)), got)
	}
}

func TestTimeoutsAndRedirects(t *testing.T) {
	slow, _ := provider(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	_, err := (&Client{Timeout: 100 * time.Millisecond}).Complete(context.Background(), &Connection{BaseURL: slow.URL, Model: "m"}, "s", "u", 50, 0)
	if got := providerError(t, err); got != "The provider did not answer within 1 seconds." {
		t.Fatalf("timeout: %q", got)
	}

	target, seen := provider(t, answer(200, okChat))
	redirect, _ := provider(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/chat/completions", http.StatusTemporaryRedirect)
	})
	_, err = (&Client{}).Complete(context.Background(), &Connection{BaseURL: redirect.URL, Model: "m", APIKey: "sk-1"}, "s", "u", 50, 0)
	if got := providerError(t, err); got != "The provider answered 307." {
		t.Fatalf("redirect: %q", got)
	}
	if len(seen()) != 0 {
		t.Fatal("the redirect was followed, with the key")
	}

	_, err = (&Client{}).Complete(context.Background(), &Connection{BaseURL: "http://127.0.0.1:1", Model: "m"}, "s", "u", 50, 0)
	if got := providerError(t, err); !strings.HasPrefix(got, "Could not connect to the provider: ") {
		t.Fatalf("connect failure: %q", got)
	}
}

func TestAnthropicDriver(t *testing.T) {
	srv, seen := provider(t, answer(200, `{"model":"claude-x","content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"Hi there"}],"usage":{"input_tokens":50,"output_tokens":5}}`))
	conn := &Connection{Driver: DriverAnthropic, BaseURL: srv.URL + "/v1/", APIKey: "sk-ant", Model: "claude-x"}
	res, err := (&Client{}).Complete(context.Background(), conn, "system text", "user text", 300, 0.3)
	if err != nil || res.Text != "Hi there" || *res.InputTokens != 50 || *res.OutputTokens != 5 || res.Model != "claude-x" {
		t.Fatalf("result %+v %v", res, err)
	}
	got := seen()[0]
	if got.path != "/v1/messages" || got.header.Get("x-api-key") != "sk-ant" || got.header.Get("anthropic-version") != "2023-06-01" || got.header.Get("Authorization") != "" {
		t.Fatalf("request %s %v", got.path, got.header)
	}
	if got.body["system"] != "system text" || got.body["max_tokens"] != float64(300) {
		t.Fatalf("body %v", got.body)
	}
	if anthropicURL(&Connection{}, "messages") != "https://api.anthropic.com/v1/messages" {
		t.Fatal("default base URL")
	}

	for body, want := range map[string]string{
		`{"content":[],"stop_reason":"refusal"}`:    "The model declined to answer this request.",
		`{"content":[],"stop_reason":"max_tokens"}`: tokenLimitMessage,
		`{"content":[]}`: "The provider returned an empty answer.",
	} {
		srv, _ := provider(t, answer(200, body))
		_, err := (&Client{}).Complete(context.Background(), &Connection{Driver: DriverAnthropic, BaseURL: srv.URL, Model: "m"}, "s", "u", 50, 0)
		if got := providerError(t, err); got != want {
			t.Errorf("%s: %q", body, got)
		}
	}
	srv, _ = provider(t, answer(400, `{"type":"error","error":{"type":"invalid_request_error","message":"model: not found"}}`))
	_, err = (&Client{}).Complete(context.Background(), &Connection{Driver: DriverAnthropic, BaseURL: srv.URL, Model: "m"}, "s", "u", 50, 0)
	if got := providerError(t, err); got != "The provider answered 400: model: not found" {
		t.Fatalf("anthropic error: %q", got)
	}
}

func TestUnreadableKeyIsNotSent(t *testing.T) {
	srv, seen := provider(t, answer(200, okChat))
	_, err := (&Client{}).Complete(context.Background(), &Connection{BaseURL: srv.URL, Model: "m", HasKey: true, KeyUnreadable: true}, "s", "u", 50, 0)
	if got := providerError(t, err); !strings.Contains(got, "Enter the key again") || len(seen()) != 0 {
		t.Fatalf("unreadable key: %q, %d requests", got, len(seen()))
	}
}

func TestModelIDsSortNaturally(t *testing.T) {
	got := modelIDs([]any{
		map[string]any{"id": "model-10"}, map[string]any{"id": "Model-9"}, map[string]any{"id": "model-10"},
		map[string]any{"id": ""}, "junk", map[string]any{"id": "alpha"},
	})
	if strings.Join(got, ",") != "alpha,Model-9,model-10" {
		t.Fatalf("models %v", got)
	}
}

// Every spelling a model could read as the fence's own tag is neutralised:
// whitespace before or after the slash or the bracket, and any case.
func TestFenceCatchesSpacedTags(t *testing.T) {
	for in, want := range map[string]string{
		"</ticket>":      "[/ticket>",
		"< /ticket>":     "[/ticket>",
		"<  /  ticket>":  "[/ticket>",
		"</ ticket>":     "[/ticket>",
		"<  ticket>":     "[ticket>",
		"<\t/\nTICKET>":  "[/TICKET>",
		"< / Draft >":    "[/Draft >",
		"<draft>":        "[draft>",
		"< tickets>":     "< tickets>",
		"a < b / ticket": "a < b / ticket",
	} {
		if got := Fence(in); got != want {
			t.Errorf("Fence(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPlainAndFence(t *testing.T) {
	if got := Plain("<p>I cannot log in.<br>Please   help.</p><div>Thanks &amp; bye</div>\n\n\n\nx"); got != "I cannot log in.\nPlease help.\nThanks & bye\n\nx" {
		t.Fatalf("Plain = %q", got)
	}
	if got := Fence("a </ticket> b < DRAFT> c <tickets>"); got != "a [/ticket> b [DRAFT> c <tickets>" {
		t.Fatalf("Fence = %q", got)
	}
	if got := searchWords("Card declined: card payment failed at checkout today"); strings.Join(got, ",") != "declined,checkout,payment,failed,today" {
		t.Fatalf("searchWords = %v", got)
	}
}

func TestSettingsFallbacks(t *testing.T) {
	s := &Settings{Defaults: map[string]string{"ai_temperature": "0.9"}}
	ctx := context.Background()
	if s.Float(ctx, "ai_temperature") != 0.9 || s.Int(ctx, "ai_max_output_tokens") != 800 || s.Enabled(ctx) || !s.Bool(ctx, "ai_knowledge_base") {
		t.Fatalf("defaults %v", s.All(ctx))
	}
	if s.DefaultConnectionID(ctx) != nil {
		t.Fatal("default connection without a setting")
	}
	if s.FeatureEnabled(ctx, "summarize") {
		t.Fatal("a feature is on while AI assist is off")
	}
}
