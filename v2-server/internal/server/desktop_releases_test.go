package server_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/legacy"
	"github.com/jackc/pgx/v5"

	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease"
	"github.com/wanglongan587/cloud/v2-server/internal/desktoprelease/s3test"
	"github.com/wanglongan587/cloud/v2-server/internal/server"
	"github.com/wanglongan587/cloud/v2-server/internal/store"
)

// desktopReleasesContract is the candidate contract the desktop release routes implement.
var desktopReleasesContract = sync.OnceValues(func() (routers.Router, error) {
	doc, e := openapi3.NewLoader().LoadFromFile(filepath.Join("..", "..", "desktop-releases.openapi.json"))
	if e != nil {
		return nil, e
	}
	if e := doc.Validate(context.Background()); e != nil {
		return nil, e
	}
	return legacy.NewRouter(doc)
})

type releaseFixture struct {
	t     *testing.T
	srv   *httptest.Server
	store *store.Store
	sql   *pgx.Conn
	mu    sync.Mutex
	clock time.Time
}

func newReleaseFixture(t *testing.T, config desktoprelease.Config) *releaseFixture {
	t.Helper()
	s, sql := openStoreSQL(t)
	f := &releaseFixture{t: t, store: s, sql: sql, clock: time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)}
	f.srv = httptest.NewServer(server.New(s, server.Options{SessionTTL: time.Hour, DesktopReleases: config, Now: f.now}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *releaseFixture) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *releaseFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = f.clock.Add(d)
}

// account makes an account and returns its id and a desktop token, the credential the admin tool
// uses.
func (f *releaseFixture) account(name string) (string, string) {
	f.t.Helper()
	var id string
	if e := f.sql.QueryRow(context.Background(), `INSERT INTO users (source, subject, display_name) VALUES ('test', $1, $1) RETURNING id`, name).Scan(&id); e != nil {
		f.t.Fatal(e)
	}
	token, _, e := f.store.StartDesktopToken(context.Background(), id)
	if e != nil {
		f.t.Fatal(e)
	}
	return id, token
}

// call sends one request and checks the exchange against desktop-releases.openapi.json.
func (f *releaseFixture) call(method, path, token string, body any) (int, map[string]any) {
	f.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, ok := body.(string)
		if !ok {
			b, _ := json.Marshal(body)
			raw = string(b)
		}
		reader = strings.NewReader(raw)
	}
	req, e := http.NewRequest(method, f.srv.URL+path, reader)
	if e != nil {
		f.t.Fatal(e)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, e := http.DefaultClient.Do(req)
	if e != nil {
		f.t.Fatal(e)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	routes, e := desktopReleasesContract()
	if e != nil {
		f.t.Fatal(e)
	}
	route, params, e := routes.FindRoute(req)
	if e != nil {
		f.t.Fatalf("%s %s is not in desktop-releases.openapi.json: %v", method, path, e)
	}
	in := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: &openapi3filter.RequestValidationInput{Request: req, PathParams: params, Route: route},
		Status:                 res.StatusCode, Header: res.Header,
		Options: &openapi3filter.Options{IncludeResponseStatus: true},
	}
	in.SetBodyBytes(raw)
	if e := openapi3filter.ValidateResponse(context.Background(), in); e != nil {
		f.t.Fatalf("%s %s does not match desktop-releases.openapi.json: %v\n%s", method, path, e, raw)
	}
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return res.StatusCode, out
}

func (f *releaseFixture) expect(method, path, token string, body any, status int, code string) map[string]any {
	f.t.Helper()
	got, out := f.call(method, path, token, body)
	if got != status || (code != "" && out["code"] != code) {
		f.t.Fatalf("%s %s = %d %v, want %d %s", method, path, got, out, status, code)
	}
	return out
}

