package desktoprelease

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

func env(values map[string]string) func(string) string {
	return func(k string) string { return values[k] }
}

func TestConfigFromEnv(t *testing.T) {
	c, e := ConfigFromEnv(env(nil))
	if e != nil || c.Storage != nil || len(c.Maintainers) != 0 || c.IsMaintainer("anyone") {
		t.Fatalf("empty = %+v %v", c, e)
	}

	full := map[string]string{
		"V2_DESKTOP_RELEASE_S3_ENDPOINT":   "https://s3.example.com",
		"V2_DESKTOP_RELEASE_S3_BUCKET":     "ora",
		"V2_DESKTOP_RELEASE_S3_ACCESS_KEY": "akid-value",
		"V2_DESKTOP_RELEASE_S3_SECRET_KEY": "secret-value",
		"V2_DESKTOP_RELEASE_MAINTAINERS":   " 11111111-1111-4111-8111-111111111111, ,22222222-2222-4222-8222-222222222222",
	}
	c, e = ConfigFromEnv(env(full))
	if e != nil {
		t.Fatal(e)
	}
	if s := c.Storage; s == nil || s.Prefix != "desktop" || s.Endpoint != "https://s3.example.com" {
		t.Fatalf("defaults = %+v", c.Storage)
	}
	if len(c.Maintainers) != 2 || !c.IsMaintainer("22222222-2222-4222-8222-222222222222") || c.IsMaintainer("33333333-3333-4333-8333-333333333333") {
		t.Fatalf("maintainers = %v", c.Maintainers)
	}

	for name, change := range map[string]map[string]string{
		"missing bucket":        {"V2_DESKTOP_RELEASE_S3_BUCKET": ""},
		"missing secret":        {"V2_DESKTOP_RELEASE_S3_SECRET_KEY": ""},
		"no endpoint":           {"V2_DESKTOP_RELEASE_S3_ENDPOINT": ""},
		"endpoint with a path":  {"V2_DESKTOP_RELEASE_S3_ENDPOINT": "https://s3.example.com/base"},
		"dot segment in prefix": {"V2_DESKTOP_RELEASE_S3_ENDPOINT": "https://s3.example.com", "V2_DESKTOP_RELEASE_S3_PREFIX": "desktop/.cache"},
		"plain http endpoint":   {"V2_DESKTOP_RELEASE_S3_ENDPOINT": "http://s3.example.com"},
		"bad endpoint":          {"V2_DESKTOP_RELEASE_S3_ENDPOINT": "s3.example.com"},
		"maintainer not uuid":   {"V2_DESKTOP_RELEASE_MAINTAINERS": "zhang"},
	} {
		values := map[string]string{}
		for k, v := range full {
			values[k] = v
		}
		for k, v := range change {
			values[k] = v
		}
		_, e := ConfigFromEnv(env(values))
		if e == nil {
			t.Errorf("%s accepted", name)
			continue
		}
		if strings.Contains(e.Error(), "secret-value") || strings.Contains(e.Error(), "akid-value") {
			t.Errorf("%s: error carries a key: %v", name, e)
		}
	}
}

func TestSealedKeysOpenOnlyForTheirBucket(t *testing.T) {
	t.Setenv("V2_MARKET_CREDENTIAL_KEY", "")
	if RegistrationAvailable() {
		t.Fatal("registration available without a key")
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	t.Setenv("V2_MARKET_CREDENTIAL_KEY", base64.StdEncoding.EncodeToString(key))
	if !RegistrationAvailable() {
		t.Fatal("registration unavailable with a key")
	}
	s := Storage{Endpoint: "https://s3.example.com", Bucket: "ora", AccessKey: "AKID", SecretKey: "very-secret"}
	sealed, e := SealKeys(s)
	if e != nil || strings.Contains(string(sealed), "very-secret") {
		t.Fatalf("sealed = %q %v", sealed, e)
	}
	opened := Storage{Endpoint: s.Endpoint, Bucket: s.Bucket}
	if e := OpenKeys(&opened, sealed); e != nil || opened.SecretKey != "very-secret" || opened.AccessKey != "AKID" {
		t.Fatalf("opened = %+v %v", opened, e)
	}
	moved := Storage{Endpoint: "https://evil.example.com", Bucket: s.Bucket}
	if e := OpenKeys(&moved, sealed); e == nil {
		t.Fatal("keys opened for another endpoint")
	}
}
