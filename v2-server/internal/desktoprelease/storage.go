package desktoprelease

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// UploadExpiry is how long a presigned link stays valid.
const UploadExpiry = 15 * time.Minute

// Storage is the S3 bucket installers are uploaded to and downloaded from. The secret key never
// leaves the server: the admin tool gets presigned links instead.
type Storage struct {
	Endpoint string
	Bucket   string
	Region   string
	Prefix   string
	// PathStyle puts the bucket in the path (https://host/bucket/key) instead of the host name.
	PathStyle bool
	// PublicBase is the download address prefix when desktops reach the objects elsewhere than
	// Endpoint (a CDN or another host name); empty means Endpoint.
	PublicBase string
	AccessKey  string
	SecretKey  string
}

// StorageError names the first malformed storage field.
type StorageError struct{ Field string }

func (e *StorageError) Error() string { return "invalid storage " + e.Field }

var (
	bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	regionPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,63}$`)
	prefixPattern = regexp.MustCompile(`^[\w.-]+(/[\w.-]+)*$`)
)

// Normalize trims s, applies defaults (region us-east-1) and checks every field, returning a
// *StorageError naming the first malformed one.
func (s *Storage) Normalize() error {
	s.Endpoint = strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")
	s.Bucket = strings.TrimSpace(s.Bucket)
	s.Region = strings.TrimSpace(s.Region)
	if s.Region == "" {
		s.Region = "us-east-1"
	}
	s.Prefix = strings.Trim(strings.TrimSpace(s.Prefix), "/")
	s.PublicBase = strings.TrimRight(strings.TrimSpace(s.PublicBase), "/")
	s.AccessKey = strings.TrimSpace(s.AccessKey)
	switch {
	case !baseURL(s.Endpoint):
		return &StorageError{"endpoint"}
	case !bucketPattern.MatchString(s.Bucket):
		return &StorageError{"bucket"}
	case !regionPattern.MatchString(s.Region):
		return &StorageError{"region"}
	case s.Prefix != "" && (len(s.Prefix) > 200 || !prefixPattern.MatchString(s.Prefix)):
		return &StorageError{"prefix"}
	case s.PublicBase != "" && !baseURL(s.PublicBase):
		return &StorageError{"publicBase"}
	case s.AccessKey == "" || len(s.AccessKey) > 256:
		return &StorageError{"accessKey"}
	case s.SecretKey == "" || len(s.SecretKey) > 256:
		return &StorageError{"secretKey"}
	}
	return nil
}

// baseURL accepts an http(s) address without credentials, query or fragment.
func baseURL(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil &&
		u.RawQuery == "" && u.Fragment == "" && !strings.HasSuffix(raw, "?")
}

// AccessKeyHint shows the last four characters of the access key, so a reader can tell which key
// is configured without seeing it.
func (s Storage) AccessKeyHint() string {
	k := s.AccessKey
	if len(k) > 4 {
		k = k[len(k)-4:]
	}
	return "…" + k
}

// escapeKey percent-encodes an object key the way SigV4 canonicalizes a path: every byte but the
// unreserved characters and the slash.
func escapeKey(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		c := key[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || strings.IndexByte("-_.~/", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// ObjectURL is the S3 address of key.
func (s Storage) ObjectURL(key string) string {
	u, _ := url.Parse(s.Endpoint)
	if !s.PathStyle {
		u.Host = s.Bucket + "." + u.Host
	}
	base := strings.TrimRight(u.EscapedPath(), "/")
	if s.PathStyle {
		base += "/" + s.Bucket
	}
	return u.Scheme + "://" + u.Host + base + "/" + escapeKey(key)
}

// PublicURL is the address desktops download key from.
func (s Storage) PublicURL(key string) string {
	if s.PublicBase != "" {
		return s.PublicBase + "/" + escapeKey(key)
	}
	return s.ObjectURL(key)
}

// Presigned is one S3 request signed into its query string: whoever holds the URL can perform
// this one method on this one object until it expires, without the keys.
type Presigned struct {
	Method    string
	URL       string
	ExpiresAt time.Time
}

// Presign signs method on key with SigV4 query parameters. Only the host header is signed and the
// payload is UNSIGNED-PAYLOAD; the admin tool checks the uploaded bytes by downloading them
// without keys afterwards.
func (s Storage) Presign(ctx context.Context, method, key string, expires time.Duration, now time.Time) (Presigned, error) {
	req, e := http.NewRequestWithContext(ctx, method, s.ObjectURL(key), nil)
	if e != nil {
		return Presigned{}, e
	}
	q := req.URL.Query()
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires/time.Second)))
	req.URL.RawQuery = q.Encode()
	signed, _, e := v4.NewSigner().PresignHTTP(ctx, aws.Credentials{AccessKeyID: s.AccessKey, SecretAccessKey: s.SecretKey},
		req, "UNSIGNED-PAYLOAD", "s3", s.Region, now.UTC(), func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	if e != nil {
		return Presigned{}, e
	}
	return Presigned{Method: method, URL: signed, ExpiresAt: now.UTC().Add(expires).Truncate(time.Second)}, nil
}

// ProbeKey is a fresh key for a connection test object under the prefix.
func (s Storage) ProbeKey() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return joinKey(s.Prefix, "connection-test-"+hex.EncodeToString(b[:])+".txt")
}

// ProbeError says, in words for the admin, why the storage test failed. It never carries a
// signed URL or a key.
type ProbeError struct{ Reason string }

func (e *ProbeError) Error() string { return e.Reason }

// Probe proves the storage works before it is saved: it uploads a small object with a presigned
// link, reads it back without keys from the public address (what a desktop does), and deletes it.
// The object is deleted even when reading it back fails.
func (s Storage) Probe(ctx context.Context, client *http.Client, now time.Time) error {
	key := s.ProbeKey()
	body := "ora server connection test " + now.UTC().Format(time.RFC3339Nano)
	send := func(step, method, target string, payload string) (*http.Response, error) {
		var reader io.Reader
		if payload != "" {
			reader = strings.NewReader(payload)
		}
		req, e := http.NewRequestWithContext(ctx, method, target, reader)
		if e != nil {
			return nil, &ProbeError{fmt.Sprintf("%s时地址不对", step)}
		}
		if payload != "" {
			req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		}
		res, e := client.Do(req)
		if e != nil {
			// url.Error repeats the presigned URL; keep only the cause.
			var ue *url.Error
			if errors.As(e, &ue) {
				e = ue.Err
			}
			return nil, &ProbeError{fmt.Sprintf("%s时连不上：%v", step, e)}
		}
		return res, nil
	}
	signedDo := func(step, method, payload string) error {
		p, e := s.Presign(ctx, method, key, UploadExpiry, now)
		if e != nil {
			return &ProbeError{step + "时签名失败"}
		}
		res, e := send(step, method, p.URL, payload)
		if e != nil {
			return e
		}
		defer res.Body.Close()
		if res.StatusCode/100 != 2 {
			return &ProbeError{fmt.Sprintf("%s失败（%s）", step, s3Code(res))}
		}
		return nil
	}
	if e := signedDo("上传测试文件", http.MethodPut, body); e != nil {
		return e
	}
	readErr := func() error {
		res, e := send("不带密钥读回", http.MethodGet, s.PublicURL(key), "")
		if e != nil {
			return e
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return &ProbeError{fmt.Sprintf("不带密钥读回失败（%s），请检查桶是否允许公开读取和下载地址前缀", s3Code(res))}
		}
		got, e := io.ReadAll(io.LimitReader(res.Body, 4096))
		if e != nil || !bytes.Equal(got, []byte(body)) {
			return &ProbeError{"读回的内容不一样，请检查下载地址前缀"}
		}
		return nil
	}()
	deleteErr := signedDo("删除测试文件", http.MethodDelete, "")
	if readErr != nil {
		return readErr
	}
	return deleteErr
}

var s3CodePattern = regexp.MustCompile(`<Code>([^<]{1,64})</Code>`)

// s3Code is the S3 error code of a failed response, or its status.
func s3Code(res *http.Response) string {
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
	if m := s3CodePattern.FindSubmatch(raw); m != nil {
		return string(m[1])
	}
	return strconv.Itoa(res.StatusCode)
}