func releaseBody(version string) map[string]any {
	return map[string]any{
		"version":      version,
		"commit":       "5e7d4338",
		"releaseNotes": map[string]any{"schema": 1, "versions": []any{}},
		"packages": map[string]any{"windows-x86_64": map[string]any{
			"url": "https://s3.example.com/ora/desktop/" + version + "/3f9a1c20b7de/Ora_" + version + "_x64-setup.exe", "signature": "sig-" + version,
			"sha256": strings.Repeat("a", 64), "size": 46137344,
		}},
	}
}

func TestDesktopUpdatesForDesktops(t *testing.T) {
	f := newReleaseFixture(t, desktoprelease.Config{})
	_, admin := f.account("发布员")
	latest := "/api/v2/desktop-updates/latest?target=windows&arch=x86_64&current=0.9.0&install=4f1c-aa"

	f.expect("GET", latest, "", nil, 204, "")
	f.expect("POST", "/api/v2/desktop-releases", admin, releaseBody("0.9.1"), 201, "")
	f.expect("GET", latest, "", nil, 204, "") // registered is not active
	f.expect("PUT", "/api/v2/desktop-releases/active", admin, map[string]any{"version": "0.9.1", "expected": nil}, 204, "")

	m := f.expect("GET", latest, "", nil, 200, "")
	platforms := m["platforms"].(map[string]any)
	if m["version"] != "0.9.1" || m["download"].(map[string]any)["ticket"] != true || len(platforms) != 1 ||
		platforms["windows-x86_64"].(map[string]any)["signature"] != "sig-0.9.1" {
		t.Fatalf("manifest = %v", m)
	}
	// A platform without a package is not a failed check.
	f.expect("GET", "/api/v2/desktop-updates/latest?target=linux&arch=x86_64&install=other", "", nil, 204, "")

	ticket := func(install, version string) (int, map[string]any) {
		return f.call("POST", "/api/v2/desktop-updates/tickets", "", map[string]any{"install": install, "version": version, "target": "windows-x86_64"})
	}
	status, g := ticket("4f1c-aa", "0.9.1")
	if status != 200 || g["status"] != "granted" {
		t.Fatalf("grant = %d %v", status, g)
	}
	if _, again := ticket("4f1c-aa", "0.9.1"); again["ticket"] != g["ticket"] {
		t.Fatalf("same install got %v, want %v", again["ticket"], g["ticket"])
	}
	f.expect("POST", "/api/v2/desktop-updates/tickets", "", map[string]any{"install": "x", "version": "0.9.0", "target": "windows-x86_64"}, 409, "version_not_active")
	f.expect("POST", "/api/v2/desktop-updates/tickets", "", map[string]any{"install": "x", "version": "0.9.1"}, 400, "invalid_ticket_request")
	f.expect("POST", "/api/v2/desktop-updates/tickets", "", `{"install":"x","version":"0.9.1","target":"windows-x86_64","future":1}`, 200, "")

	report := "/api/v2/desktop-updates/tickets/" + g["ticket"].(string) + "/report"
	f.expect("POST", report, "", map[string]any{"result": "succeeded", "bytes": 46137344, "durationMs": 9620}, 204, "")
	f.expect("POST", report, "", map[string]any{"result": "failed", "bytes": 1, "durationMs": 60000, "error": "timeout"}, 204, "")
	f.expect("POST", report, "", map[string]any{"result": "done"}, 400, "invalid_ticket_report")
	f.expect("POST", report, "", map[string]any{"result": "failed", "error": "Read Timeout!"}, 400, "invalid_ticket_report")
	f.expect("POST", "/api/v2/desktop-updates/tickets/t_nothing/report", "", map[string]any{"result": "succeeded"}, 404, "ticket_not_found")

	d := f.expect("GET", "/api/v2/desktop-releases/distribution", admin, nil, 200, "")
	totals := d["totals"].(map[string]any)
	if totals["granted"] != 2.0 || totals["succeeded"] != 1.0 || d["active"] != "0.9.1" || d["packageSize"] != 46137344.0 || d["downloading"] != 1.0 {
		t.Fatalf("distribution = %v", d)
	}

	// Over the quota the desktop waits.
	f.expect("PUT", "/api/v2/desktop-releases/distribution/settings", admin, map[string]any{"settings": map[string]any{"mode": "fixed", "fixedConcurrent": 1}, "revision": d["revision"]}, 200, "")
	if status, w := ticket("third", "0.9.1"); status != 200 || w["status"] != "wait" || w["retryAfter"].(float64) < 60 {
		t.Fatalf("over quota = %d %v", status, w)
	}
}

