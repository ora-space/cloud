package desktoprelease

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultPrefix is the object key prefix when none is given.
const DefaultPrefix = "desktop"

// LinkExpiry is how long a presigned link stays valid.
const LinkExpiry = 15 * time.Minute

// Storage is the private S3-compatible bucket installers are uploaded to and downloaded from.
// Objects are addressed path style (<endpoint>/<bucket>/<key>) and every request is signed with
// AWS Signature Version 2, the scheme the storage gateway accepts. Nothing in the bucket is
// public: the admin tool and desktops get short-lived presigned links for PUT and GET, and the
// secret key never leaves the server. The gateway refuses presigned DELETE and listing, so the
// server performs those itself with the Authorization header form.
type Storage struct {
	// Endpoint is the gateway's origin, scheme and host only: the signature covers /<bucket>/<key>,
	// so a path in front of the bucket would not verify.
	Endpoint  string
	Bucket    string
	Prefix    string
	AccessKey string
	SecretKey string
}

// StorageError names the first malformed storage field.
type StorageError struct{ Field string }

func (e *StorageError) Error() string { return "invalid storage " + e.Field }

var (
	bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
)

// Normalize trims s and checks every field, returning a *StorageError naming the first malformed
// one.
func (s *Storage) Normalize() error {
	s.Endpoint = strings.TrimRight(strings.TrimSpace(s.Endpoint), "/")
	s.Bucket = strings.TrimSpace(s.Bucket)
	// The prefix is never empty, so signed links and key checks are always confined below it.
	s.Prefix = strings.Trim(strings.TrimSpace(s.Prefix), "/")
	if s.Prefix == "" {
		s.Prefix = DefaultPrefix
	}
	s.AccessKey = strings.TrimSpace(s.AccessKey)
	switch {
	case !originURL(s.Endpoint):
		return &StorageError{"endpoint"}
	case !bucketPattern.MatchString(s.Bucket):
		return &StorageError{"bucket"}
	// The prefix follows the object key segment rules (no segment starting with "." and no "..").
	case len(s.Prefix) > 200 || !keyPattern.MatchString(s.Prefix) || strings.Contains(s.Prefix, ".."):
		return &StorageError{"prefix"}
	case s.AccessKey == "" || len(s.AccessKey) > 256:
		return &StorageError{"accessKey"}
	case s.SecretKey == "" || len(s.SecretKey) > 256:
		return &StorageError{"secretKey"}
	}
	return nil
}

// originURL accepts an https origin without credentials, path, query or fragment. Plain http is
// accepted only for a loopback host (tests and local development): desktops download through a
// redirect from this server and refuse to follow one from https to http, so an http endpoint would
// break every download.
func originURL(raw string) bool {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return false
	}
	return u.Scheme == "https" || (u.Scheme == "http" && loopback(u.Hostname()))
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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

// escapeKey percent-encodes an object key for the request path: every byte but the unreserved
// characters and the slash. The same encoded path is what the signature covers.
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

// resource is the Signature Version 2 CanonicalizedResource of key: /<bucket>/<key>, plus the
// subresource (such as versionId=…) when the request names one.
func (s Storage) resource(key, subresource string) string {
	r := "/" + s.Bucket + "/" + escapeKey(key)
	if subresource != "" {
		r += "?" + subresource
	}
	return r
}

