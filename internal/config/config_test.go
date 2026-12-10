package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bamecho/engram/internal/domain"
)

func TestDefaultRootsAndEngramHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	cases := []struct {
		kind domain.SourceKind
		want string
	}{
		{domain.SourceKindAntigravityDesktop, filepath.Join(home, ".gemini", "antigravity")},
		{domain.SourceKindAntigravityCLI, filepath.Join(home, ".gemini", "antigravity-cli")},
		{domain.SourceKindZCode, filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")},
	}
	for _, tc := range cases {
		roots := DefaultRoots(tc.kind)
		if len(roots) != 1 || roots[0] != tc.want {
			t.Fatalf("DefaultRoots(%q) = %v, want [%s]", tc.kind, roots, tc.want)
		}
	}
	if roots := DefaultRoots("unknown"); roots != nil {
		t.Fatalf("DefaultRoots(unknown) = %v, want nil", roots)
	}

	t.Setenv(EnvEngramHome, "")
	gotHome, err := EngramHome()
	if err != nil {
		t.Fatalf("EngramHome default: %v", err)
	}
	if gotHome != filepath.Join(home, ".engram") {
		t.Fatalf("EngramHome default = %q, want %q", gotHome, filepath.Join(home, ".engram"))
	}

	custom := filepath.Join(t.TempDir(), "custom-engram")
	t.Setenv(EnvEngramHome, custom)
	gotHome, err = EngramHome()
	if err != nil {
		t.Fatalf("EngramHome override: %v", err)
	}
	if gotHome != custom {
		t.Fatalf("EngramHome override = %q, want %q", gotHome, custom)
	}
	if ArchiveDBPath(gotHome) != filepath.Join(custom, "archive.db") {
		t.Fatalf("ArchiveDBPath mismatch")
	}
	if BlobsDir(gotHome) != filepath.Join(custom, "blobs") {
		t.Fatalf("BlobsDir mismatch")
	}
}

func TestResolveRoots(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	cfg := DefaultConfig()
	got := ResolveRoots(cfg, domain.SourceKindZCode)
	wantDefault := filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")
	if len(got) != 1 || got[0] != wantDefault {
		t.Fatalf("ResolveRoots default = %v, want [%s]", got, wantDefault)
	}

	cfg.CustomRoots[domain.SourceKindZCode] = []string{
		"~/alt-zcode/db.sqlite",
		"  ",
		"~/alt-zcode/./db.sqlite",
		"/data/zcode/db.sqlite",
	}
	got = ResolveRoots(cfg, domain.SourceKindZCode)
	want1 := filepath.Join(home, "alt-zcode", "db.sqlite")
	want2 := "/data/zcode/db.sqlite"
	if len(got) != 2 || got[0] != want1 || got[1] != want2 {
		t.Fatalf("ResolveRoots custom = %v, want [%s %s]", got, want1, want2)
	}
}

func TestIsProjectExcluded(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	cfg := domain.SourceConfig{
		ExcludedProjects: []string{
			"/work/secret",
			"/work/private/",
			"~/classified",
		},
	}

	cases := []struct {
		name string
		dir  string
		want bool
	}{
		{"exact match", "/work/secret", true},
		{"trailing slash", "/work/secret/", true},
		{"nested subdir", "/work/secret/subpkg", true},
		{"deeply nested", "/work/secret/a/b/c", true},
		{"sibling prefix must not match", "/work/secret2", false},
		{"sibling hyphenated must not match", "/work/secret-public", false},
		{"parent traversal normalized out", "/work/secret/../public", false},
		{"trailing slash exclusion subdir", "/work/private/app", true},
		{"tilde exclusion exact", filepath.Join(home, "classified"), true},
		{"tilde exclusion subdir", filepath.Join(home, "classified", "repo"), true},
		{"tilde exclusion sibling", filepath.Join(home, "classified2"), false},
		{"unrelated dir", "/work/engram", false},
		{"empty dir", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsProjectExcluded(cfg, tc.dir); got != tc.want {
				t.Fatalf("IsProjectExcluded(%q) = %v, want %v", tc.dir, got, tc.want)
			}
		})
	}
}

func TestLoadSaveConfig(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "engram-home")

	// Missing config file returns empty defaults without error.
	cfg, err := Load(dir)
	if err != nil {
		t.Fatalf("Load missing config: %v", err)
	}
	if len(cfg.CustomRoots) != 0 || len(cfg.ExcludedProjects) != 0 {
		t.Fatalf("expected empty default config, got %+v", cfg)
	}

	want := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{
			domain.SourceKindAntigravityCLI: {"/custom/ag-cli"},
		},
		ExcludedProjects: []string{"/work/secret"},
	}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save config: %v", err)
	}

	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load saved config: %v", err)
	}
	if len(got.CustomRoots[domain.SourceKindAntigravityCLI]) != 1 ||
		got.CustomRoots[domain.SourceKindAntigravityCLI][0] != "/custom/ag-cli" {
		t.Fatalf("loaded custom roots mismatch: %+v", got.CustomRoots)
	}
	if len(got.ExcludedProjects) != 1 || got.ExcludedProjects[0] != "/work/secret" {
		t.Fatalf("loaded excluded projects mismatch: %+v", got.ExcludedProjects)
	}

	// Reject unknown source kind on save and load.
	bad := domain.SourceConfig{
		CustomRoots: map[domain.SourceKind][]string{"bogus": {"/tmp"}},
	}
	if err := Save(dir, bad); err == nil {
		t.Fatalf("expected error saving unknown source kind")
	}

	if err := os.WriteFile(ConfigFilePath(dir), []byte(`{"custom_roots":{"bogus":["/tmp"]}}`), 0o644); err != nil {
		t.Fatalf("write bad config: %v", err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatalf("expected error loading unknown source kind")
	}

	if err := os.WriteFile(ConfigFilePath(dir), []byte(`{invalid json`), 0o644); err != nil {
		t.Fatalf("write corrupt config: %v", err)
	}
	if _, err := Load(dir); err == nil {
		t.Fatalf("expected error loading corrupted JSON")
	}
}
