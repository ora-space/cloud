package desktoprelease

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Release notes travel in the update manifest's ora_release_notes field, the same object the
// desktop build writes into latest.json:
//
//	{"schema": 1, "versions": [{"version", "date", "entries": [{"category", "zh-CN", "en-US"}]}]}
//
// Installed desktops hide every note when any part breaks their rules, so the server enforces the
// same rules at registration: an admin learns of a bad note now, not from desktops showing none.

const (
	notesSchema      = 1
	maxNoteVersions  = 10
	maxNoteEntries   = 50
	maxNoteTextRunes = 500
)

var noteCategories = map[string]bool{"important": true, "feature": true, "improvement": true, "fix": true}

// ReleaseNotes is the ora_release_notes object.
type ReleaseNotes struct {
	Schema   int           `json:"schema"`
	Versions []VersionNote `json:"versions"`
}

// VersionNote is the notes of one stable version.
type VersionNote struct {
	Version string      `json:"version"`
	Date    string      `json:"date"`
	Entries []NoteEntry `json:"entries"`
}

// NoteEntry is one change in both interface languages.
type NoteEntry struct {
	Category string `json:"category"`
	ZhCN     string `json:"zh-CN"`
	EnUS     string `json:"en-US"`
}

// ReleaseError is an invalid release; Field names the first offending field. It matches
// ErrInvalidRelease.
type ReleaseError struct{ Field string }

func (e *ReleaseError) Error() string { return "invalid release " + e.Field }

// Is makes errors.Is(e, ErrInvalidRelease) hold.
func (e *ReleaseError) Is(target error) bool { return target == ErrInvalidRelease }

func invalid(field string) error { return &ReleaseError{Field: field} }

// StableVersion drops the prerelease suffix: prereleases share their stable version's notes.
func StableVersion(v string) string {
	stable, _, _ := strings.Cut(v, "-")
	return stable
}

// NormalizeNotes validates raw as the notes of a release of version and returns them re-encoded
// with only the known fields; null or absent means no notes and returns nil.
func NormalizeNotes(raw json.RawMessage, version string) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	// encoding/json turns a lone UTF-16 surrogate escape into U+FFFD, which would hide it; a desktop's
	// parser rejects the whole manifest for one, so it is refused here before decoding.
	if !utf8.Valid(raw) || hasLoneSurrogate(raw) {
		return nil, invalid("releaseNotes")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var notes ReleaseNotes
	if d.Decode(&notes) != nil || d.Decode(&struct{}{}) != io.EOF {
		return nil, invalid("releaseNotes")
	}
	if notes.Schema != notesSchema {
		return nil, invalid("releaseNotes.schema")
	}
	if len(notes.Versions) == 0 || len(notes.Versions) > maxNoteVersions {
		return nil, invalid("releaseNotes.versions")
	}
	seen := map[string]bool{}
	for i, v := range notes.Versions {
		at := fmt.Sprintf("releaseNotes.versions[%d]", i)
		if !ValidVersion(v.Version) || StableVersion(v.Version) != v.Version {
			return nil, invalid(at + ".version")
		}
		if seen[v.Version] {
			return nil, invalid(at + ".version")
		}
		seen[v.Version] = true
		if !calendarDate(v.Date) {
			return nil, invalid(at + ".date")
		}
		if len(v.Entries) == 0 || len(v.Entries) > maxNoteEntries {
			return nil, invalid(at + ".entries")
		}
		for j, entry := range v.Entries {
			field := at + ".entries[" + strconv.Itoa(j) + "]"
			if !noteCategories[entry.Category] {
				return nil, invalid(field + ".category")
			}
			if !plainNoteText(entry.ZhCN) {
				return nil, invalid(field + ".zh-CN")
			}
			if !plainNoteText(entry.EnUS) {
				return nil, invalid(field + ".en-US")
			}
		}
	}
	if !seen[StableVersion(version)] {
		return nil, invalid("releaseNotes.versions")
	}
	out, e := json.Marshal(notes)
	if e != nil {
		return nil, invalid("releaseNotes")
	}
	return out, nil
}

// calendarDate accepts an existing YYYY-MM-DD date.
func calendarDate(s string) bool {
	if len(s) != 10 {
		return false
	}
	t, e := time.Parse("2006-01-02", s)
	return e == nil && t.Format("2006-01-02") == s
}

// plainNoteText rejects blank text (U+FEFF counts as blank), text over the length limit, and
// characters that could hide or reorder what the text says.
func plainNoteText(s string) bool {
	if utf8.RuneCountInString(s) > maxNoteTextRunes ||
		strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' }) == "" {
		return false
	}
	for _, r := range s {
		switch {
		case unicode.IsControl(r), r == '\u061C', r == '\u200E', r == '\u200F',
			r >= '\u2028' && r <= '\u202E', r >= '\u2066' && r <= '\u2069':
			return false
		}
	}
	return true
}

// hasLoneSurrogate reports whether a JSON text has a \uD800–\uDFFF escape that is not a high
// surrogate immediately followed by a low one.
func hasLoneSurrogate(raw []byte) bool {
	escape := func(i int) (rune, bool) {
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0, false
		}
		n, e := strconv.ParseUint(string(raw[i+2:i+6]), 16, 32)
		return rune(n), e == nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		r, ok := escape(i)
		if !ok {
			i++ // any other escape is two bytes; skipping keeps "\\u" from reading as an escape
			continue
		}
		switch {
		case r >= 0xD800 && r <= 0xDBFF:
			low, ok := escape(i + 6)
			if !ok || low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 11
		case r >= 0xDC00 && r <= 0xDFFF:
			return true
		default:
			i += 5
		}
	}
	return false
}
