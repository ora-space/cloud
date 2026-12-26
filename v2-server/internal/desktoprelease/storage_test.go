package desktoprelease_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease"
	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease/s3test"
)

// The presigned GET example from the AWS SigV4 query-string documentation.
func TestPresignMatchesTheAWSExample(t *testing.T) {
	s := desktoprelease.Storage{
		Endpoint: "https://s3.amazonaws.com", Bucket: "examplebucket", Region: "us-east-1",
		AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
	}
	at := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	p, e := s.Presign(context.Background(), http.MethodGet, "test.txt", 24*time.Hour, at)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(p.URL, "https://examplebucket.s3.amazonaws.com/test.txt?") ||
		!strings.Contains(p.URL, "X-Amz-SignedHeaders=host") ||
		!strings.HasSuffix(p.URL, "&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404") {
		t.Fatalf("presigned = %s", p.URL)
	}
	if !p.ExpiresAt.Equal(at.Add(24 * time.Hour)) {
		t.Errorf("expires = %v", p.ExpiresAt)
	}
}

func TestObjectAndPublicURLs(t *testing.T) {
	s := desktoprelease.Storage{Endpoint: "https://s3.example.com/base", Bucket: "ora", PathStyle: true}
	if got := s.ObjectURL("desktop/0.9.2/x/Ora_0.9.2_x64-setup.exe"); got != "https://s3.example.com/base/ora/desktop/0.9.2/x/Ora_0.9.2_x64-setup.exe" {
		t.Errorf("path style = %s", got)
	}
	s.PathStyle = false
	if got := s.ObjectURL("a b"); got != "https://ora.s3.example.com/base/a%20b" {
		t.Errorf("virtual host = %s", got)
	}
	s.PublicBase = "https://cdn.example.com/ora"
	if got := s.PublicURL("desktop/a.exe"); got != "https://cdn.example.com/ora/desktop/a.exe" {
		t.Errorf("public = %s", got)
	}
}

func TestStorageNormalize(t *testing.T) {
	s := desktoprelease.Storage{Endpoint: " https://s3.example.com/ ", Bucket: "ora", Prefix: "/desktop/", AccessKey: "AK", SecretKey: "SK"}
	if e := s.Normalize(); e != nil || s.Endpoint != "https://s3.example.com" || s.Region != "us-east-1" || s.Prefix != "desktop" {
		t.Fatalf("normalized = %+v %v", s, e)
	}
	for field, mutate := range map[string]func(*desktoprelease.Storage){
		"endpoint":   func(s *desktoprelease.Storage) { s.Endpoint = "s3.example.com" },
		"bucket":     func(s *desktoprelease.Storage) { s.Bucket = "Ora_Bucket" },
		"prefix":     func(s *desktoprelease.Storage) { s.Prefix = "a/../b c" },
		"publicBase": func(s *desktoprelease.Storage) { s.PublicBase = "https://cdn.example.com/?x=1" },
		"accessKey":  func(s *desktoprelease.Storage) { s.AccessKey = "" },
		"secretKey":  func(s *desktoprelease.Storage) { s.SecretKey = "" },
	} {
		c := desktoprelease.Storage{Endpoint: "https://s3.example.com", Bucket: "ora", AccessKey: "AK", SecretKey: "SK"}
		mutate(&c)
		var se *desktoprelease.StorageError
		if e := c.Normalize(); !errors.As(e, &se) || se.Field != field {
			t.Errorf("%s: %v", field, e)
		}
	}
}

func fakeStorage(f *s3test.Server) desktoprelease.Storage {
	return desktoprelease.Storage{Endpoint: f.URL, Bucket: f.Bucket, Region: f.Region, Prefix: "desktop", PathStyle: true, AccessKey: f.AccessKey, SecretKey: f.SecretKey}
}

func TestProbeUploadsReadsBackAndDeletes(t *testing.T) {
	f := s3test.New(t)
	if e := fakeStorage(f).Probe(t.Context(), http.DefaultClient, time.Now()); e != nil {
		t.Fatal(e)
	}
	if f.Requests("PUT") != 1 || f.Requests("GET") != 1 || f.Requests("DELETE") != 1 || len(f.Keys()) != 0 {
		t.Fatalf("requests PUT %d GET %d DELETE %d, left %v", f.Requests("PUT"), f.Requests("GET"), f.Requests("DELETE"), f.Keys())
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
	if strings.Contains(pe.Reason, "not-the-secret") || strings.Contains(pe.Reason, "X-Amz") {
		t.Fatalf("reason leaks request details: %s", pe.Reason)
	}

	f.PrivateRead(true)
	if e := fakeStorage(f).Probe(t.Context(), http.DefaultClient, time.Now()); !errors.As(e, &pe) || !strings.Contains(pe.Reason, "不带密钥读回") {
		t.Fatalf("private bucket = %v", e)
	}
	if keys := f.Keys(); len(keys) != 0 {
		t.Fatalf("a failed read-back left the test object: %v", keys)
	}

	unreachable := fakeStorage(f)
	unreachable.Endpoint = "http://127.0.0.1:1"
	if e := unreachable.Probe(t.Context(), http.DefaultClient, time.Now()); !errors.As(e, &pe) || !strings.Contains(pe.Reason, "连不上") || strings.Contains(pe.Reason, "Signature") {
		t.Fatalf("unreachable = %v", e)
	}
}
