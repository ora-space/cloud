package main

import (
	"net/http"
	"strings"
	"testing"
)

// A partial storage configuration is refused before anything touches the database: a deployment
// that meant to configure storage must not start without it.
func TestStartupRefusesPartialDesktopReleaseStorage(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"endpoint without keys": {"V2_DESKTOP_RELEASE_S3_ENDPOINT": "https://s3.example.com", "V2_DESKTOP_RELEASE_S3_BUCKET": "ora"},
		"keys without endpoint": {"V2_DESKTOP_RELEASE_S3_SECRET_KEY": "s3cr3t"},
		"malformed maintainers": {"V2_DESKTOP_RELEASE_MAINTAINERS": "zhang"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("V2_LOGIN", "email")
			t.Setenv("V2_DATA_DIR", t.TempDir())
			for k, v := range env {
				t.Setenv(k, v)
			}
			err := runWithListener("127.0.0.1:0", "postgres://unused.invalid/none", false, false, false, func(*http.Server) error {
				t.Fatal("served with a partial desktop release configuration")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), "V2_DESKTOP_RELEASE_") || strings.Contains(err.Error(), "s3cr3t") {
				t.Fatalf("startup = %v", err)
			}
		})
	}
}