func TestDesktopReleaseManagement(t *testing.T) {
	f := newReleaseFixture(t, desktoprelease.Config{})
	_, admin := f.account("发布员")
	base := "/api/v2/desktop-releases"

	f.expect("GET", base, "", nil, 401, "unauthenticated")
	created := f.expect("POST", base, admin, releaseBody("0.9.1"), 201, "")
	if created["active"] != false || created["everActive"] != false || created["createdBy"] != "发布员" || created["commit"] != "5e7d4338" {
		t.Fatalf("created = %v", created)
	}
	f.expect("POST", base, admin, releaseBody("0.9.1"), 409, "release_exists")
	unsigned := releaseBody("0.9.2")
	unsigned["packages"].(map[string]any)["windows-x86_64"].(map[string]any)["signature"] = ""
	f.expect("POST", base, admin, unsigned, 400, "invalid_release")
	f.expect("POST", base, admin, releaseBody("v1"), 400, "invalid_release")
	f.expect("POST", base, admin, releaseBody("0.10.0"), 201, "")
	list := f.expect("GET", base, admin, nil, 200, "")["items"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["version"] != "0.10.0" {
		t.Fatalf("list = %v", list)
	}

	// Never-active releases take any change; then one becomes active and is locked.
	f.expect("PATCH", base+"/0.9.1", admin, map[string]any{"releaseNotes": map[string]any{"schema": 1, "versions": []any{map[string]any{"version": "0.9.1"}}}}, 200, "")
	f.expect("PUT", base+"/active", admin, map[string]any{"version": "0.9.1", "expected": "0.10.0"}, 409, "active_changed")
	f.expect("PUT", base+"/active", admin, map[string]any{"version": "1.0.0", "expected": nil}, 404, "release_not_found")
	f.expect("PUT", base+"/active", admin, map[string]any{"version": "0.9.1", "expected": nil}, 204, "")
	patched := f.expect("PATCH", base+"/0.9.1", admin, map[string]any{"packages": map[string]any{"windows-x86_64": map[string]any{"url": "https://cdn.example.com/Ora_0.9.1_x64-setup.exe"}}}, 200, "")
	if patched["everActive"] != true || patched["active"] != true {
		t.Fatalf("patched = %v", patched)
	}
	f.expect("PATCH", base+"/0.9.1", admin, map[string]any{"releaseNotes": map[string]any{"schema": 1}}, 409, "release_locked")
	f.expect("PATCH", base+"/9.9.9", admin, map[string]any{}, 404, "release_not_found")
	f.expect("DELETE", base+"/0.9.1", admin, nil, 409, "release_locked")
	f.expect("DELETE", base+"/0.10.0", admin, nil, 204, "")
	f.expect("DELETE", base+"/0.10.0", admin, nil, 404, "release_not_found")
	f.expect("PUT", base+"/active", admin, map[string]any{"version": nil, "expected": "0.9.1"}, 204, "")
	history := f.expect("GET", base+"/activations", admin, nil, 200, "")["items"].([]any)
	if len(history) != 2 || history[0].(map[string]any)["version"] != nil || history[1].(map[string]any)["actor"] != "发布员" {
		t.Fatalf("activations = %v", history)
	}

	// Quota settings: ranges and the revision.
	d := f.expect("GET", base+"/distribution", admin, nil, 200, "")
	bad := f.expect("PUT", base+"/distribution/settings", admin, map[string]any{"settings": map[string]any{"ticketTtlSeconds": 30}, "revision": d["revision"]}, 400, "invalid_distribution_settings")
	if p := bad["params"].(map[string]any); p["field"] != "ticketTtlSeconds" || p["reason"] == "" {
		t.Fatalf("params = %v", p)
	}
	saved := f.expect("PUT", base+"/distribution/settings", admin, map[string]any{"settings": map[string]any{"minConcurrent": 5}, "revision": d["revision"]}, 200, "")
	if saved["revision"] != d["revision"].(float64)+1 || saved["updatedBy"] != "发布员" {
		t.Fatalf("saved = %v", saved)
	}
	f.expect("PUT", base+"/distribution/settings", admin, map[string]any{"settings": map[string]any{"minConcurrent": 6}, "revision": d["revision"]}, 409, "settings_changed")
}

func TestDesktopReleaseWritesNeedAMaintainerWhenListed(t *testing.T) {
	s, sql := openStoreSQL(t)
	var alice, bob string
	for name, id := range map[string]*string{"alice": &alice, "bob": &bob} {
		if e := sql.QueryRow(context.Background(), `INSERT INTO users (source, subject, display_name) VALUES ('test', $1, $1) RETURNING id`, name).Scan(id); e != nil {
			t.Fatal(e)
		}
	}
	f := &releaseFixture{t: t, store: s, sql: sql, clock: time.Now()}
	f.srv = httptest.NewServer(server.New(s, server.Options{SessionTTL: time.Hour, DesktopReleases: desktoprelease.Config{Maintainers: []string{alice}}}))
	t.Cleanup(f.srv.Close)
	tokenOf := func(id string) string {
		token, _, e := s.StartDesktopToken(context.Background(), id)
		if e != nil {
			t.Fatal(e)
		}
		return token
	}
	aliceToken, bobToken := tokenOf(alice), tokenOf(bob)
	base := "/api/v2/desktop-releases"
	for _, w := range []struct {
		method, path string
		body         any
	}{
		{"POST", base, releaseBody("0.9.1")},
		{"PATCH", base + "/0.9.1", map[string]any{}},
		{"DELETE", base + "/0.9.1", nil},
		{"PUT", base + "/active", map[string]any{"version": nil, "expected": nil}},
		{"PUT", base + "/distribution/settings", map[string]any{"settings": map[string]any{}, "revision": 1}},
		{"PUT", base + "/storage", map[string]any{"endpoint": "https://s3.example.com", "bucket": "ora", "accessKey": "a", "revision": 0}},
		{"POST", base + "/uploads", map[string]any{"version": "0.9.1", "file": "Ora_0.9.1_x64-setup.exe", "sha256": strings.Repeat("a", 64), "size": 1}},
		{"POST", base + "/uploads/probe", map[string]any{}},
		{"PUT", base + "/team-settings", map[string]any{"intranet": map[string]any{"npm": "", "crates": "", "rustup": ""}, "revision": 0}},
	} {
		f.expect(w.method, w.path, bobToken, w.body, 403, "not_maintainer")
	}
	for _, path := range []string{base, base + "/activations", base + "/distribution", base + "/storage", base + "/team-settings", base + "/stats?range=24h"} {
		f.expect("GET", path, bobToken, nil, 200, "")
	}
	f.expect("POST", base, aliceToken, releaseBody("0.9.1"), 201, "")
}

func credentialKey(t *testing.T) {
	t.Helper()
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	t.Setenv("V2_MARKET_CREDENTIAL_KEY", base64.StdEncoding.EncodeToString(key))
}

func TestDesktopStorageRegistrationAndUploads(t *testing.T) {
	credentialKey(t)
	s3 := s3test.New(t)
	f := newReleaseFixture(t, desktoprelease.Config{})
	_, admin := f.account("发布员")
	base := "/api/v2/desktop-releases"

	view := f.expect("GET", base+"/storage", admin, nil, 200, "")
	if view["configured"] != false || view["source"] != nil || view["registrable"] != true || view["revision"] != 0.0 {
		t.Fatalf("initial storage = %v", view)
	}
	f.expect("POST", base+"/uploads", admin, map[string]any{"version": "0.9.2", "file": "Ora_0.9.2_x64-setup.exe", "sha256": strings.Repeat("a", 64), "size": 1}, 409, "storage_not_configured")

	input := map[string]any{"endpoint": s3.URL, "bucket": s3.Bucket, "region": s3.Region, "prefix": "desktop", "pathStyle": true, "publicBase": "",
		"accessKey": s3.AccessKey, "secretKey": "wrong-secret", "revision": 0}
	failed := f.expect("PUT", base+"/storage", admin, input, 400, "storage_unreachable")
	if reason := failed["params"].(map[string]any)["reason"].(string); !strings.Contains(reason, "SignatureDoesNotMatch") {
		t.Fatalf("reason = %s", reason)
	}
	if v := f.expect("GET", base+"/storage", admin, nil, 200, ""); v["configured"] != false {
		t.Fatalf("a failed test saved the storage: %v", v)
	}

	input["secretKey"] = s3.SecretKey
	saved := f.expect("PUT", base+"/storage", admin, input, 200, "")
	raw, _ := json.Marshal(saved)
	if saved["configured"] != true || saved["source"] != "registered" || saved["revision"] != 1.0 || saved["updatedBy"] != "发布员" ||
		saved["accessKeyHint"] != "…"+s3.AccessKey[len(s3.AccessKey)-4:] || strings.Contains(string(raw), s3.SecretKey) {
		t.Fatalf("saved = %s", raw)
	}
	var sealed []byte
	var accessKey string
	if e := f.sql.QueryRow(context.Background(), `SELECT sealed_keys, access_key FROM v2_desktop_release_storage`).Scan(&sealed, &accessKey); e != nil {
		t.Fatal(e)
	}
	if bytes.Contains(sealed, []byte(s3.SecretKey)) || accessKey != s3.AccessKey {
		t.Fatal("the secret key is stored in clear")
	}
	if len(s3.Keys()) != 0 {
		t.Fatalf("the server's test left objects: %v", s3.Keys())
	}
	f.expect("PUT", base+"/storage", admin, input, 409, "settings_changed")
	// Changing the address without the secret key keeps the registered one.
	delete(input, "secretKey")
	input["revision"] = 1
	input["prefix"] = "ora-desktop"
	if v := f.expect("PUT", base+"/storage", admin, input, 200, ""); v["revision"] != 2.0 || v["prefix"] != "ora-desktop" {
		t.Fatalf("kept secret = %v", v)
	}

	// Upload links: the server picks the key and the link works for exactly that object.
	sha := "3f9a1c20b7de" + strings.Repeat("0", 52)
	grant := f.expect("POST", base+"/uploads", admin, map[string]any{"version": "0.9.2", "file": "Ora_0.9.2_x64-setup.exe", "sha256": sha, "size": 5}, 200, "")
	if grant["key"] != "ora-desktop/0.9.2/3f9a1c20b7de/Ora_0.9.2_x64-setup.exe" || grant["publicUrl"] != s3.URL+"/ora/ora-desktop/0.9.2/3f9a1c20b7de/Ora_0.9.2_x64-setup.exe" {
		t.Fatalf("grant = %v", grant)
	}
	upload := grant["upload"].(map[string]any)
	if !strings.Contains(upload["url"].(string), "X-Amz-Expires=900") || upload["headers"].(map[string]any)["content-type"] != "application/octet-stream" {
		t.Fatalf("upload = %v", upload)
	}
	send(t, "PUT", upload["url"].(string), "bytes", 200)
	if got, ok := s3.Object("ora-desktop/0.9.2/3f9a1c20b7de/Ora_0.9.2_x64-setup.exe"); !ok || string(got) != "bytes" {
		t.Fatalf("uploaded = %q %v", got, ok)
	}
	for _, bad := range []map[string]any{
		{"version": "0.9.2", "file": "Ora_0.9.3_x64-setup.exe", "sha256": sha, "size": 5},
		{"version": "0.9.2", "file": "../Ora_0.9.2_x64-setup.exe", "sha256": sha, "size": 5},
		{"version": "0.9.2", "file": "Ora_0.9.2_x64-setup.exe", "sha256": "abc", "size": 5},
		{"version": "0.9.2", "file": "Ora_0.9.2_x64-setup.exe", "sha256": sha, "size": 0},
	} {
		f.expect("POST", base+"/uploads", admin, bad, 400, "invalid_upload")
	}

	probe := f.expect("POST", base+"/uploads/probe", admin, map[string]any{}, 200, "")
	if !strings.Contains(probe["publicUrl"].(string), "/ora-desktop/connection-test-") {
		t.Fatalf("probe = %v", probe)
	}
	send(t, "PUT", probe["upload"].(map[string]any)["url"].(string), "probe", 200)
	send(t, "GET", probe["publicUrl"].(string), "", 200)
	send(t, "DELETE", probe["delete"].(map[string]any)["url"].(string), "", 204)

	// Once the version has been active, its path takes no more uploads.
	f.expect("POST", base, admin, releaseBody("0.9.2"), 201, "")
	f.expect("PUT", base+"/active", admin, map[string]any{"version": "0.9.2", "expected": nil}, 204, "")
	f.expect("POST", base+"/uploads", admin, map[string]any{"version": "0.9.2", "file": "Ora_0.9.2_x64-setup.exe", "sha256": sha, "size": 5}, 409, "release_locked")
}

func send(t *testing.T, method, url, body string, want int) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, url, reader)
	res, e := http.DefaultClient.Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer res.Body.Close()
	if res.StatusCode != want {
		raw, _ := io.ReadAll(res.Body)
		t.Fatalf("%s %s = %d %s", method, url, res.StatusCode, raw)
	}
}

