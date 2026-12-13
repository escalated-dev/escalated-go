package ai

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // a cache key, not a security boundary
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// DefaultTimeout is how long a provider gets to answer.
const DefaultTimeout = 60 * time.Second

// connectTimeout bounds opening the connection to the provider.
const connectTimeout = 10 * time.Second

// maxResponseBytes caps how much of a provider answer is read.
const maxResponseBytes = 8 << 20

// anthropicVersion is the Messages API version the anthropic driver sends.
const anthropicVersion = "2023-06-01"

// AnthropicBaseURL is used when an anthropic connection has no base URL.
const AnthropicBaseURL = "https://api.anthropic.com"

// noTemperatureFor is how long a model that refused temperature is
// remembered, so later requests skip the parameter instead of failing first.
const noTemperatureFor = 24 * time.Hour

const tokenLimitMessage = `The model used up the output token limit before answering. Raise "Max output tokens" in AI assist settings.`

// ProviderError is a provider failure, with a message an agent or admin
// can read. The API key never appears in it.
type ProviderError struct {
	Message string
	Status  int
}

func (e *ProviderError) Error() string { return e.Message }

// Result is what a provider returned for one completion.
type Result struct {
	Text         string
	InputTokens  *int
	OutputTokens *int
	Model        string
}

// Client sends prompts to provider connections over HTTP. Redirects are
// not followed, so a key is only ever sent to the URL an admin entered.
type Client struct {
	// HTTP is the client to use; nil builds one with Timeout, a 10 second
	// connect timeout and no redirects.
	HTTP *http.Client
	// Timeout is how long a provider gets to answer; DefaultTimeout when zero.
	Timeout time.Duration
	// AppName and AppURL are sent to OpenRouter, which attributes requests
	// to the app that sends them.
	AppName string
	AppURL  string
	// Now is the clock; time.Now when nil.
	Now func() time.Time

	once          sync.Once
	client        *http.Client
	noTemperature sync.Map // cache key -> time.Time until
}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) http() *http.Client {
	c.once.Do(func() {
		if c.HTTP != nil {
			c.client = c.HTTP
			return
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = (&net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}).DialContext
		transport.TLSHandshakeTimeout = connectTimeout
		c.client = &http.Client{
			Timeout:   c.timeout(),
			Transport: transport,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	})
	return c.client
}

type response struct {
	status int
	body   []byte
}

func (r *response) ok() bool { return r.status >= 200 && r.status < 300 }

func (r *response) json() any {
	var v any
	if err := json.Unmarshal(r.body, &v); err != nil {
		return nil
	}
	return v
}

func (c *Client) send(ctx context.Context, conn *Connection, method, target string, body any, headers map[string]string) (*response, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return nil, &ProviderError{Message: clean(conn, "Could not connect to the provider: "+err.Error())}
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := c.http().Do(req)
	if err != nil {
		if isTimeout(err) {
			return nil, &ProviderError{Message: c.timeoutMessage()}
		}
		return nil, &ProviderError{Message: clean(conn, "Could not connect to the provider: "+err.Error())}
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		if isTimeout(err) {
			return nil, &ProviderError{Message: c.timeoutMessage()}
		}
		return nil, &ProviderError{Message: clean(conn, "Could not connect to the provider: "+err.Error())}
	}
	if len(raw) > maxResponseBytes {
		return nil, &ProviderError{Message: "The provider response exceeded the size limit."}
	}
	return &response{status: res.StatusCode, body: raw}, nil
}

func (c *Client) timeoutMessage() string {
	return fmt.Sprintf("The provider did not answer within %d seconds.", max(1, int(c.timeout()/time.Second)))
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// failure is the provider's own error text, or a plain description of the
// status.
func failure(conn *Connection, res *response) *ProviderError {
	data := res.json()
	if list, ok := data.([]any); ok && len(list) > 0 {
		if first, ok := list[0].(map[string]any); ok {
			data = first
		}
	}
	if obj, ok := data.(map[string]any); ok {
		for _, path := range []string{"error.message", "error", "message", "detail", "detail.0.msg"} {
			if text, ok := dig(obj, path).(string); ok && strings.TrimSpace(text) != "" {
				return &ProviderError{Status: res.status, Message: clean(conn, "The provider answered "+strconv.Itoa(res.status)+": "+strings.TrimSpace(text))}
			}
		}
	}
	var message string
	switch res.status {
	case 401, 403:
		message = "The provider refused the API key (" + strconv.Itoa(res.status) + ")."
	case 404:
		message = "The provider answered 404. Check the base URL and the model name."
	case 429:
		message = "The provider is rate limiting this key (429). Try again shortly."
	default:
		message = "The provider answered " + strconv.Itoa(res.status) + "."
	}
	return &ProviderError{Status: res.status, Message: message}
}

var whitespace = regexp.MustCompile(`\s+`)

// clean shortens provider text and makes sure the key is never echoed back.
func clean(conn *Connection, message string) string {
	if conn != nil && conn.APIKey != "" {
		message = strings.ReplaceAll(message, conn.APIKey, "[api key]")
	}
	message = whitespace.ReplaceAllString(message, " ")
	if utf8.RuneCountInString(message) > 300 {
		message = strings.TrimRight(string([]rune(message)[:300]), " ") + "..."
	}
	return message
}

// dig reads a dotted path ("choices.0.message") from decoded JSON.
func dig(v any, path string) any {
	for _, part := range strings.Split(path, ".") {
		switch node := v.(type) {
		case map[string]any:
			v = node[part]
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			v = node[i]
		default:
			return nil
		}
	}
	return v
}

func intAt(v any, path string) *int {
	if f, ok := dig(v, path).(float64); ok {
		n := int(f)
		return &n
	}
	return nil
}

func stringAt(v any, path string) string {
	s, _ := dig(v, path).(string)
	return s
}

func temperatureKey(conn *Connection) string {
	sum := sha1.Sum([]byte(conn.Driver + "|" + conn.BaseURL + "|" + conn.Model)) //nolint:gosec // cache key
	return hex.EncodeToString(sum[:])
}

func (c *Client) temperatureUnsupported(conn *Connection) bool {
	until, ok := c.noTemperature.Load(temperatureKey(conn))
	return ok && c.now().Before(until.(time.Time))
}

func (c *Client) rememberTemperatureUnsupported(conn *Connection) {
	c.noTemperature.Store(temperatureKey(conn), c.now().Add(noTemperatureFor))
}

// refusesTemperature: some models (reasoning models, the newest Claude
// models) refuse a temperature.
func refusesTemperature(res *response) bool {
	return res.status == 400 && strings.Contains(strings.ToLower(string(res.body)), "temperature")
}

func modelIDs(data any) []string {
	list, _ := data.([]any)
	seen := map[string]bool{}
	out := []string{}
	for _, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id, ok := obj["id"].(string)
		if !ok || id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	sort.SliceStable(out, func(i, j int) bool { return naturalLess(strings.ToLower(out[i]), strings.ToLower(out[j])) })
	return out
}

// naturalLess compares strings with runs of digits compared as numbers
// ("gpt-4" before "gpt-10").
func naturalLess(a, b string) bool {
	for a != "" && b != "" {
		da, db := digitPrefix(a), digitPrefix(b)
		if da != "" && db != "" {
			na, nb := strings.TrimLeft(da, "0"), strings.TrimLeft(db, "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			a, b = a[len(da):], b[len(db):]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func digitPrefix(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// Complete sends one prompt (a system prompt and one user message, no
// tools) to the connection.
func (c *Client) Complete(ctx context.Context, conn *Connection, system, user string, maxTokens int, temperature float64) (*Result, error) {
	if conn.KeyUnreadable {
		return nil, &ProviderError{Message: "The saved API key cannot be read with this install's secret. Enter the key again."}
	}
	if conn.Driver == DriverAnthropic {
		return c.anthropicComplete(ctx, conn, system, user, maxTokens, temperature)
	}
	return c.openAIComplete(ctx, conn, system, user, maxTokens, temperature)
}

// Models lists the model IDs the provider offers, sorted.
func (c *Client) Models(ctx context.Context, conn *Connection) ([]string, error) {
	if conn.KeyUnreadable {
		return nil, &ProviderError{Message: "The saved API key cannot be read with this install's secret. Enter the key again."}
	}
	if conn.Driver == DriverAnthropic {
		res, err := c.send(ctx, conn, http.MethodGet, anthropicURL(conn, "models")+"?limit=1000", nil, anthropicHeaders(conn))
		if err != nil {
			return nil, err
		}
		if !res.ok() {
			return nil, failure(conn, res)
		}
		return modelIDs(dig(res.json(), "data")), nil
	}
	res, err := c.send(ctx, conn, http.MethodGet, openAIURL(conn, "models"), nil, c.openAIHeaders(conn))
	if err != nil {
		return nil, err
	}
	if !res.ok() {
		return nil, failure(conn, res)
	}
	data := res.json()
	list := dig(data, "data")
	if list == nil {
		list = dig(data, "models")
	}
	return modelIDs(list), nil
}

// --- openai_compatible: the Chat Completions wire format at any base URL
// (OpenAI, OpenRouter, Gemini's OpenAI endpoint, Mistral, Groq, DeepSeek,
// xAI, Azure OpenAI, and local servers such as Ollama that need no key).

func openAIURL(conn *Connection, path string) string {
	return strings.TrimRight(conn.BaseURL, "/") + "/" + path
}

func (c *Client) openAIHeaders(conn *Connection) map[string]string {
	headers := map[string]string{}
	host := hostOf(conn.BaseURL)
	if conn.APIKey != "" {
		headers["Authorization"] = "Bearer " + conn.APIKey
		// Azure OpenAI authenticates with api-key instead.
		if strings.Contains(host, ".openai.azure.com") {
			headers["api-key"] = conn.APIKey
		}
	}
	if host == "openrouter.ai" {
		if c.AppURL != "" {
			headers["HTTP-Referer"] = c.AppURL
		}
		name := c.AppName
		if name == "" {
			name = "Escalated"
		}
		headers["X-Title"] = name
	}
	return headers
}

func (c *Client) openAIComplete(ctx context.Context, conn *Connection, system, user string, maxTokens int, temperature float64) (*Result, error) {
	target := openAIURL(conn, "chat/completions")
	tokensParameter := "max_tokens"
	if hostOf(conn.BaseURL) == "api.openai.com" {
		tokensParameter = "max_completion_tokens"
	}
	withTemperature := !c.temperatureUnsupported(conn)
	swappedTokens := false
	var res *response

	// At most one retry for each parameter a model may refuse.
	for attempt := 0; attempt < 3; attempt++ {
		body := map[string]any{
			"model": conn.Model,
			"messages": []map[string]string{
				{"role": "system", "content": system},
				{"role": "user", "content": user},
			},
			tokensParameter: maxTokens,
		}
		if withTemperature {
			body["temperature"] = temperature
		}
		var err error
		res, err = c.send(ctx, conn, http.MethodPost, target, body, c.openAIHeaders(conn))
		if err != nil {
			return nil, err
		}
		if res.ok() {
			return openAIResult(conn, res.json())
		}
		if withTemperature && refusesTemperature(res) {
			withTemperature = false
			c.rememberTemperatureUnsupported(conn)
			continue
		}
		if !swappedTokens && res.status == 400 && strings.Contains(string(res.body), "max_completion_tokens") {
			if tokensParameter == "max_tokens" {
				tokensParameter = "max_completion_tokens"
			} else {
				tokensParameter = "max_tokens"
			}
			swappedTokens = true
			continue
		}
		return nil, failure(conn, res)
	}
	return nil, failure(conn, res)
}

func openAIResult(conn *Connection, data any) (*Result, error) {
	message := dig(data, "choices.0.message")
	var text string
	switch content := dig(message, "content").(type) {
	case string:
		text = content
	case []any:
		var b strings.Builder
		for _, part := range content {
			switch p := part.(type) {
			case string:
				b.WriteString(p)
			case map[string]any:
				if t, ok := p["text"].(string); ok {
					b.WriteString(t)
				}
			}
		}
		text = b.String()
	}
	text = strings.TrimSpace(text)
	if text == "" {
		refusal, _ := dig(message, "refusal").(string)
		switch {
		case refusal != "":
			return nil, &ProviderError{Message: clean(conn, "The model declined: "+refusal)}
		case stringAt(data, "choices.0.finish_reason") == "length":
			return nil, &ProviderError{Message: tokenLimitMessage}
		default:
			return nil, &ProviderError{Message: "The provider returned an empty answer."}
		}
	}
	return &Result{
		Text:         text,
		InputTokens:  intAt(data, "usage.prompt_tokens"),
		OutputTokens: intAt(data, "usage.completion_tokens"),
		Model:        stringAt(data, "model"),
	}, nil
}

// --- anthropic: the native Messages API. A base URL with or without the
// trailing /v1 both work.

func anthropicURL(conn *Connection, path string) string {
	base := conn.BaseURL
	if base == "" {
		base = AnthropicBaseURL
	}
	base = strings.TrimRight(base, "/")
	if !strings.HasSuffix(base, "/v1") {
		base += "/v1"
	}
	return base + "/" + path
}

func anthropicHeaders(conn *Connection) map[string]string {
	headers := map[string]string{"anthropic-version": anthropicVersion}
	if conn.APIKey != "" {
		headers["x-api-key"] = conn.APIKey
	}
	return headers
}

func (c *Client) anthropicComplete(ctx context.Context, conn *Connection, system, user string, maxTokens int, temperature float64) (*Result, error) {
	target := anthropicURL(conn, "messages")
	withTemperature := !c.temperatureUnsupported(conn)
	var res *response
	for attempt := 0; attempt < 2; attempt++ {
		body := map[string]any{
			"model":      conn.Model,
			"max_tokens": maxTokens,
			"system":     system,
			"messages":   []map[string]string{{"role": "user", "content": user}},
		}
		if withTemperature {
			body["temperature"] = temperature
		}
		var err error
		res, err = c.send(ctx, conn, http.MethodPost, target, body, anthropicHeaders(conn))
		if err != nil {
			return nil, err
		}
		if res.ok() {
			return anthropicResult(res.json())
		}
		if withTemperature && refusesTemperature(res) {
			withTemperature = false
			c.rememberTemperatureUnsupported(conn)
			continue
		}
		return nil, failure(conn, res)
	}
	return nil, failure(conn, res)
}

func anthropicResult(data any) (*Result, error) {
	var b strings.Builder
	blocks, _ := dig(data, "content").([]any)
	// Thinking blocks and any other non-text blocks are skipped.
	for _, block := range blocks {
		obj, ok := block.(map[string]any)
		if !ok || obj["type"] != "text" {
			continue
		}
		if t, ok := obj["text"].(string); ok {
			b.WriteString(t)
		}
	}
	text := strings.TrimSpace(b.String())
	if text == "" {
		switch stringAt(data, "stop_reason") {
		case "refusal":
			return nil, &ProviderError{Message: "The model declined to answer this request."}
		case "max_tokens":
			return nil, &ProviderError{Message: tokenLimitMessage}
		default:
			return nil, &ProviderError{Message: "The provider returned an empty answer."}
		}
	}
	return &Result{
		Text:         text,
		InputTokens:  intAt(data, "usage.input_tokens"),
		OutputTokens: intAt(data, "usage.output_tokens"),
		Model:        stringAt(data, "model"),
	}, nil
}
