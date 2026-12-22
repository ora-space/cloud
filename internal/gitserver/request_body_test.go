package gitserver

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/wanglongan587/cloud/internal/core"
)

// cgiRecordHeader names the file the test binary writes when it stands in for git http-backend.
const cgiRecordHeader = "X-Ora-Test-Record"

// cgiRecordEnv is the CGI child's view of cgiRecordHeader.
const cgiRecordEnv = "HTTP_X_ORA_TEST_RECORD"

// incompressibleBytes returns size deterministic pseudo-random bytes. Git cannot compress them, so
// a commit carrying them makes the push body exceed Git's default 1 MiB http.postBuffer.
func incompressibleBytes(size int) []byte {
	data := make([]byte, 0, size)
	block := sha256.Sum256([]byte("ora gitserver incompressible request body"))
	for len(data) < size {
		block = sha256.Sum256(block[:])
		data = append(data, block[:]...)
	}
	return data[:size]
}

// commitIncompressible adds a file of size incompressible bytes to dir, commits it and returns the
// new HEAD commit.
func (h *harness) commitIncompressible(dir, name string, size int) string {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), incompressibleBytes(size), 0o600); err != nil {
		h.t.Fatal(err)
	}
	if out, err := h.git(dir, h.sandbox, "", "add", name); err != nil {
		h.t.Fatal(out)
	}
	if out, err := h.git(dir, h.sandbox, "", "commit", "--quiet", "-m", "add "+name); err != nil {
		h.t.Fatal(out)
	}
	head, err := h.git(dir, h.sandbox, "", "rev-parse", "HEAD")
	if err != nil {
		h.t.Fatal(head)
	}
	return strings.TrimSpace(head)
}

// pushChunked runs the real Git client over HTTP/1.1 so a push body above the default buffer is sent
// with chunked transfer encoding.
func (h *harness) pushChunked(dir, execution, url string, args ...string) (string, error) {
	h.t.Helper()
	return h.git(dir, h.sandbox, execution, append([]string{"-c", "http.version=HTTP/1.1", "push", "--porcelain", url}, args...)...)
}

