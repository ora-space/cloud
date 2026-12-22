package gitserver

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
)

const (
	// maxBufferedRequestBody bounds one unknown-length request body buffered for git http-backend.
	// Git streams a push larger than its client-side buffer (http.postBuffer, 1 MiB by default)
	// without a Content-Length, and Go's CGI handler rejects HTTP/1.1 chunked requests outright.
	// Buffering the whole body gives http-backend a CONTENT_LENGTH; this cap bounds the temp file.
	maxBufferedRequestBody int64 = 256 << 20
	// maxConcurrentBufferedRequests bounds how many unknown-length bodies are buffered at once, so
	// the temporary files use at most maxConcurrentBufferedRequests * maxBufferedRequestBody bytes.
	maxConcurrentBufferedRequests = 4
)

// bufferedRequestBodies owns the private directory and concurrency slots for request bodies whose
// length the client did not declare. Each buffered body is a private temporary file removed when the
// request ends, is interrupted or fails; the directory goes away with the server runtime.
type bufferedRequestBodies struct {
	dir   string
	slots chan struct{}
	limit int64
}

// newBufferedRequestBodies creates the request directory inside the server's private runtime.
func newBufferedRequestBodies(runtime string) (*bufferedRequestBodies, error) {
	dir := filepath.Join(runtime, "requests")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	return &bufferedRequestBodies{dir: dir, slots: make(chan struct{}, maxConcurrentBufferedRequests), limit: maxBufferedRequestBody}, nil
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
	_ = os.Remove(b.file.Name())
	<-b.bodies.slots
}

// buffer copies the request body into a temporary file so that git http-backend receives a known
// CONTENT_LENGTH. It reports whether the body was buffered; on failure it has already answered the
// request (413 for a body over the limit, 503 for exhausted capacity or storage failure, 400 for a
// malformed transfer) and released every resource it acquired.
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
	size, copyErr := io.Copy(file, http.MaxBytesReader(w, r.Body, b.limit))
	if copyErr == nil {
		if _, err := file.Seek(0, io.SeekStart); err == nil {
			body.size = size
			return body, true
		}
	}
	body.release()
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(copyErr, &tooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "git_request_too_large")
	case copyErr != nil:
		if r.Context().Err() == nil {
			writeError(w, http.StatusBadRequest, "git_request_unreadable")
		}
	default:
		writeError(w, http.StatusServiceUnavailable, "git_service_unavailable")
	}
	return nil, false
}
