// Package s3test is an in-memory, path-style, versioned, private S3 bucket for tests. Like the
// storage gateway desktop releases use, it accepts only AWS Signature Version 2, verified against
// its own keys with the expiry enforced: the presigned query form for GET and PUT only, and the
// Authorization header form for everything, including DELETE and listing versions
// (GET /<bucket>/?versions&prefix=). Anonymous requests and SigV4 are refused.
package s3test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/xml"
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
	Bucket, AccessKey, SecretKey string

	mu          sync.Mutex
	versions    map[string][]version // oldest first
	nextVersion int
	denyWrites  bool
	requests    map[string]int
}

// version is one stored version of a key; a delete marker has no body.
type version struct {
	id     string
	body   []byte
	marker bool
}

// New starts a fake bucket closed with the test.
func New(t testing.TB) *Server {
	s := &Server{Bucket: "ora", AccessKey: "AKIDTEST0001", SecretKey: "secret-key-for-tests", versions: map[string][]version{}, requests: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// DenyWrites makes every signed PUT and DELETE fail with AccessDenied.
func (s *Server) DenyWrites(deny bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denyWrites = deny
}

// Requests counts the requests made with method.
func (s *Server) Requests(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[method]
}

// Put stores an object directly, as if uploaded.
func (s *Server) Put(key string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(key, version{body: body})
}

func (s *Server) add(key string, v version) string {
	s.nextVersion++
	// Version ids are opaque; these carry characters that must be percent-encoded in a query.
	v.id = "v" + strconv.Itoa(s.nextVersion) + "+/=&x"
	s.versions[key] = append(s.versions[key], v)
	return v.id
}

// Object returns the current version of an object.
func (s *Server) Object(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current(key)
}

func (s *Server) current(key string) ([]byte, bool) {
	vs := s.versions[key]
	if len(vs) == 0 || vs[len(vs)-1].marker {
		return nil, false
	}
	return vs[len(vs)-1].body, true
}

// Keys lists every key that still holds a version or a delete marker: a key deleted without its
// version id stays listed, as a versioned bucket keeps it.
func (s *Server) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.versions))
	for k := range s.versions {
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
	deny := s.denyWrites
	s.mu.Unlock()
	key, ok := strings.CutPrefix(r.URL.Path, "/"+s.Bucket+"/")
	listing := ok && key == "" && r.Method == http.MethodGet && r.URL.Query().Has("versions")
	if !ok || (key == "" && !listing) {
		fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if code := s.verify(r); code != "" {
		fail(w, http.StatusForbidden, code)
		return
	}
	// The gateway refuses presigned deletes and listings.
	if r.Header.Get("Authorization") == "" && (r.Method == http.MethodDelete || listing) {
		fail(w, http.StatusForbidden, "SignatureDoesNotMatch")
		return
	}
	if listing {
		s.list(w, r.URL.Query().Get("prefix"))
		return
	}
	if deny && r.Method != http.MethodGet {
		fail(w, http.StatusForbidden, "AccessDenied")
		return
	}
	versionID := r.URL.Query().Get("versionId")
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodGet:
		b, found := s.current(key)
		if !found {
			fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}
		_, _ = w.Write(b)
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("x-amz-version-id", s.add(key, version{body: b}))
	case http.MethodDelete:
		if versionID == "" {
			// A versioned bucket keeps the data and adds a delete marker.
			s.add(key, version{marker: true})
		} else {
			var kept []version
			for _, v := range s.versions[key] {
				if v.id != versionID {
					kept = append(kept, v)
				}
			}
			if len(kept) == 0 {
				delete(s.versions, key)
			} else {
				s.versions[key] = kept
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
	}
}

// list answers ListObjectVersions for prefix, one page, newest version first per key.
func (s *Server) list(w http.ResponseWriter, prefix string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	b.WriteString("<ListVersionsResult><IsTruncated>false</IsTruncated>")
	keys := make([]string, 0, len(s.versions))
	for k := range s.versions {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		vs := s.versions[k]
		for i := len(vs) - 1; i >= 0; i-- {
			tag := "Version"
			if vs[i].marker {
				tag = "DeleteMarker"
			}
			fmt.Fprintf(&b, "<%s><Key>%s</Key><VersionId>%s</VersionId><IsLatest>%t</IsLatest></%s>", tag, xmlText(k), xmlText(vs[i].id), i == len(vs)-1, tag)
		}
	}
	b.WriteString("</ListVersionsResult>")
	_, _ = io.WriteString(w, b.String())
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// subresources are the query parameters Signature Version 2 includes in the canonical resource.
var subresources = map[string]bool{"versionId": true, "versions": true, "acl": true, "uploads": true, "uploadId": true, "partNumber": true}

// verify recomputes the request's Signature Version 2 and reports the S3 error code of a
// mismatch, or "" when the request is valid.
func (s *Server) verify(r *http.Request) string {
	q := r.URL.Query()
	var accessKey, signature, date string
	switch auth := r.Header.Get("Authorization"); {
	case auth != "":
		cred, ok := strings.CutPrefix(auth, "AWS ")
		if !ok {
			return "InvalidArgument" // SigV4 and other schemes
		}
		accessKey, signature, _ = strings.Cut(cred, ":")
		sent := r.Header.Get("x-amz-date")
		if sent == "" {
			// Without x-amz-date the Date header is signed; with it, the Date line is empty.
			sent, date = r.Header.Get("Date"), r.Header.Get("Date")
		}
		at, e := http.ParseTime(sent)
		if e != nil || time.Since(at).Abs() > 15*time.Minute {
			return "RequestTimeTooSkewed"
		}
	case q.Has("AWSAccessKeyId"):
		accessKey, signature, date = q.Get("AWSAccessKeyId"), q.Get("Signature"), q.Get("Expires")
		expires, e := strconv.ParseInt(date, 10, 64)
		if e != nil || time.Now().Unix() > expires {
			return "AccessDenied"
		}
	default:
		return "AccessDenied"
	}
	if accessKey != s.AccessKey {
		return "InvalidAccessKeyId"
	}
	var amz []string
	for name, values := range r.Header {
		if lower := strings.ToLower(name); strings.HasPrefix(lower, "x-amz-") {
			amz = append(amz, lower+":"+strings.Join(values, ","))
		}
	}
	sort.Strings(amz)
	resource := r.URL.EscapedPath()
	var subs []string
	for name, values := range q {
		if subresources[name] {
			if values[0] == "" {
				subs = append(subs, name)
			} else {
				subs = append(subs, name+"="+values[0])
			}
		}
	}
	sort.Strings(subs)
	if len(subs) > 0 {
		resource += "?" + strings.Join(subs, "&")
	}
	md5, contentType := r.Header.Get("Content-MD5"), r.Header.Get("Content-Type")
	if r.Header.Get("Authorization") == "" {
		// Like the gateway, presigned links are checked with Content-MD5 and Content-Type empty,
		// whatever the request carries.
		md5, contentType = "", ""
	}
	toSign := r.Method + "\n" + md5 + "\n" + contentType + "\n" + date + "\n"
	for _, h := range amz {
		toSign += h + "\n"
	}
	toSign += resource
	mac := hmac.New(sha1.New, []byte(s.SecretKey))
	mac.Write([]byte(toSign))
	if !hmac.Equal([]byte(base64.StdEncoding.EncodeToString(mac.Sum(nil))), []byte(signature)) {
		return "SignatureDoesNotMatch"
	}
	return ""
}