func TestDesktopStorageNotRegistrable(t *testing.T) {
	t.Run("without V2_MARKET_CREDENTIAL_KEY", func(t *testing.T) {
		t.Setenv("V2_MARKET_CREDENTIAL_KEY", "")
		f := newReleaseFixture(t, desktoprelease.Config{})
		_, admin := f.account("发布员")
		if v := f.expect("GET", "/api/v2/desktop-releases/storage", admin, nil, 200, ""); v["registrable"] != false {
			t.Fatalf("storage = %v", v)
		}
		f.expect("PUT", "/api/v2/desktop-releases/storage", admin, map[string]any{"endpoint": "https://s3.example.com", "bucket": "ora", "accessKey": "a", "secretKey": "b", "revision": 0}, 409, "storage_not_registrable")
	})
	t.Run("configured by the deployment", func(t *testing.T) {
		credentialKey(t)
		s3 := s3test.New(t)
		file := &desktoprelease.Storage{Endpoint: s3.URL, Bucket: s3.Bucket, Region: s3.Region, Prefix: "desktop", PathStyle: true, AccessKey: s3.AccessKey, SecretKey: s3.SecretKey}
		f := newReleaseFixture(t, desktoprelease.Config{Storage: file})
		_, admin := f.account("发布员")
		v := f.expect("GET", "/api/v2/desktop-releases/storage", admin, nil, 200, "")
		raw, _ := json.Marshal(v)
		if v["source"] != "file" || v["configured"] != true || v["registrable"] != false || v["endpoint"] != s3.URL || strings.Contains(string(raw), s3.SecretKey) {
			t.Fatalf("storage = %s", raw)
		}
		f.expect("PUT", "/api/v2/desktop-releases/storage", admin, map[string]any{"endpoint": s3.URL, "bucket": "ora", "accessKey": "a", "secretKey": "b", "revision": 0}, 409, "storage_not_registrable")
		grant := f.expect("POST", "/api/v2/desktop-releases/uploads", admin, map[string]any{"version": "0.9.2", "file": "Ora_0.9.2_x64-setup.exe", "sha256": strings.Repeat("c", 64), "size": 3}, 200, "")
		send(t, "PUT", grant["upload"].(map[string]any)["url"].(string), "abc", 200)
		if _, ok := s3.Object("desktop/0.9.2/cccccccccccc/Ora_0.9.2_x64-setup.exe"); !ok {
			t.Fatalf("uploaded keys = %v", s3.Keys())
		}
	})
}

