package desktoprelease

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func validPackage() Package {
	return Package{Key: "desktop/0.9.1/3f9a1c20b7de/Ora_0.9.1_x64-setup.exe", Signature: "sig", SHA256: strings.Repeat("a", 64), Size: 46137344}
}

func TestReleaseNormalize(t *testing.T) {
	ok := Release{Version: "0.9.1", Commit: "5e7d4338", Packages: map[string]Package{"windows-x86_64": validPackage()}}
	if e := ok.Normalize("desktop"); e != nil || ok.ReleaseNotes != nil {
		t.Fatalf("valid release = %v notes %s", e, ok.ReleaseNotes)
	}
	for name, mutate := range map[string]func(*Release){
		"version":       func(r *Release) { r.Version = "v0.9.1" },
		"build version": func(r *Release) { r.Version = "0.9.1+abc" },
		"commit":        func(r *Release) { r.Commit = "XYZ" },
		"no packages":   func(r *Release) { r.Packages = nil },
		"target":        func(r *Release) { r.Packages = map[string]Package{"windows": validPackage()} },
		"no signature": func(r *Release) {
			p := validPackage()
			p.Signature = ""
			r.Packages = map[string]Package{"windows-x86_64": p}
		},
		"key outside the prefix": func(r *Release) {
			p := validPackage()
			p.Key = "other/0.9.1/3f9a1c20b7de/Ora_0.9.1_x64-setup.exe"
			r.Packages = map[string]Package{"windows-x86_64": p}
		},
		"key of another version": func(r *Release) {
			p := validPackage()
			p.Key = "desktop/0.9.0/3f9a1c20b7de/Ora_0.9.1_x64-setup.exe"
			r.Packages = map[string]Package{"windows-x86_64": p}
		},
		"key not an installer": func(r *Release) {
			p := validPackage()
			p.Key = "desktop/0.9.1/3f9a1c20b7de/notes.txt"
			r.Packages = map[string]Package{"windows-x86_64": p}
		},
		"sha256": func(r *Release) {
			p := validPackage()
			p.SHA256 = strings.Repeat("A", 64)
			r.Packages = map[string]Package{"windows-x86_64": p}
		},
		"size": func(r *Release) {
			p := validPackage()
			p.Size = 0
			r.Packages = map[string]Package{"windows-x86_64": p}
		},
		"notes not object":   func(r *Release) { r.ReleaseNotes = json.RawMessage(`[]`) },
		"notes empty object": func(r *Release) { r.ReleaseNotes = json.RawMessage(`{}`) },
	} {
		r := Release{Version: "0.9.1", Packages: map[string]Package{"windows-x86_64": validPackage()}}
		mutate(&r)
		if e := r.Normalize("desktop"); !errors.Is(e, ErrInvalidRelease) {
			t.Errorf("%s: %v, want invalid", name, e)
		}
	}
}

func TestObjectKeys(t *testing.T) {
	for key, want := range map[string]bool{
		"desktop/0.9.1/3f9a1c20b7de/Ora_0.9.1_x64-setup.exe": true,
		"desktop/0.9.1/Ora_0.9.1_x64-setup.exe":              true,
		"desktop/0.9.1/a/../Ora_0.9.1_x64-setup.exe":         false,
		"desktop//0.9.1/Ora_0.9.1_x64-setup.exe":             false,
		"desktop/0.9.1/a b/Ora_0.9.1_x64-setup.exe":          false,
		"desktop-old/0.9.1/Ora_0.9.1_x64-setup.exe":          false,
		"/desktop/0.9.1/Ora_0.9.1_x64-setup.exe":             false,
	} {
		if got := ValidPackageKey("desktop", "0.9.1", key); got != want {
			t.Errorf("package key %q = %v, want %v", key, got, want)
		}
	}
	if !ValidPackageKey("", "0.9.1", "0.9.1/x/Ora_0.9.1_x64-setup.exe") || ValidPackageKey("", "0.9.1", "0.9.10/Ora_0.9.1_x64-setup.exe") {
		t.Error("keys without a prefix")
	}
	if !ValidKey("desktop", "desktop/connection-test-1.txt") || ValidKey("desktop", "elsewhere/a.txt") || ValidKey("desktop", "desktop/.hidden") {
		t.Error("ValidKey")
	}
}

func TestCompareVersions(t *testing.T) {
	ordered := []string{"0.8.0", "0.9.0-alpha", "0.9.0-alpha.1", "0.9.0-alpha.beta", "0.9.0-beta.2", "0.9.0-beta.11", "0.9.0", "0.9.1", "0.10.0", "1.0.0"}
	for i := range ordered {
		for j := range ordered {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := CompareVersions(ordered[i], ordered[j]); got != want {
				t.Errorf("compare(%s, %s) = %d, want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
}

func TestInstallerNamesAndKeys(t *testing.T) {
	for file, want := range map[string]bool{
		"Ora_0.9.2_x64-setup.exe":      true,
		"Ora_0.9.2-rc.1_x64-setup.exe": false, // another version
		"Ora_0.9.2_amd64.AppImage":     true,
		"Ora_0.9.3_x64-setup.exe":      false,
		"Ora_0.9.2_x64-setup.exe.sig":  false,
		"../Ora_0.9.2_x64-setup.exe":   false,
		"Ora_0.9.2_x64/setup.exe":      false,
		"ora_0.9.2_x64-setup.exe":      false,
	} {
		if got := ValidInstaller(file, "0.9.2"); got != want {
			t.Errorf("installer %q = %v, want %v", file, got, want)
		}
	}
	if !ValidInstaller("Ora_0.9.2-rc.1_x64-setup.exe", "0.9.2-rc.1") {
		t.Error("prerelease installer refused")
	}
	sha := "3f9a1c20b7de" + strings.Repeat("0", 52)
	if got := ObjectKey("desktop", "0.9.2", sha, "Ora_0.9.2_x64-setup.exe"); got != "desktop/0.9.2/3f9a1c20b7de/Ora_0.9.2_x64-setup.exe" {
		t.Errorf("key = %s", got)
	}
	if got := ObjectKey("", "0.9.2", sha, "Ora_0.9.2_x64-setup.exe"); got != "0.9.2/3f9a1c20b7de/Ora_0.9.2_x64-setup.exe" {
		t.Errorf("key without prefix = %s", got)
	}
}

func TestTeamSources(t *testing.T) {
	ok := Sources{NPM: " https://npm.example.com/ ", Crates: "sparse+https://crates.example.com/index/", Rustup: ""}
	if e := ok.Normalize(); e != nil || ok.NPM != "https://npm.example.com/" {
		t.Fatalf("valid = %+v %v", ok, e)
	}
	for _, s := range []Sources{{NPM: "sparse+https://npm.example.com"}, {Rustup: "ftp://x"}, {Crates: "https://a b"}, {NPM: "npm.example.com"}} {
		var se *TeamSettingsError
		if e := s.Normalize(); !errors.As(e, &se) {
			t.Errorf("%+v = %v, want refused", s, e)
		}
	}
}