// bufferedFiles lists the temporary files currently held by the request body buffer.
func (h *harness) bufferedFiles() []string {
	h.t.Helper()
	entries, err := os.ReadDir(h.service.bodies.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// waitForBufferedFiles waits until the request body buffer holds a file, proving the handler has
// started buffering the unknown-length body.
func (h *harness) waitForBufferedFiles() {
	h.t.Helper()
	waitFor(h.t, func() bool { return len(h.bufferedFiles()) > 0 }, "handler did not start buffering the request body")
}

// waitForBufferedFilesGone waits until every temporary request body file is removed.
func (h *harness) waitForBufferedFilesGone() {
	h.t.Helper()
	waitFor(h.t, func() bool { return len(h.bufferedFiles()) == 0 }, "buffered request body files were not removed")
}

// waitFor polls condition until it holds or a short bounded deadline passes.
func waitFor(t *testing.T, condition func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal(message)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// rawChunkedPost opens an HTTP/1.1 connection with a chunked POST whose body is only partially sent;
// the caller completes or aborts it. It returns the connection.
func (h *harness) rawChunkedPost(execution, service string, partial []byte) *tls.Conn {
	h.t.Helper()
	address := h.repo.Listener.Addr().String()
	conn, err := tls.Dial("tcp", address, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: h.pki.pool, Certificates: []tls.Certificate{h.sandbox.pair}})
	if err != nil {
		h.t.Fatal(err)
	}
	head := fmt.Sprintf("POST /%s/%s.git/git-%s HTTP/1.1\r\nHost: %s\r\nContent-Type: application/x-git-%s-request\r\nTransfer-Encoding: chunked\r\n%s: %s\r\n\r\n%x\r\n%s\r\n",
		h.tenant, h.project, service, address, service, ExecutionHeader, execution, len(partial), partial)
	if _, err := conn.Write([]byte(head)); err != nil {
		_ = conn.Close()
		h.t.Fatal(err)
	}
	return conn
}

// recordCGI stands in for git http-backend: it writes what the CGI child received to the file the
// cgiRecordHeader named, then answers like a successful smart HTTP response.
func recordCGI() {
	body, err := io.ReadAll(os.Stdin)
	if err != nil {
		os.Exit(1)
	}
	record, err := json.Marshal(map[string]any{
		"contentLength":    os.Getenv("CONTENT_LENGTH"),
		"transferEncoding": os.Getenv("HTTP_TRANSFER_ENCODING"),
		"contentType":      os.Getenv("CONTENT_TYPE"),
		"requestMethod":    os.Getenv("REQUEST_METHOD"),
		"pathInfo":         os.Getenv("PATH_INFO"),
		"stdin":            body,
	})
	if err != nil {
		os.Exit(1)
	}
	if err := os.WriteFile(os.Getenv(cgiRecordEnv), record, 0o600); err != nil {
		os.Exit(1)
	}
	fmt.Print("Status: 200 OK\r\nContent-Type: application/x-git-receive-pack-result\r\n\r\n")
}

// A push above Git's default http.postBuffer travels with unknown length; the Git Server must
// buffer it and still enforce the pre-receive rules on what arrives.
func TestLargePushWithUnknownLengthBodySucceeds(t *testing.T) {
	h := newHarness(t)
	ref := h.grant("deliver-large")
	dir, _ := h.checkout(1)
	head := h.commitIncompressible(dir, "bundle.bin", 1536<<10)
	out, err := h.pushChunked(dir, "deliver-large", h.url(), "HEAD:"+ref)
	if err != nil {
		t.Fatalf("large delivery push failed: %v\n%s", err, out)
	}
	if got := h.remoteRef(ref); got != head {
		t.Fatalf("delivery ref = %q, want %q", got, head)
	}
	if files := h.bufferedFiles(); len(files) != 0 {
		t.Fatalf("buffered files remained after the push: %v", files)
	}
	// A second large commit sent to a ref outside the grant still reaches pre-receive and is
	// refused whole; the buffered body must not loosen the push rules.
	h.commitIncompressible(dir, "outside.bin", 1536<<10)
	other := core.GitDeliveryRefPrefix + uuid.NewString()
	out, err = h.pushChunked(dir, "deliver-large", h.url(), "HEAD:"+other)
	if err == nil || !strings.Contains(out, "remote rejected") {
		t.Fatalf("push outside the grant = err %v: %s, want a pre-receive rejection", err, out)
	}
	if got := h.remoteRef(other); got != "" {
		t.Fatalf("rejected push wrote %s = %s", other, got)
	}
	if got := h.remoteRef(ref); got != head {
		t.Fatalf("existing delivery ref changed to %q", got)
	}
	if files := h.bufferedFiles(); len(files) != 0 {
		t.Fatalf("buffered files remained after the rejected push: %v", files)
	}
}

// pktLine frames one Git protocol line.
func pktLine(line string) string {
	return fmt.Sprintf("%04x%s", len(line)+4, line)
}

// chunkedPost sends a raw chunked POST to one smart HTTP service endpoint with the sandbox identity
// and returns the status, Content-Type and body of the answer.
func (h *harness) chunkedPost(execution, service, body string, headers ...[2]string) (int, string, string, error) {
	h.t.Helper()
	request, err := http.NewRequest(http.MethodPost, h.url()+"/git-"+service, struct{ io.Reader }{strings.NewReader(body)})
	if err != nil {
		h.t.Fatal(err)
	}
	request.TransferEncoding = []string{"chunked"}
	request.Header.Set("Content-Type", "application/x-git-"+service+"-request")
	request.Header.Set("Accept", "application/x-git-"+service+"-result")
	request.Header.Set(ExecutionHeader, execution)
	for _, header := range headers {
		request.Header.Set(header[0], header[1])
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: h.pki.pool, Certificates: []tls.Certificate{h.sandbox.pair}}}}
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return 0, "", "", err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	return response.StatusCode, response.Header.Get("Content-Type"), string(answer), err
}

