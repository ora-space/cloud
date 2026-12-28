package desktoprelease_test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease"
	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease/s3test"
)

// The query-string authentication example from the AWS Signature Version 2 documentation.
func TestPresignMatchesTheAWSExample(t *testing.T) {
	s := desktoprelease.Storage{
		Endpoint: "https://s3.amazonaws.com", Bucket: "johnsmith",
		AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	expires := time.Unix(1175139620, 0)
	p := s.Presign(http.MethodGet, "photos/puppy.jpg", time.Hour, expires.Add(-time.Hour))
	want := "https://s3.amazonaws.com/johnsmith/photos/puppy.jpg?AWSAccessKeyId=AKIAIOSFODNN7EXAMPLE&Expires=1175139620&Signature=NpgCjnDzrM%2BWFzoENXmpNDUsSn8%3D"
	if p.URL != want || !p.ExpiresAt.Equal(expires) || p.Method != http.MethodGet || len(p.Headers) != 0 {
		t.Fatalf("presigned = %+v", p)
	}
}

func TestPresignEscapesTheKey(t *testing.T) {
	s := desktoprelease.Storage{Endpoint: "https://s3.example.com", Bucket: "ora", AccessKey: "AK/1", SecretKey: "SK"}
	p := s.Presign(http.MethodPut, "desktop/a b.txt", time.Minute, time.Unix(0, 0))
	u, e := url.Parse(p.URL)
	if e != nil || u.EscapedPath() != "/ora/desktop/a%20b.txt" || u.Query().Get("AWSAccessKeyId") != "AK/1" || u.Query().Get("Expires") != "60" {
		t.Fatalf("url = %s", p.URL)
	}
}

func TestStorageNormalize(t *testing.T) {
	s := desktoprelease.Storage{Endpoint: " https://s3.example.com/ ", Bucket: "ora", Prefix: "/desktop/", AccessKey: "AK", SecretKey: "SK"}
	if e := s.Normalize(); e != nil || s.Endpoint != "https://s3.example.com" || s.Prefix != "desktop" {
		t.Fatalf("normalized = %+v %v", s, e)
	}
	empty := desktoprelease.Storage{Endpoint: "https://s3.example.com", Bucket: "ora", Prefix: " / ", AccessKey: "AK", SecretKey: "SK"}
	if e := empty.Normalize(); e != nil || empty.Prefix != "desktop" {
		t.Fatalf("empty prefix = %q %v", empty.Prefix, e)
	}
	for field, mutate := range map[string]func(*desktoprelease.Storage){
		"endpoint":  func(s *desktoprelease.Storage) { s.Endpoint = "s3.example.com" },
		"bucket":    func(s *desktoprelease.Storage) { s.Bucket = "Ora_Bucket" },
		"prefix":    func(s *desktoprelease.Storage) { s.Prefix = "a/../b c" },
		"accessKey": func(s *desktoprelease.Storage) { s.AccessKey = "" },
		"secretKey": func(s *desktoprelease.Storage) { s.SecretKey = "" },
	} {
		c := desktoprelease.Storage{Endpoint: "https://s3.example.com", Bucket: "ora", AccessKey: "AK", SecretKey: "SK"}
		mutate(&c)
		var se *desktoprelease.StorageError
		if e := c.Normalize(); !errors.As(e, &se) || se.Field != field {
			t.Errorf("%s: %v", field, e)
		}
	}
	for _, prefix := range []string{".hidden", "a/.b", "a/../b", "a..b", "a/./b"} {
		c := desktoprelease.Storage{Endpoint: "https://s3.example.com", Bucket: "ora", Prefix: prefix, AccessKey: "AK", SecretKey: "SK"}
		var se *desktoprelease.StorageError
		if e := c.Normalize(); !errors.As(e, &se) || se.Field != "prefix" {
			t.Errorf("prefix %s: %v", prefix, e)
		}
	}
	for _, endpoint := range []string{"http://127.0.0.1:9000", "http://localhost:9000", "http://[::1]:9000", "https://s3.example.com:8443"} {
		c := desktoprelease.Storage{Endpoint: endpoint, Bucket: "ora", AccessKey: "AK", SecretKey: "SK"}
		if e := c.Normalize(); e != nil {
			t.Errorf("endpoint %s refused: %v", endpoint, e)
		}
	}
	for _, endpoint := range []string{"http://s3.example.com", "http://10.0.0.5:9000", "ftp://127.0.0.1", "https://s3.example.com/base", "https://s3.example.com?x=1", "https://user@s3.example.com"} {
		c := desktoprelease.Storage{Endpoint: endpoint, Bucket: "ora", AccessKey: "AK", SecretKey: "SK"}
		if c.Normalize() == nil {
			t.Errorf("endpoint %s accepted", endpoint)
		}
	}
}

func fakeStorage(f *s3test.Server) desktoprelease.Storage {
	return desktoprelease.Storage{Endpoint: f.URL, Bucket: f.Bucket, Prefix: "desktop", AccessKey: f.AccessKey, SecretKey: f.SecretKey}
}

func TestPresignedLinksWorkAgainstAPrivateVersionedBucket(t *testing.T) {
	f := s3test.New(t)
	s := fakeStorage(f)
	now := time.Now()
	key := "desktop/0.9.2/x/Ora_0.9.2_x64-setup.exe"
	do := func(method, target, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, target, strings.NewReader(body))
		res, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		res.Body.Close()
		return res
	}
	if res := do("PUT", s.Presign("PUT", key, time.Minute, now).URL, "bytes"); res.StatusCode != 200 || res.Header.Get("x-amz-version-id") == "" {
		t.Fatalf("put = %d", res.StatusCode)
	}
	if res := do("GET", s.Presign("GET", key, time.Minute, now).URL, ""); res.StatusCode != 200 {
		t.Fatalf("get = %d", res.StatusCode)
	}
	// Clients send whatever Content-Type their HTTP library picks; the link still works.
	typed, _ := http.NewRequest("PUT", s.Presign("PUT", key, time.Minute, now).URL, strings.NewReader("typed"))
	typed.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if res, e := http.DefaultClient.Do(typed); e != nil || res.StatusCode != 200 {
		t.Fatalf("put with a Content-Type = %v %v", res, e)
	} else {
		res.Body.Close()
	}
	if res := do("GET", f.URL+"/ora/"+key, ""); res.StatusCode != 403 {
		t.Fatalf("anonymous get = %d, want 403", res.StatusCode)
	}
	if res := do("GET", s.Presign("GET", key, time.Minute, now.Add(-time.Hour)).URL, ""); res.StatusCode != 403 {
		t.Fatalf("expired link = %d, want 403", res.StatusCode)
	}
	if res := do("PUT", s.Presign("GET", key, time.Minute, now).URL, "other"); res.StatusCode != 403 {
		t.Fatalf("a GET link used to PUT = %d, want 403", res.StatusCode)
	}
	f.Put("desktop/other", []byte("other"))
	moved := strings.Replace(s.Presign("GET", key, time.Minute, now).URL, key, "desktop/other", 1)
	if res := do("GET", moved, ""); res.StatusCode != 403 {
		t.Fatalf("a link moved to another key = %d, want 403", res.StatusCode)
	}
}