// sign is base64(HMAC-SHA1(secret key, stringToSign)).
func (s Storage) sign(stringToSign string) string {
	mac := hmac.New(sha1.New, []byte(s.SecretKey))
	mac.Write([]byte(stringToSign))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// Presigned is one storage request signed into its query string: whoever holds the URL can
// perform this one method on this one object until it expires, without the keys.
type Presigned struct {
	Method string
	URL    string
	// Headers are the request headers the signature covers; the caller must send exactly these.
	// Links sign an empty Content-Type, so none are needed today.
	Headers   map[string]string
	ExpiresAt time.Time
}

// Presign signs a GET or PUT of key in the Signature Version 2 query form:
// ?AWSAccessKeyId=…&Expires=<unix seconds>&Signature=…, where the string to sign is
// VERB\n\n\n<Expires>\n/<bucket>/<key>. Content-MD5 and Content-Type are signed empty: the
// gateway verifies uploads only that way, whatever Content-Type the request carries.
func (s Storage) Presign(method, key string, expires time.Duration, now time.Time) Presigned {
	at := now.UTC().Add(expires).Truncate(time.Second)
	unix := strconv.FormatInt(at.Unix(), 10)
	signature := s.sign(method + "\n\n\n" + unix + "\n" + s.resource(key, ""))
	query := "AWSAccessKeyId=" + url.QueryEscape(s.AccessKey) + "&Expires=" + unix + "&Signature=" + url.QueryEscape(signature)
	return Presigned{Method: method, URL: s.Endpoint + "/" + s.Bucket + "/" + escapeKey(key) + "?" + query, Headers: map[string]string{}, ExpiresAt: at}
}

// request builds a request signed in the Signature Version 2 Authorization header form:
// Authorization: AWS <access key>:<signature> over VERB\n\n\n<Date>\n<CanonicalizedResource>.
// path is the escaped path after the bucket ("" for the bucket itself). subresource is a name or
// name=value pair: signed as is (Signature Version 2 signs the value unencoded) and sent first in
// the query with the value percent-encoded, since version ids are opaque and may hold + / = &.
// other is sent but not signed.
func (s Storage) request(ctx context.Context, method, path, subresource string, other url.Values, now time.Time) (*http.Request, error) {
	resource := "/" + s.Bucket + "/" + path
	query := subresource
	if name, value, ok := strings.Cut(subresource, "="); ok {
		query = name + "=" + url.QueryEscape(value)
	}
	if subresource != "" {
		resource += "?" + subresource
	}
	if len(other) > 0 {
		if query != "" {
			query += "&"
		}
		query += other.Encode()
	}
	target := s.Endpoint + "/" + s.Bucket + "/" + path
	if query != "" {
		target += "?" + query
	}
	req, e := http.NewRequestWithContext(ctx, method, target, nil)
	if e != nil {
		return nil, e
	}
	date := now.UTC().Format(http.TimeFormat)
	req.Header.Set("Date", date)
	req.Header.Set("Authorization", "AWS "+s.AccessKey+":"+s.sign(method+"\n\n\n"+date+"\n"+resource))
	return req, nil
}

// RequestError is a failed storage request the server made itself; it never carries a key or signature.
type RequestError struct {
	Step string
	// Code is the S3 error code or status, or the transport error when Unreachable.
	Code        string
	Unreachable bool
}

func (e *RequestError) Error() string { return e.Step + " failed (" + e.Code + ")" }

func (s Storage) send(client *http.Client, req *http.Request, step string) (*http.Response, error) {
	res, e := client.Do(req)
	if e != nil {
		// url.Error repeats the request URL; keep only the cause.
		var ue *url.Error
		if errors.As(e, &ue) {
			e = ue.Err
		}
		return nil, &RequestError{Step: step, Code: e.Error(), Unreachable: true}
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close()
		return nil, &RequestError{Step: step, Code: s3Code(res)}
	}
	return res, nil
}

// listVersions is the part of a ListVersionsResult the server reads.
type listVersions struct {
	IsTruncated         bool
	NextKeyMarker       string
	NextVersionIdMarker string
	Versions            []objectVersion `xml:"Version"`
	DeleteMarkers       []objectVersion `xml:"DeleteMarker"`
}

type objectVersion struct {
	Key       string
	VersionId string
}

// maxVersionPages bounds the listing of one key's versions.
const maxVersionPages = 20

// DeleteAllVersions removes key for good from the versioned bucket: it lists the key's versions
// and delete markers and deletes each by version id, so neither old data nor delete markers stay
// behind. A plain DELETE would only add a delete marker.
func (s Storage) DeleteAllVersions(ctx context.Context, client *http.Client, key string, now time.Time) error {
	var found []objectVersion
	marker := url.Values{}
	for page := 0; ; page++ {
		if page == maxVersionPages {
			return &RequestError{Step: "list versions", Code: "too many versions"}
		}
		q := url.Values{"prefix": {key}}
		for k, v := range marker {
			q[k] = v
		}
		req, e := s.request(ctx, http.MethodGet, "", "versions", q, now)
		if e != nil {
			return e
		}
		res, e := s.send(client, req, "list versions")
		if e != nil {
			return e
		}
		var list listVersions
		e = xml.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list)
		res.Body.Close()
		if e != nil {
			return &RequestError{Step: "list versions", Code: "unreadable response"}
		}
		for _, v := range append(list.Versions, list.DeleteMarkers...) {
			// prefix also matches longer keys; only this key's versions are deleted.
			if v.Key == key && v.VersionId != "" {
				found = append(found, v)
			}
		}
		if !list.IsTruncated {
			break
		}
		marker = url.Values{"key-marker": {list.NextKeyMarker}, "version-id-marker": {list.NextVersionIdMarker}}
	}
	for _, v := range found {
		req, e := s.request(ctx, http.MethodDelete, escapeKey(key), "versionId="+v.VersionId, nil, now)
		if e != nil {
			return e
		}
		res, e := s.send(client, req, "delete version")
		if e != nil {
			return e
		}
		res.Body.Close()
	}
	return nil
}