// A read whose request body arrives chunked is buffered for http-backend like a push body, and an
// execution without a grant is still refused before any body is buffered.
func TestUnknownLengthUploadPackBodySucceeds(t *testing.T) {
	h := newHarness(t)
	dir, head := h.checkout(1)
	// The repository must exist and hold the commit before upload-pack can serve it.
	ref := core.GitDeliveryRefPrefix + uuid.NewString()
	h.allow("deliver-seed", core.GitWritableRef{Ref: ref, Rule: core.GitCreateOnly})
	if out, err := h.git(dir, h.sandbox, "deliver-seed", "push", h.url(), "HEAD:"+ref); err != nil {
		t.Fatalf("seed push failed: %s", out)
	}
	h.allow("read-chunked")
	body := pktLine(fmt.Sprintf("want %s multi_ack_detailed side-band-64k ofs-delta agent=git/test\n", head)) + "0000" + pktLine("done\n")
	status, contentType, answer, err := h.chunkedPost("read-chunked", "upload-pack", body)
	if err != nil {
		t.Fatalf("chunked upload-pack request failed: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("chunked upload-pack status = %d: %s", status, answer)
	}
	if !strings.HasPrefix(contentType, "application/x-git-upload-pack-result") {
		t.Fatalf("chunked upload-pack Content-Type = %q", contentType)
	}
	if !strings.Contains(answer, "NAK") {
		t.Fatalf("chunked upload-pack answer has no NAK: %q", answer)
	}
	if files := h.bufferedFiles(); len(files) != 0 {
		t.Fatalf("buffered files remained after the read: %v", files)
	}
	status, _, answer, err = h.chunkedPost("no-such-execution", "upload-pack", body)
	if err != nil {
		t.Fatalf("unauthorized chunked upload-pack request failed: %v", err)
	}
	if status != http.StatusForbidden {
		t.Fatalf("unauthorized chunked upload-pack status = %d: %s, want 403", status, answer)
	}
	if files := h.bufferedFiles(); len(files) != 0 {
		t.Fatalf("unauthorized read buffered a body: %v", files)
	}
}

// A buffered body over the configured limit is refused with 413 and leaves neither a temporary
// file nor a written ref.
func TestOversizeUnknownLengthBodyIsRejected(t *testing.T) {
	h := newHarness(t)
	ref := h.grant("deliver-oversize")
	dir, _ := h.checkout(1)
	h.commitIncompressible(dir, "bundle.bin", 1536<<10)
	h.service.bodies.limit = 256 << 10
	out, err := h.pushChunked(dir, "deliver-oversize", h.url(), "HEAD:"+ref)
	if err == nil || !strings.Contains(out, "413") {
		t.Fatalf("oversize push = err %v: %s, want HTTP 413", err, out)
	}
	if got := h.remoteRef(ref); got != "" {
		t.Fatalf("oversize push wrote %s = %s", ref, got)
	}
	h.waitForBufferedFilesGone()
	if len(h.service.bodies.slots) != 0 {
		t.Fatalf("oversize push leaked a buffer slot: %d in use", len(h.service.bodies.slots))
	}
}

// Closing the connection in the middle of an unknown-length body removes the temporary file and
// releases its slot, so the next large push succeeds.
func TestInterruptedUnknownLengthBodyReleasesBufferedResources(t *testing.T) {
	h := newHarness(t)
	h.grant("deliver-interrupted")
	conn := h.rawChunkedPost("deliver-interrupted", "receive-pack", []byte("partial request body"))
	t.Cleanup(func() { _ = conn.Close() })
	h.waitForBufferedFiles()
	if len(h.service.bodies.slots) != 1 {
		t.Fatalf("buffered slots in use = %d, want 1", len(h.service.bodies.slots))
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	h.waitForBufferedFilesGone()
	waitFor(t, func() bool { return len(h.service.bodies.slots) == 0 }, "interrupted body leaked a buffer slot")
	// The server is still healthy and buffers a fresh large push after the interruption.
	dir, _ := h.checkout(1)
	head := h.commitIncompressible(dir, "bundle.bin", 1536<<10)
	next := h.grant("deliver-after")
	out, err := h.pushChunked(dir, "deliver-after", h.url(), "HEAD:"+next)
	if err != nil {
		t.Fatalf("large push after interruption failed: %v\n%s", err, out)
	}
	if got := h.remoteRef(next); got != head {
		t.Fatalf("delivery ref = %q, want %q", got, head)
	}
}

// When every buffering slot is in use another unknown-length push is answered 503 at once; after a
// slot is released the same push succeeds.
func TestBufferedBodyConcurrencyIsBounded(t *testing.T) {
	h := newHarness(t)
	h.service.bodies.slots = make(chan struct{}, 1)
	h.grant("deliver-occupied")
	conn := h.rawChunkedPost("deliver-occupied", "receive-pack", []byte("occupied body"))
	t.Cleanup(func() { _ = conn.Close() })
	h.waitForBufferedFiles()
	dir, _ := h.checkout(1)
	head := h.commitIncompressible(dir, "bundle.bin", 1536<<10)
	ref := h.grant("deliver-second")
	out, err := h.pushChunked(dir, "deliver-second", h.url(), "HEAD:"+ref)
	if err == nil || !strings.Contains(out, "503") {
		t.Fatalf("push with no buffer capacity = err %v: %s, want HTTP 503", err, out)
	}
	if got := h.remoteRef(ref); got != "" {
		t.Fatalf("push without a buffer slot wrote %s = %s", ref, got)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	h.waitForBufferedFilesGone()
	waitFor(t, func() bool { return len(h.service.bodies.slots) == 0 }, "closed body leaked a buffer slot")
	out, err = h.pushChunked(dir, "deliver-second", h.url(), "HEAD:"+ref)
	if err != nil {
		t.Fatalf("push after capacity returned failed: %v\n%s", err, out)
	}
	if got := h.remoteRef(ref); got != head {
		t.Fatalf("delivery ref = %q, want %q", got, head)
	}
}

// An HTTP/2 body without a declared length is streamed to http-backend exactly as before: it is
// never buffered, so the buffering limit and slots do not apply to it.
func TestHTTP2UnknownLengthBodyStreamsWithoutBuffering(t *testing.T) {
	h := newHarness(t)
	// A limit far below the push: buffering this body would answer 413.
	h.service.bodies.limit = 256 << 10
	observed, logs := observer.New(zapcore.InfoLevel)
	h.service.options.Logger = zap.New(observed)
	repoTLS, err := h.config.RepositoryTLS()
	if err != nil {
		t.Fatal(err)
	}
	h2 := httptest.NewUnstartedServer(http.HandlerFunc(h.service.RepositoryHandler))
	h2.TLS = repoTLS
	h2.EnableHTTP2 = true
	h2.StartTLS()
	t.Cleanup(h2.Close)
	ref := h.grant("deliver-h2")
	dir, _ := h.checkout(1)
	head := h.commitIncompressible(dir, "bundle.bin", 1536<<10)
	url := h2.URL + "/" + h.tenant + "/" + h.project + ".git"
	out, err := h.git(dir, h.sandbox, "deliver-h2", "-c", "http.version=HTTP/2", "push", "--porcelain", url, "HEAD:"+ref)
	if err != nil {
		t.Fatalf("HTTP/2 push failed: %v\n%s", err, out)
	}
	if got := h.remoteRef(ref); got != head {
		t.Fatalf("delivery ref = %q, want %q", got, head)
	}
	if files := h.bufferedFiles(); len(files) != 0 {
		t.Fatalf("HTTP/2 push buffered a body: %v", files)
	}
	if len(h.service.bodies.slots) != 0 {
		t.Fatalf("HTTP/2 push took a buffer slot: %d in use", len(h.service.bodies.slots))
	}
	// The request record says which path it took, which is what a field diagnosis reads.
	entries := logs.FilterMessage("git repository request").All()
	if len(entries) == 0 {
		t.Fatal("the push left no request record")
	}
	unknown := 0
	for _, entry := range entries {
		fields := entry.ContextMap()
		if fields["proto"] != "HTTP/2.0" || fields["chunked"] != false || fields["endpoint"] != "git-receive-pack" {
			t.Fatalf("request record = %v, want HTTP/2.0, not chunked, git-receive-pack", fields)
		}
		if fields["contentLength"] == int64(-1) {
			unknown++
		}
	}
	if unknown == 0 {
		t.Fatalf("no HTTP/2 request carried a body of unknown length: %v", entries)
	}
}

// A buffered body reaches http-backend with a known CONTENT_LENGTH, the bytes the client sent and
// no transfer encoding; without the length the CGI child would run http-backend without one.
func TestBufferedChunkedBodyReachesCGIWithKnownLength(t *testing.T) {
	h := newHarness(t)
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h.service.options.GitProgram = program
	record := filepath.Join(t.TempDir(), "cgi.json")
	h.grant("deliver-recorded")
	body := strings.Repeat("recorded request body ", 1024)
	status, _, answer, err := h.chunkedPost("deliver-recorded", "receive-pack", body, [2]string{cgiRecordHeader, record})
	if err != nil {
		t.Fatalf("recorded chunked request failed: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("recorded chunked request status = %d: %s", status, answer)
	}
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("the CGI child recorded nothing: %v", err)
	}
	var got struct {
		ContentLength    string
		TransferEncoding string
		ContentType      string
		RequestMethod    string
		PathInfo         string
		Stdin            []byte
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.ContentLength != strconv.Itoa(len(body)) {
		t.Fatalf("CONTENT_LENGTH = %q, want %d", got.ContentLength, len(body))
	}
	if got.TransferEncoding != "" {
		t.Fatalf("HTTP_TRANSFER_ENCODING = %q, want none", got.TransferEncoding)
	}
	if string(got.Stdin) != body {
		t.Fatalf("stdin carried %d bytes, want the %d the client sent", len(got.Stdin), len(body))
	}
	if got.RequestMethod != http.MethodPost || !strings.HasSuffix(got.PathInfo, "/git-receive-pack") {
		t.Fatalf("CGI request = %s %s, want POST .../git-receive-pack", got.RequestMethod, got.PathInfo)
	}
	if files := h.bufferedFiles(); len(files) != 0 {
		t.Fatalf("buffered files remained after the request: %v", files)
	}
}
