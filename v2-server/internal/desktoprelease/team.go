package desktoprelease

import (
	"net/url"
	"strings"
)

// Sources are the intranet package mirrors the admin tool builds desktop with, shared by the team
// so each maintainer does not type them again. Empty means not set.
type Sources struct {
	NPM    string `json:"npm"`
	Crates string `json:"crates"`
	Rustup string `json:"rustup"`
}

// TeamSettingsError names the first malformed address.
type TeamSettingsError struct{ Field, Reason string }

func (e *TeamSettingsError) Error() string { return e.Field + ": " + e.Reason }

// Normalize trims every address and checks it is http(s); the crates index may carry Cargo's
// sparse+ prefix.
func (s *Sources) Normalize() error {
	for _, f := range []struct {
		name   string
		value  *string
		sparse bool
	}{{"npm", &s.NPM, false}, {"crates", &s.Crates, true}, {"rustup", &s.Rustup, false}} {
		*f.value = strings.TrimSpace(*f.value)
		if *f.value == "" {
			continue
		}
		bare := *f.value
		if f.sparse {
			bare = strings.TrimPrefix(bare, "sparse+")
		}
		u, e := url.Parse(bare)
		if len(*f.value) > 2048 || e != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
			strings.ContainsAny(*f.value, "\"'\\ \t\r\n") {
			reason := "要以 http:// 或 https:// 开头"
			if f.sparse {
				reason = "要以 sparse+https://、http:// 或 https:// 开头"
			}
			return &TeamSettingsError{Field: f.name, Reason: reason}
		}
	}
	return nil
}