// ProbeDir is where connection test objects go: <prefix>/_probe.
func (s Storage) ProbeDir() string { return joinKey(s.Prefix, "_probe") }

// ProbeKey is a fresh key for a connection test object: <prefix>/_probe/connection-test-<hex>.txt.
func (s Storage) ProbeKey() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return s.ProbeDir() + "/connection-test-" + hex.EncodeToString(b[:]) + ".txt"
}

// ProbeError says, in words for the admin, why the storage test failed. It never carries a
// signed URL or a key.
type ProbeError struct{ Reason string }

func (e *ProbeError) Error() string { return e.Reason }

// Probe proves the storage works before it is saved: it uploads a small object and reads it back
// with the presigned links the admin tool and desktops use, compares the bytes, then deletes every
// version of the object. The object is deleted even when reading it back fails.
func (s Storage) Probe(ctx context.Context, client *http.Client, now time.Time) error {
	key := s.ProbeKey()
	body := "ora server connection test " + now.UTC().Format(time.RFC3339Nano)
	reason := func(step string, e error) error {
		var re *RequestError
		if errors.As(e, &re) {
			if re.Unreachable {
				return &ProbeError{fmt.Sprintf("%s时连不上：%s", step, re.Code)}
			}
			return &ProbeError{fmt.Sprintf("%s失败（%s）", step, re.Code)}
		}
		return &ProbeError{step + "失败"}
	}
	presigned := func(step, method, payload string) (*http.Response, error) {
		p := s.Presign(method, key, LinkExpiry, now)
		var reader io.Reader
		if payload != "" {
			reader = strings.NewReader(payload)
		}
		req, e := http.NewRequestWithContext(ctx, method, p.URL, reader)
		if e != nil {
			return nil, &ProbeError{step + "时地址不对"}
		}
		res, e := s.send(client, req, step)
		if e != nil {
			return nil, reason(step, e)
		}
		return res, nil
	}
	res, e := presigned("上传测试文件", http.MethodPut, body)
	if e != nil {
		return e
	}
	res.Body.Close()
	readErr := func() error {
		res, e := presigned("读回测试文件", http.MethodGet, "")
		if e != nil {
			return e
		}
		defer res.Body.Close()
		got, e := io.ReadAll(io.LimitReader(res.Body, 4096))
		if e != nil || !bytes.Equal(got, []byte(body)) {
			return &ProbeError{"读回的内容和上传的不一样"}
		}
		return nil
	}()
	var deleteErr error
	if e := s.DeleteAllVersions(ctx, client, key, now); e != nil {
		deleteErr = reason("删除测试文件", e)
	}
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
