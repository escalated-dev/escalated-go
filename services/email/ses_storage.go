package email

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// ErrSESStorage tells the relay to retry instead of recording a blank ticket.
var ErrSESStorage = errors.New("cannot read stored SES message")

const maxSESBytes = 40 << 20

var sesBucketName = regexp.MustCompile("^[a-z0-9][a-z0-9.-]*[a-z0-9]$")
var sesRegionName = regexp.MustCompile("^[a-z0-9-]+$")

func sesStoredMessage(action map[string]any) ([]byte, error) {
	bucket := os.Getenv("ESCALATED_SES_S3_BUCKET")
	if bucket == "" || stringAt(action, "bucketName") != bucket {
		return nil, nil
	}
	key := stringAt(action, "objectKey")
	region := os.Getenv("ESCALATED_SES_S3_REGION")
	if region == "" {
		region = os.Getenv("ESCALATED_SES_REGION")
	}
	if region == "" {
		region = "us-east-1"
	}
	if !sesBucketName.MatchString(bucket) || !sesRegionName.MatchString(region) || key == "" {
		return nil, ErrSESStorage
	}
	host := "s3." + region + ".amazonaws.com"
	if strings.Contains(bucket, ".") {
		key = bucket + "/" + key
	} else {
		host = bucket + "." + host
	}
	// QueryEscape escapes reserved characters, including literal plus and percent signs.
	path := "/" + strings.NewReplacer("+", "%20", "%2F", "/").Replace(url.QueryEscape(key))
	req, err := http.NewRequest(http.MethodGet, "https://"+host+path, nil)
	if err != nil {
		return nil, ErrSESStorage
	}
	if err = signSESRequest(req, region, time.Now().UTC()); err != nil {
		return nil, err
	}
	req.Header.Set("Accept-Encoding", "identity")
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, ErrSESStorage
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength > maxSESBytes {
		return nil, ErrSESStorage
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxSESBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxSESBytes || (res.ContentLength >= 0 && int64(len(data)) != res.ContentLength) {
		return nil, ErrSESStorage
	}
	return data, nil
}

func sesCredential(name, fallback string) string {
	if v := os.Getenv("ESCALATED_SES_S3_" + name); v != "" {
		return v
	}
	return os.Getenv(fallback)
}

func sesHMAC(key []byte, value string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(value))
	return h.Sum(nil)
}

func signSESRequest(req *http.Request, region string, now time.Time) error {
	id := sesCredential("KEY", "AWS_ACCESS_KEY_ID")
	secret := sesCredential("SECRET", "AWS_SECRET_ACCESS_KEY")
	if id == "" || secret == "" {
		return ErrSESStorage
	}
	timestamp := now.Format("20060102T150405Z")
	hash := fmt.Sprintf("%x", sha256.Sum256(nil))
	req.Header.Set("X-Amz-Content-Sha256", hash)
	req.Header.Set("X-Amz-Date", timestamp)
	names := "host;x-amz-content-sha256;x-amz-date"
	headers := "host:" + req.URL.Host + "\nx-amz-content-sha256:" + hash + "\nx-amz-date:" + timestamp + "\n"
	if token := sesCredential("SESSION_TOKEN", "AWS_SESSION_TOKEN"); token != "" {
		req.Header.Set("X-Amz-Security-Token", token)
		names += ";x-amz-security-token"
		headers += "x-amz-security-token:" + token + "\n"
	}
	canonical := strings.Join([]string{"GET", req.URL.EscapedPath(), "", headers, names, hash}, "\n")
	parts := []string{timestamp[:8], region, "s3", "aws4_request"}
	scope := strings.Join(parts, "/")
	signingKey := []byte("AWS4" + secret)
	for _, part := range parts {
		signingKey = sesHMAC(signingKey, part)
	}
	input := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", timestamp, scope, sha256.Sum256([]byte(canonical)))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s,SignedHeaders=%s,Signature=%x", id, scope, names, sesHMAC(signingKey, input)))
	return nil
}
