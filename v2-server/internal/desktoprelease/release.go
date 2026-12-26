// Package desktoprelease holds the rules for distributing Ora desktop updates from v2-server:
// release and package formats, the download quota that limits concurrent downloads, the storage
// that holds installers, and the presigned links an external admin tool uploads them through.
// It knows neither HTTP nor SQL; internal/store keeps the state and internal/server serves it.
package desktoprelease

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Version strings are semantic versions without build metadata, the form desktop tags use.
var versionPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

// ValidVersion reports whether v is a release version.
func ValidVersion(v string) bool { return len(v) <= 64 && versionPattern.MatchString(v) }

// A target names one platform the way the updater does: "<os>-<arch>", e.g. windows-x86_64.
var targetPattern = regexp.MustCompile(`^[a-z0-9_]{1,32}-[a-z0-9_]{1,32}$`)

// ValidTarget reports whether t is a platform key.
func ValidTarget(t string) bool { return targetPattern.MatchString(t) }

var (
	commitPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// An install id is the random id a desktop generates for itself; it names no person.
	installPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// ValidInstall reports whether id can be an install id.
func ValidInstall(id string) bool { return installPattern.MatchString(id) }

// ValidSHA256 reports whether s is a lowercase hex SHA-256 digest.
func ValidSHA256(s string) bool { return sha256Pattern.MatchString(s) }

// Package is one platform's installer of a release. Key is where the installer lives in the
// private bucket; desktops download it through the server, which signs a short-lived link.
type Package struct {
	Key string `json:"key"`
	// Signature is the content of the updater's .sig file; desktops refuse to install without it.
	Signature string `json:"signature"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
}

// ErrInvalidRelease reports a release whose version, key or signature is malformed.
var ErrInvalidRelease = errors.New("invalid release")

const (
	maxSignature    = 4096
	maxKey          = 512
	maxReleaseNotes = 128 << 10
	maxPackages     = 16
)

// Validate checks one package's format for version under the storage prefix. The server never
// downloads the installer or verifies the signature; the admin tool does both before registering,
// and the desktop again before installing.
func (p Package) Validate(prefix, version string) error {
	if !ValidPackageKey(prefix, version, p.Key) || p.Signature == "" || len(p.Signature) > maxSignature ||
		strings.TrimSpace(p.Signature) != p.Signature || !ValidSHA256(p.SHA256) || p.Size <= 0 {
		return ErrInvalidRelease
	}
	return nil
}

// keyPattern is an object key of plain path segments; no empty, "." or ".." segment.
var keyPattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)

// ValidKey reports whether key is a plain object key under prefix.
func ValidKey(prefix, key string) bool {
	if len(key) > maxKey || !keyPattern.MatchString(key) || strings.Contains(key, "..") {
		return false
	}
	return prefix == "" || strings.HasPrefix(key, prefix+"/")
}

// ValidPackageKey reports whether key is an installer of version under prefix:
// <prefix>/<version>/…/<installer file>.
func ValidPackageKey(prefix, version, key string) bool {
	dir := joinKey(prefix, version) + "/"
	if !ValidKey(prefix, key) || !strings.HasPrefix(key, dir) {
		return false
	}
	rest := key[len(dir):]
	return ValidInstaller(rest[strings.LastIndexByte(rest, '/')+1:], version)
}

// Release is what an admin registers: a version and its packages.
type Release struct {
	Version string `json:"version"`
	// Commit is the source commit the packages were built from; absent for imported packages.
	Commit       string             `json:"commit,omitempty"`
	ReleaseNotes json.RawMessage    `json:"releaseNotes"`
	Packages     map[string]Package `json:"packages"`
}

// emptyNotes is the release notes document of a release registered without notes.
var emptyNotes = json.RawMessage(`{"schema":1,"versions":[]}`)

// Normalize validates r against the storage prefix its packages must be under and fills absent
// release notes, returning ErrInvalidRelease when a field is malformed.
func (r *Release) Normalize(prefix string) error {
	if !ValidVersion(r.Version) || (r.Commit != "" && !commitPattern.MatchString(r.Commit)) {
		return ErrInvalidRelease
	}
	notes, e := normalizeNotes(r.ReleaseNotes)
	if e != nil {
		return e
	}
	r.ReleaseNotes = notes
	if len(r.Packages) == 0 || len(r.Packages) > maxPackages {
		return ErrInvalidRelease
	}
	for target, p := range r.Packages {
		if !ValidTarget(target) || p.Validate(prefix, r.Version) != nil {
			return ErrInvalidRelease
		}
	}
	return nil
}

// normalizeNotes accepts a JSON object of bounded size; null or absent becomes the empty document.
func normalizeNotes(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return emptyNotes, nil
	}
	if len(raw) > maxReleaseNotes {
		return nil, ErrInvalidRelease
	}
	var v map[string]json.RawMessage
	if json.Unmarshal(raw, &v) != nil || v == nil {
		return nil, ErrInvalidRelease
	}
	return raw, nil
}

// ErrReleaseLocked reports a change a release that has ever been active cannot take: it cannot be
// deleted and its path takes no more uploads, so the bytes a desktop installed stay the bytes the
// release names.
var ErrReleaseLocked = errors.New("release locked")

// CompareVersions orders two valid versions by semantic-version precedence.
func CompareVersions(a, b string) int {
	am, ap, _ := strings.Cut(a, "-")
	bm, bp, _ := strings.Cut(b, "-")
	as, bs := strings.Split(am, "."), strings.Split(bm, ".")
	for i := 0; i < 3; i++ {
		x, y := atoi(at(as, i)), atoi(at(bs, i))
		if x != y {
			return cmp(x, y)
		}
	}
	switch {
	case ap == bp:
		return 0
	case ap == "":
		return 1
	case bp == "":
		return -1
	}
	p, q := strings.Split(ap, "."), strings.Split(bp, ".")
	for i := 0; i < len(p) || i < len(q); i++ {
		if i >= len(p) {
			return -1
		}
		if i >= len(q) {
			return 1
		}
		if p[i] == q[i] {
			continue
		}
		pn, pe := strconv.ParseUint(p[i], 10, 64)
		qn, qe := strconv.ParseUint(q[i], 10, 64)
		switch {
		case pe == nil && qe == nil:
			return cmp(pn, qn)
		case pe == nil:
			return -1
		case qe == nil:
			return 1
		}
		return strings.Compare(p[i], q[i])
	}
	return 0
}

func at(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return "0"
}

func atoi(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}

func cmp[T uint64 | int](a, b T) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// installerPattern accepts the installer files desktop packaging produces, named after the
// version: Ora_<version>_x64-setup.exe and the like.
var installerPattern = regexp.MustCompile(`^Ora_(.+?)_[0-9A-Za-z_.-]{1,64}\.(exe|msi|dmg|AppImage|deb|rpm|zip|tar\.gz)$`)

// ValidInstaller reports whether file is an installer name for version.
func ValidInstaller(file, version string) bool {
	m := installerPattern.FindStringSubmatch(file)
	return m != nil && m[1] == version && !strings.Contains(file, "..")
}

// ObjectKey is where an installer lives in the bucket: <prefix>/<version>/<sha256[:12]>/<file>.
// The admin tool cannot choose it, so an upload link names only that version's path, and a
// rebuilt package with the same name never overwrites the bytes a release already names.
func ObjectKey(prefix, version, sha256, file string) string {
	return joinKey(prefix, version, sha256[:12], file)
}

func joinKey(parts ...string) string {
	kept := parts[:0:0]
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "/")
}

// TargetName formats a desktop's target and arch query parameters as a platform key.
func TargetName(target, arch string) (string, error) {
	t := target + "-" + arch
	if !ValidTarget(t) {
		return "", fmt.Errorf("invalid target %q", t)
	}
	return t, nil
}
