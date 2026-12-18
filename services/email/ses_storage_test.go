package email

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type sesTransport func(*http.Request) (*http.Response, error)

func (f sesTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSESStorage(t *testing.T) {
	const bucket = "mail.example.org"
	const raw = "Content-Type: text/plain\r\n\r\nHello"
	t.Setenv("ESCALATED_SES_S3_BUCKET", bucket)
	t.Setenv("ESCALATED_SES_S3_KEY", "testkey")
	t.Setenv("ESCALATED_SES_S3_SECRET", "testsecret")
	t.Setenv("ESCALATED_SES_S3_REGION", "us-east-1")
	t.Setenv("ESCALATED_SES_S3_SESSION_TOKEN", "temporary")
	prior := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = prior })
	calls, status, size := 0, 200, int64(len(raw))
	http.DefaultTransport = sesTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != "https://s3.us-east-1.amazonaws.com/mail.example.org/mail/a%20%2Bb" || !strings.Contains(r.Header.Get("Authorization"), "Credential=testkey/") || r.Header.Get("X-Amz-Security-Token") != "temporary" {
			t.Fatal("unexpected S3 request")
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://example.invalid/"}}, ContentLength: size, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})
	parse := func(name string) (InboundMessage, error) {
		action := map[string]string{"type": "S3", "bucketName": name, "objectKey": "mail/a +b"}
		b, _ := json.Marshal(map[string]any{"receipt": map[string]any{"action": action}})
		return (SESInboundParser{}).Parse(map[string]any{"Type": "Notification", "Message": string(b)})
	}
	if _, err := parse("other"); err != nil || calls != 0 {
		t.Fatal("read outside the configured bucket")
	}
	if msg, err := parse(bucket); err != nil || msg.BodyText != "Hello" || calls != 1 {
		t.Errorf("missing stored body, error=%v", err)
	}
	for _, code := range []int{206, 302, 403, 503} {
		status = code
		if _, err := parse(bucket); err == nil {
			t.Errorf("accepted HTTP %d", code)
		}
	}
	status = 200
	size++
	if _, err := parse(bucket); err == nil {
		t.Error("accepted incomplete content")
	}
	t.Setenv("ESCALATED_SES_S3_BUCKET", "")
	before := calls
	if _, err := parse(bucket); err != nil || calls != before {
		t.Error("unexpected read while disabled")
	}
}

func TestSESStorageSignature(t *testing.T) {
	t.Setenv("ESCALATED_SES_S3_KEY", "testkey")
	t.Setenv("ESCALATED_SES_S3_SECRET", "testsecret")
	t.Setenv("ESCALATED_SES_S3_SESSION_TOKEN", "temporary")
	r, _ := http.NewRequest("GET", "https://s3.us-east-1.amazonaws.com/mail.example.org/mail/a%20%2Bb", nil)
	err := signSESRequest(r, "us-east-1", time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC))
	// Fixed comparison against the AWS SDK.
	if err != nil || !strings.HasSuffix(r.Header.Get("Authorization"), "0b9bbbbc16892bd6d367398b2c4feb3cbe2fc5d78a95f9c491e944beaa8143d5") {
		t.Fatal("signature mismatch")
	}
}
