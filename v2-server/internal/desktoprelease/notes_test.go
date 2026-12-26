package desktoprelease

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func notesJSON(versions ...string) string {
	var parts []string
	for _, v := range versions {
		parts = append(parts, fmt.Sprintf(`{"version":%q,"date":"2026-12-10","entries":[{"category":"fix","zh-CN":"修复","en-US":"Fixed"}]}`, v))
	}
	return `{"schema":1,"versions":[` + strings.Join(parts, ",") + `]}`
}

func TestReleaseNotesFollowTheManifestRules(t *testing.T) {
	got, e := NormalizeNotes(json.RawMessage(notesJSON("0.9.1", "0.9.0")), "0.9.1-rc.1")
	if e != nil || string(got) != notesJSON("0.9.1", "0.9.0") {
		t.Fatalf("valid = %s %v", got, e)
	}
	if got, e := NormalizeNotes(nil, "0.9.1"); got != nil || e != nil {
		t.Fatalf("absent = %s %v", got, e)
	}
	if got, e := NormalizeNotes(json.RawMessage(`null`), "0.9.1"); got != nil || e != nil {
		t.Fatalf("null = %s %v", got, e)
	}

	entry := func(category, zh, en string) string {
		b, _ := json.Marshal(map[string]string{"category": category, "zh-CN": zh, "en-US": en})
		return string(b)
	}
	with := func(entries ...string) string {
		return `{"schema":1,"versions":[{"version":"0.9.1","date":"2026-12-10","entries":[` + strings.Join(entries, ",") + `]}]}`
	}
	many := func(n int) string {
		var e []string
		for i := 0; i < n; i++ {
			e = append(e, entry("fix", "修复", "Fixed"))
		}
		return with(e...)
	}
	elevenVersions := []string{"0.9.1"}
	for i := 0; i < 10; i++ {
		elevenVersions = append(elevenVersions, fmt.Sprintf("0.8.%d", i))
	}
	for name, c := range map[string]struct{ raw, field string }{
		"not an object":         {`[]`, "releaseNotes"},
		"unknown field":         {`{"schema":1,"versions":[],"extra":1}`, "releaseNotes"},
		"schema 2":              {`{"schema":2,"versions":[]}`, "releaseNotes.schema"},
		"no versions":           {`{"schema":1,"versions":[]}`, "releaseNotes.versions"},
		"eleven versions":       {notesJSON(elevenVersions...), "releaseNotes.versions"},
		"missing this version":  {notesJSON("0.9.0"), "releaseNotes.versions"},
		"duplicate version":     {notesJSON("0.9.1", "0.9.1"), "releaseNotes.versions[1].version"},
		"prerelease version":    {notesJSON("0.9.1-rc.1"), "releaseNotes.versions[0].version"},
		"impossible date":       {strings.Replace(notesJSON("0.9.1"), "2026-12-10", "2026-02-30", 1), "releaseNotes.versions[0].date"},
		"no entries":            {with(), "releaseNotes.versions[0].entries"},
		"51 entries":            {many(51), "releaseNotes.versions[0].entries"},
		"unknown category":      {with(entry("security", "安全", "Security")), "releaseNotes.versions[0].entries[0].category"},
		"blank text":            {with(entry("fix", " \ufeff ", "Fixed")), "releaseNotes.versions[0].entries[0].zh-CN"},
		"control character":     {with(entry("fix", "修复", "Fix\u0007ed")), "releaseNotes.versions[0].entries[0].en-US"},
		"bidi override":         {with(entry("fix", "修\u202e复", "Fixed")), "releaseNotes.versions[0].entries[0].zh-CN"},
		"line separator":        {with(entry("fix", "修复", "Fix\u2028ed")), "releaseNotes.versions[0].entries[0].en-US"},
		"501 code points":       {with(entry("fix", strings.Repeat("修", 501), "Fixed")), "releaseNotes.versions[0].entries[0].zh-CN"},
		"lone high surrogate":   {strings.Replace(with(entry("fix", "X", "Fixed")), `"X"`, `"\ud83d"`, 1), "releaseNotes"},
		"lone low surrogate":    {strings.Replace(with(entry("fix", "X", "Fixed")), `"X"`, `"a\ude00"`, 1), "releaseNotes"},
		"escaped backslash ok?": {strings.Replace(with(entry("fix", "X", "Fixed")), `"X"`, `"\\ud83d"`, 1), ""},
	} {
		_, e := NormalizeNotes(json.RawMessage(c.raw), "0.9.1")
		var re *ReleaseError
		if c.field == "" {
			if e != nil {
				t.Errorf("%s: %v, want accepted", name, e)
			}
			continue
		}
		if !errors.As(e, &re) || re.Field != c.field || !errors.Is(e, ErrInvalidRelease) {
			t.Errorf("%s: %v, want field %s", name, e, c.field)
		}
	}
	if _, e := NormalizeNotes(json.RawMessage(with(entry("fix", strings.Repeat("修", 500), "\U0001F600 ok"))), "0.9.1"); e != nil {
		t.Errorf("500 code points and a surrogate pair: %v", e)
	}
	if _, e := NormalizeNotes(json.RawMessage(strings.Replace(with(entry("fix", "X", "Fixed")), `"X"`, `"\ud83d\ude00"`, 1)), "0.9.1"); e != nil {
		t.Errorf("escaped surrogate pair: %v", e)
	}
	if _, e := NormalizeNotes(json.RawMessage(many(50)), "0.9.1"); e != nil {
		t.Errorf("50 entries: %v", e)
	}
}