func TestDesktopTeamSettings(t *testing.T) {
	f := newReleaseFixture(t, desktoprelease.Config{})
	_, admin := f.account("发布员")
	path := "/api/v2/desktop-releases/team-settings"
	if v := f.expect("GET", path, admin, nil, 200, ""); v["revision"] != 0.0 {
		t.Fatalf("initial = %v", v)
	}
	bad := f.expect("PUT", path, admin, map[string]any{"intranet": map[string]any{"npm": "npm.example.com", "crates": "", "rustup": ""}, "revision": 0}, 400, "invalid_team_settings")
	if bad["params"].(map[string]any)["field"] != "npm" {
		t.Fatalf("bad = %v", bad)
	}
	saved := f.expect("PUT", path, admin, map[string]any{"intranet": map[string]any{"npm": "https://npm.example.com", "crates": "sparse+https://crates.example.com/index/", "rustup": ""}, "revision": 0}, 200, "")
	if saved["revision"] != 1.0 || saved["updatedBy"] != "发布员" || saved["intranet"].(map[string]any)["crates"] != "sparse+https://crates.example.com/index/" {
		t.Fatalf("saved = %v", saved)
	}
	f.expect("PUT", path, admin, map[string]any{"intranet": map[string]any{"npm": "", "crates": "", "rustup": ""}, "revision": 0}, 409, "settings_changed")
}

