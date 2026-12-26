package s3test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"
)

// headerSigned signs a request in the Signature Version 2 Authorization header form.
func headerSigned(t *testing.T, s *Server, method, path, contentType, body, secret string, at time.Time) *http.Request {
	t.Helper()
	req, e := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	if e != nil {
		t.Fatal(e)
	}
	date := at.UTC().Format(http.TimeFormat)
	req.Header.Set("Date", date)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("x-amz-meta-origin", "test")
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(method + "\n\n" + contentType + "\n" + date + "\nx-amz-meta-origin:test\n" + path))
	req.Header.Set("Authorization", "AWS "+s.AccessKey+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return req
}

func status(t *testing.T, req *http.Request) int {
	t.Helper()
	res, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestHeaderFormSignature(t *testing.T) {
	s := New(t)
	now := time.Now()
	if got := status(t, headerSigned(t, s, "PUT", "/ora/a/b.txt", "text/plain", "hello", s.SecretKey, now)); got != 200 {
		t.Fatalf("signed put = %d", got)
	}
	if b, ok := s.Object("a/b.txt"); !ok || string(b) != "hello" {
		t.Fatalf("object = %q %v", b, ok)
	}
	for name, req := range map[string]*http.Request{
		"wrong secret": headerSigned(t, s, "GET", "/ora/a/b.txt", "", "", "wrong", now),
		"stale date":   headerSigned(t, s, "GET", "/ora/a/b.txt", "", "", s.SecretKey, now.Add(-time.Hour)),
	} {
		if got := status(t, req); got != 403 {
			t.Errorf("%s = %d, want 403", name, got)
		}
	}
	// Presigned deletes are refused, like the gateway does.
	del, _ := http.NewRequest("DELETE", s.URL+"/ora/a/b.txt?AWSAccessKeyId="+s.AccessKey+"&Expires=9999999999&Signature=x", nil)
	if got := status(t, del); got != 403 {
		t.Errorf("presigned delete = %d, want 403", got)
	}
	v4, _ := http.NewRequest("GET", s.URL+"/ora/a/b.txt", nil)
	v4.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=x")
	if got := status(t, v4); got != 403 {
		t.Errorf("SigV4 = %d, want 403", got)
	}
}