func TestDeleteAllVersionsLeavesNothing(t *testing.T) {
	f := s3test.New(t)
	s := fakeStorage(f)
	key := "desktop/_probe/connection-test-000000000000.txt"
	f.Put(key, []byte("one"))
	f.Put(key, []byte("two"))
	f.Put(key+".other", []byte("keep"))
	// A plain DELETE only adds a delete marker; that marker must go too.
	if res := sendSigned(t, s, key); res != 204 {
		t.Fatalf("plain delete = %d", res)
	}
	if e := s.DeleteAllVersions(t.Context(), http.DefaultClient, key, time.Now()); e != nil {
		t.Fatal(e)
	}
	if keys := f.Keys(); len(keys) != 1 || keys[0] != key+".other" {
		t.Fatalf("left = %v", keys)
	}
	wrong := s
	wrong.SecretKey = "nope"
	var re *desktoprelease.RequestError
	if e := wrong.DeleteAllVersions(t.Context(), http.DefaultClient, key+".other", time.Now()); !errors.As(e, &re) || re.Code != "SignatureDoesNotMatch" {
		t.Fatalf("wrong secret = %v", e)
	}
}

// sendSigned makes a plain DELETE of key through the fake's own header-form check.
func sendSigned(t *testing.T, s desktoprelease.Storage, key string) int {
	t.Helper()
	mac := hmac.New(sha1.New, []byte(s.SecretKey))
	date := time.Now().UTC().Format(http.TimeFormat)
	mac.Write([]byte("DELETE\n\n\n" + date + "\n/" + s.Bucket + "/" + key))
	req, _ := http.NewRequest("DELETE", s.Endpoint+"/"+s.Bucket+"/"+key, nil)
	req.Header.Set("Date", date)
	req.Header.Set("Authorization", "AWS "+s.AccessKey+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	res, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestProbeUploadsReadsBackAndDeletesEveryVersion(t *testing.T) {
	f := s3test.New(t)
	if e := fakeStorage(f).Probe(t.Context(), http.DefaultClient, time.Now()); e != nil {
		t.Fatal(e)
	}
	if f.Requests("PUT") != 1 || f.Requests("GET") != 2 || f.Requests("DELETE") != 1 {
		t.Fatalf("requests PUT %d GET %d DELETE %d", f.Requests("PUT"), f.Requests("GET"), f.Requests("DELETE"))
	}
	if keys := f.Keys(); len(keys) != 0 {
		t.Fatalf("the probe left versions or delete markers: %v", keys)
	}
}

func TestProbeExplainsFailures(t *testing.T) {
	f := s3test.New(t)
	wrong := fakeStorage(f)
	wrong.SecretKey = "not-the-secret"
	var pe *desktoprelease.ProbeError
	if e := wrong.Probe(t.Context(), http.DefaultClient, time.Now()); !errors.As(e, &pe) || !strings.Contains(pe.Reason, "SignatureDoesNotMatch") {
		t.Fatalf("wrong secret = %v", e)
	}
	if strings.Contains(pe.Reason, "not-the-secret") || strings.Contains(pe.Reason, "Signature=") || strings.Contains(pe.Reason, "AWSAccessKeyId") {
		t.Fatalf("reason leaks request details: %s", pe.Reason)
	}

	f.DenyWrites(true)
	if e := fakeStorage(f).Probe(t.Context(), http.DefaultClient, time.Now()); !errors.As(e, &pe) || !strings.Contains(pe.Reason, "上传测试文件失败（AccessDenied）") {
		t.Fatalf("read-only keys = %v", e)
	}

	unreachable := fakeStorage(f)
	unreachable.Endpoint = "http://127.0.0.1:1"
	if e := unreachable.Probe(t.Context(), http.DefaultClient, time.Now()); !errors.As(e, &pe) || !strings.Contains(pe.Reason, "连不上") || strings.Contains(pe.Reason, "Signature") {
		t.Fatalf("unreachable = %v", e)
	}
}
