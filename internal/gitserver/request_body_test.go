package gitserver

import (
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wanglongan587/cloud/internal/core"
)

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
func (h *harness) chunkedPost(execution, service, body string) (int, string, string, error) {
	h.t.Helper()
	request, err := http.NewRequest(http.MethodPost, h.url()+"/git-"+service, struct{ io.Reader }{strings.NewReader(body)})
	if err != nil {
		h.t.Fatal(err)
	}
	request.TransferEncoding = []string{"chunked"}
	request.Header.Set("Content-Type", "application/x-git-"+service+"-request")
	request.Header.Set("Accept", "application/x-git-"+service+"-result")
	request.Header.Set(ExecutionHeader, execution)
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