func TestDesktopStatsFromUpdateChecks(t *testing.T) {
	f := newReleaseFixture(t, desktoprelease.Config{})
	_, admin := f.account("发布员")
	check := func(install, version string) {
		t.Helper()
		f.expect("GET", fmt.Sprintf("/api/v2/desktop-updates/latest?target=windows&arch=x86_64&current=%s&install=%s", version, install), "", nil, 204, "")
	}
	stats := func(query string) map[string]any {
		t.Helper()
		return f.expect("GET", "/api/v2/desktop-releases/stats?"+query, admin, nil, 200, "")
	}
	check("a", "0.9.1")
	check("b", "0.9.1")
	f.advance(time.Hour)
	check("a", "0.9.2") // a upgraded; it counts under 0.9.2 only
	f.advance(10 * time.Minute)

	all := stats("range=24h")
	now := all["now"].(map[string]any)
	if now["active"] != 2.0 || now["thisHour"] != 1.0 || now["week"] != 2.0 || now["activeYesterday"] != nil || len(all["hours"].([]any)) != 24 || all["version"] != nil {
		t.Fatalf("stats = %v", all)
	}
	versions := all["versions"].([]any)
	if len(versions) != 2 {
		t.Fatalf("versions = %v", versions)
	}
	only := stats("range=7d&version=0.9.1")
	if n := only["now"].(map[string]any); n["active"] != 1.0 || n["thisHour"] != 0.0 || len(only["hours"].([]any)) != 168 || only["version"] != "0.9.1" {
		t.Fatalf("filtered = %v", only)
	}
	f.expect("GET", "/api/v2/desktop-releases/stats?range=1y", admin, nil, 400, "invalid_range")

	// Cached until the next hour.
	check("c", "0.9.2")
	if n := stats("range=24h")["now"].(map[string]any); n["active"] != 2.0 {
		t.Fatalf("not cached: %v", n)
	}
	f.advance(time.Hour)
	if n := stats("range=24h")["now"].(map[string]any); n["active"] != 3.0 {
		t.Fatalf("after the hour: %v", n)
	}
}
