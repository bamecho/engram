package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/bamecho/engram/internal/domain"
)

const (
	EnvEngramHome   = "ENGRAM_HOME"
	ArchiveDBFile   = "archive.db"
	BlobsDirName    = "blobs"
	ConfigFileName  = "config.json"
	defaultHomeName = ".engram"
)

func DefaultConfig() domain.SourceConfig {
	return domain.SourceConfig{
		CustomRoots:      map[domain.SourceKind][]string{},
		ExcludedProjects: []string{},
	}
}

func EngramHome() (string, error) {
	if raw := strings.TrimSpace(os.Getenv(EnvEngramHome)); raw != "" {
		return ExpandPath(raw)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home dir: %w", err)
	}
	return filepath.Join(home, defaultHomeName), nil
}

func ArchiveDBPath(home string) string {
	return filepath.Join(home, ArchiveDBFile)
}

func BlobsDir(home string) string {
	return filepath.Join(home, BlobsDirName)
}

func ConfigFilePath(home string) string {
	return filepath.Join(home, ConfigFileName)
}

func ExpandPath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand home dir for %q: %w", p, err)
		}
		if p == "~" {
			p = home
		} else {
			p = filepath.Join(home, p[2:])
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p), nil
	}
	return filepath.Clean(abs), nil
}

func NormalizePath(p string) string {
	expanded, err := ExpandPath(p)
	if err != nil {
		return filepath.Clean(strings.TrimSpace(p))
	}
	return expanded
}

func DefaultRoots(kind domain.SourceKind) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	switch kind {
	case domain.SourceKindAntigravityDesktop:
		return []string{filepath.Join(home, ".gemini", "antigravity")}
	case domain.SourceKindAntigravityCLI:
		return []string{filepath.Join(home, ".gemini", "antigravity-cli")}
	case domain.SourceKindZCode:
		return []string{filepath.Join(home, ".zcode", "cli", "db", "db.sqlite")}
	default:
		return nil
	}
}

func ResolveRoots(cfg domain.SourceConfig, kind domain.SourceKind) []string {
	if !kind.Valid() {
		return nil
	}
	if custom, ok := cfg.CustomRoots[kind]; ok && len(custom) > 0 {
		seen := make(map[string]struct{}, len(custom))
		resolved := make([]string, 0, len(custom))
		for _, raw := range custom {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			norm := NormalizePath(raw)
			if norm == "" {
				continue
			}
			if _, dup := seen[norm]; dup {
				continue
			}
			seen[norm] = struct{}{}
			resolved = append(resolved, norm)
		}
		if len(resolved) > 0 {
			return resolved
		}
	}
	return DefaultRoots(kind)
}

func IsProjectExcluded(cfg domain.SourceConfig, projectDir string) bool {
	if strings.TrimSpace(projectDir) == "" || len(cfg.ExcludedProjects) == 0 {
		return false
	}
	cand := NormalizePath(projectDir)
	if cand == "" {
		return false
	}
	sep := string(filepath.Separator)
	for _, rawExcl := range cfg.ExcludedProjects {
		if strings.TrimSpace(rawExcl) == "" {
			continue
		}
		excl := NormalizePath(rawExcl)
		if excl == "" {
			continue
		}
		if cand == excl {
			return true
		}
		rel, err := filepath.Rel(excl, cand)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+sep)) {
			return true
		}
	}
	return false
}

func Load(home string) (domain.SourceConfig, error) {
	path := ConfigFilePath(home)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultConfig(), nil
		}
		return domain.SourceConfig{}, fmt.Errorf("read config %s: %w", path, err)
	}

	var cfg domain.SourceConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return domain.SourceConfig{}, fmt.Errorf("parse config %s: %w", path, err)
	}
	if cfg.CustomRoots == nil {
		cfg.CustomRoots = map[domain.SourceKind][]string{}
	}
	if cfg.ExcludedProjects == nil {
		cfg.ExcludedProjects = []string{}
	}
	for kind := range cfg.CustomRoots {
		if !kind.Valid() {
			return domain.SourceConfig{}, fmt.Errorf("config %s contains unknown source_kind %q", path, kind)
		}
	}
	return cfg, nil
}

func Save(home string, cfg domain.SourceConfig) error {
	for kind := range cfg.CustomRoots {
		if !kind.Valid() {
			return fmt.Errorf("cannot save config with unknown source_kind %q", kind)
		}
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return fmt.Errorf("create config directory %s: %w", home, err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(home, "config-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp config file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp config file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp config file: %w", err)
	}
	target := ConfigFilePath(home)
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("commit config file %s: %w", target, err)
	}
	cleanup = false
	return nil
}
