package gitserver

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	// maxBufferedRequestBody bounds one chunked request body buffered for git http-backend. Git
	// streams a push larger than its client-side buffer (http.postBuffer, 1 MiB by default) with
	// Transfer-Encoding: chunked over HTTP/1.1, and Go's CGI handler refuses such a request with
	// 400. Buffering the whole body gives http-backend a CONTENT_LENGTH; this cap bounds the file.
	maxBufferedRequestBody int64 = 256 << 20
	// maxConcurrentBufferedRequests bounds how many chunked bodies are buffered at once, so
	// the temporary files use at most maxConcurrentBufferedRequests * maxBufferedRequestBody bytes.
	maxConcurrentBufferedRequests = 4
	// bufferedBodyIdleTimeout bounds how long a buffered body may make no progress. The Node's
	// delivery push runs with http.lowSpeedLimit=1024 and http.lowSpeedTime=60, so Git itself
	// abandons a transfer that is this idle.
	bufferedBodyIdleTimeout = time.Minute
	// bufferedBodyTimeout bounds one whole buffering, so a client that keeps trickling bytes
	// cannot hold a slot forever. The Node kills a delivery push attempt after 30 minutes, so a
	// buffering that outlives that only keeps capacity away from other tenants.
	bufferedBodyTimeout = 30 * time.Minute
)

// errReadDeadlineUnsupported reports that this connection cannot bound reads, so buffering it
// cannot be bounded either; the request is refused instead of holding a slot without a deadline.
var errReadDeadlineUnsupported = errors.New("git server cannot bound buffered request body reads")

// bodyWriteError marks a failure to store the buffered body. It is the server's storage failing,
// not the client's request, so it is answered 503 rather than 400.
type bodyWriteError struct{ err error }

func (e *bodyWriteError) Error() string { return e.err.Error() }
func (e *bodyWriteError) Unwrap() error { return e.err }

// bufferedRequestBodies owns the private directory and concurrency slots for chunked request
// bodies. Each buffered body is a private temporary file removed when the request ends, is
// interrupted, times out or fails; the directory goes away with the server runtime.
type bufferedRequestBodies struct {
	dir   string
	slots chan struct{}
	limit int64
	// idle and total bound one buffering: no progress for idle, and the whole transfer in total.
	idle, total time.Duration
}

// newBufferedRequestBodies creates the request directory inside the server's private runtime.
func newBufferedRequestBodies(runtime string) (*bufferedRequestBodies, error) {
	dir := filepath.Join(runtime, "requests")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	return &bufferedRequestBodies{
		dir:   dir,
		slots: make(chan struct{}, maxConcurrentBufferedRequests),
		limit: maxBufferedRequestBody,
		idle:  bufferedBodyIdleTimeout,
		total: bufferedBodyTimeout,
	}, nil
}

// bufferedRequestBody is one request body copied into a private file with a known length.
type bufferedRequestBody struct {
	bodies *bufferedRequestBodies
	file   *os.File
	size   int64
}

// release closes and removes the temporary file and returns its concurrency slot.
func (b *bufferedRequestBody) release() {
	_ = b.file.Close()
	_ = os.Remove(b.file.Name()) //nolint:gosec // G703: the name is the one os.CreateTemp made in the server's private directory; no request input reaches it.
	<-b.bodies.slots
}

// chunkedBody reports whether net/http/cgi would refuse this request body: it answers 400 for an
// HTTP/1.1 chunked request. Any other body without a declared length (HTTP/2) streams through to
// http-backend on stdin, which is how such a request already succeeds.
func chunkedBody(r *http.Request) bool {
	return len(r.TransferEncoding) > 0 && r.TransferEncoding[0] == "chunked"
}

// buffer copies a chunked request body into a temporary file so that git http-backend receives a
// known CONTENT_LENGTH. It reports whether the body was buffered; on failure it has already
// answered the request (413 for a body over the limit, 408 for a body that stops arriving, 503 for
// exhausted capacity or storage failure, 400 for a malformed transfer) and released every resource
// it acquired.
func (b *bufferedRequestBodies) buffer(w http.ResponseWriter, r *http.Request) (*bufferedRequestBody, bool) {
	select {
	case b.slots <- struct{}{}:
	default:
		writeError(w, http.StatusServiceUnavailable, "git_service_unavailable")
		return nil, false
	}
	file, err := os.CreateTemp(b.dir, "body-*")
	if err != nil {
		<-b.slots
		writeError(w, http.StatusServiceUnavailable, "git_service_unavailable")
		return nil, false
	}
	body := &bufferedRequestBody{bodies: b, file: file}
	size, err := b.copy(w, r, file)
	if err == nil {
		var seekErr error
		if _, seekErr = file.Seek(0, io.SeekStart); seekErr == nil {
			body.size = size
			return body, true
		}
		err = &bodyWriteError{err: seekErr}
	}
	body.release()
	if status, code, ok := bufferedBodyAnswer(err, r.Context().Err() != nil); ok {
		writeError(w, status, code)
	}
	return nil, false
}

// copy writes the request body into dst while the client keeps making progress: it reads under a
// deadline that moves with every read and never beyond the whole-transfer bound. It reports how
// many bytes reached dst; a read failure, a write failure and an exhausted limit stay
// distinguishable by the returned error.
func (b *bufferedRequestBodies) copy(w http.ResponseWriter, r *http.Request, dst io.Writer) (int64, error) {
	source := http.MaxBytesReader(w, r.Body, b.limit)
	controller := http.NewResponseController(w)
	stop := time.Now().Add(b.total)
	buffer := make([]byte, 64*1024)
	var size int64
	for {
		if err := controller.SetReadDeadline(earliest(time.Now().Add(b.idle), stop)); err != nil {
			return size, fmt.Errorf("%w: %v", errReadDeadlineUnsupported, err)
		}
		n, readErr := source.Read(buffer)
		if n > 0 {
			written, writeErr := dst.Write(buffer[:n])
			size += int64(written)
			if writeErr != nil {
				return size, &bodyWriteError{err: writeErr}
			}
			if written != n {
				return size, &bodyWriteError{err: io.ErrShortWrite}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return size, nil
			}
			return size, readErr
		}
	}
}

// bufferedBodyAnswer maps a buffering failure to the status and code the client sees; ok is false
// when the client is already gone and no answer can be written.
func bufferedBodyAnswer(err error, clientGone bool) (status int, code string, ok bool) {
	var tooLarge *http.MaxBytesError
	var writeErr *bodyWriteError
	switch {
	case errors.As(err, &tooLarge):
		return http.StatusRequestEntityTooLarge, "git_request_too_large", true
	case errors.As(err, &writeErr), errors.Is(err, errReadDeadlineUnsupported):
		return http.StatusServiceUnavailable, "git_service_unavailable", true
	case timedOut(err):
		return http.StatusRequestTimeout, "git_request_timeout", true
	case clientGone:
		return 0, "", false
	default:
		return http.StatusBadRequest, "git_request_unreadable", true
	}
}

// timedOut reports whether err is the read deadline of this connection firing.
func timedOut(err error) bool {
	var netErr net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

// earliest returns the earlier of two instants.
func earliest(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}
