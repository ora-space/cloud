// Package s3test is an in-memory, path-style S3 endpoint for tests. It accepts only requests
// presigned with SigV4 query parameters for its own keys, verifying the signature itself, and
// serves objects to anonymous GETs like a public-read bucket.
package s3test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Server is a fake bucket.
type Server struct {
	*httptest.Server
	Bucket, Region, AccessKey, SecretKey string

	mu          sync.Mutex
	objects     map[string][]byte
	denyWrites  bool
	privateRead bool
	requests    map[string]int
}

// DenyWrites makes every signed request fail with AccessDenied.
func (s *Server) DenyWrites(deny bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denyWrites = deny
}

// PrivateRead refuses anonymous reads, like a bucket without public read.
func (s *Server) PrivateRead(private bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.privateRead = private
}

// Requests counts the requests made with method.
func (s *Server) Requests(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[method]
}

// New starts a fake bucket closed with the test.
func New(t testing.TB) *Server {
	s := &Server{Bucket: "ora", Region: "us-east-1", AccessKey: "AKIDTEST0001", SecretKey: "secret-key-for-tests", objects: map[string][]byte{}, requests: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Object returns a stored object.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	return b, ok
}

// Keys lists the stored object keys.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func fail(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.requests[r.Method]++
	deny, private := s.denyWrites, s.privateRead
	s.mu.Unlock()
	key, ok := strings.CutPrefix(r.URL.Path, "/"+s.Bucket+"/")
	if !ok || key == "" {
		fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if r.URL.Query().Get("X-Amz-Signature") == "" {
		if r.Method != http.MethodGet || private {
			fail(w, http.StatusForbidden, "AccessDenied")
			return
		}
		s.mu.Lock()
		b, found := s.objects[key]
		s.mu.Unlock()
		if !found {
			fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		_, _ = w.Write(b)
		return
	}
	if code := s.verify(r); code != "" {
		fail(w, http.StatusForbidden, code)
		return
	}
	if deny {
		fail(w, http.StatusForbidden, "AccessDenied")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		s.objects[key] = b
	case http.MethodDelete:
		delete(s.objects, key)
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

// verify recomputes the presigned request's SigV4 signature and reports the S3 error code of a
// mismatch, or "" when the request is valid.
func (s *Server) verify(r *http.Request) string {
	q := r.URL.Query()
	date := q.Get("X-Amz-Date")
	scope := date[:min(8, len(date))] + "/" + s.Region + "/s3/aws4_request"
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-SignedHeaders") != "host" {
		return "AuthorizationQueryParametersError"
	}
	if q.Get("X-Amz-Credential") != s.AccessKey+"/"+scope {
		return "InvalidAccessKeyId"
	}
	signed, e := time.Parse("20060102T150405Z", date)
	expires, e2 := strconv.Atoi(q.Get("X-Amz-Expires"))
	if e != nil || e2 != nil || time.Now().After(signed.Add(time.Duration(expires)*time.Second)) {
		return "AccessDenied"
	}
	var params []string
	for k, vs := range q {
		if k == "X-Amz-Signature" {
			continue
		}
		for _, v := range vs {
			params = append(params, encode(k)+"="+encode(v))
		}
	}
	sort.Strings(params)
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), strings.Join(params, "&"), "host:" + r.Host, "", "host", "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + date + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := mac([]byte("AWS4"+s.SecretKey), date[:8])
	for _, part := range []string{s.Region, "s3", "aws4_request"} {
		k = mac(k, part)
	}
	if !hmac.Equal([]byte(hex.EncodeToString(mac(k, toSign))), []byte(q.Get("X-Amz-Signature"))) {
		return "SignatureDoesNotMatch"
	}
	return ""
}

func mac(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func encode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || strings.IndexByte("-_.~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
