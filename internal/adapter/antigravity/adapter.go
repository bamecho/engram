package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/bamecho/engram/internal/config"
	"github.com/bamecho/engram/internal/domain"
)

const (
	brainDirName       = "brain"
	systemGeneratedDir = ".system_generated"
	logsDirName        = "logs"
	fullTranscriptName = "transcript_full.jsonl"
	fallbackTranscript = "transcript.jsonl"
)

var reConversationUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type Adapter struct {
	kind domain.SourceKind
}

var _ domain.SourceAdapter = (*Adapter)(nil)

func NewDesktop() *Adapter {
	return &Adapter{kind: domain.SourceKindAntigravityDesktop}
}

func NewCLI() *Adapter {
	return &Adapter{kind: domain.SourceKindAntigravityCLI}
}

func (a *Adapter) Kind() domain.SourceKind {
	return a.kind
}

func (a *Adapter) Discover(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch scope.Kind {
	case domain.ExtractScopeAllConfigured:
		return a.discoverRoots(ctx, config.ResolveRoots(cfg, a.kind), cfg)
	case domain.ExtractScopeBySource:
		if scope.SourceKind != a.kind {
			return nil, nil
		}
		return a.discoverRoots(ctx, config.ResolveRoots(cfg, a.kind), cfg)
	case domain.ExtractScopeTargetedPath:
		if scope.SourceKind != "" && scope.SourceKind != a.kind {
			return nil, nil
		}
		return a.discoverTargeted(ctx, scope, cfg)
	default:
		return nil, nil
	}
}

func (a *Adapter) discoverRoots(ctx context.Context, roots []string, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
	results := make([]domain.ScopeDiscovery, 0, len(roots))
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sd, err := a.discoverRoot(ctx, root, cfg)
		if err != nil {
			return nil, err
		}
		results = append(results, sd)
	}
	return results, nil
}

func (a *Adapter) discoverRoot(ctx context.Context, root string, cfg domain.SourceConfig) (domain.ScopeDiscovery, error) {
	normRoot := config.NormalizePath(root)
	scopeKey := domain.ScopeKey(normRoot)
	sd := domain.ScopeDiscovery{
		SourceKind: a.kind,
		ScopeKey:   scopeKey,
		Status:     domain.CompleteInventory(),
	}

	brainDir := filepath.Join(normRoot, brainDirName)
	entries, err := os.ReadDir(brainDir)
	if err != nil {
		if isPathAbsent(err) {
			return sd, nil
		}
		sd.Status = domain.IncompleteInventory(fmt.Sprintf("read brain directory %s: %v", brainDir, err))
		sd.FailedItems = append(sd.FailedItems, domain.FailedItem{
			SourcePath: brainDir,
			Reason:     err.Error(),
		})
		return sd, nil
	}

	summaries, summaryErr := readAllSummaries(ctx, normRoot)
	if summaryErr != nil {
		sd.Status = domain.IncompleteInventory(fmt.Sprintf("read %s: %v", summaryDBFile, summaryErr))
		sd.FailedItems = append(sd.FailedItems, domain.FailedItem{
			SourcePath: filepath.Join(normRoot, summaryDBFile),
			Reason:     summaryErr.Error(),
		})
	}

	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return domain.ScopeDiscovery{}, err
		}
		name := entry.Name()
		if !reConversationUUID.MatchString(name) {
			continue
		}
		convDir := filepath.Join(brainDir, name)
		isDir, dirErr := entryIsDir(convDir, entry)
		if dirErr != nil {
			if !isPathAbsent(dirErr) {
				markScopeIncomplete(&sd, convDir, domain.RawSessionID(name), dirErr.Error())
			}
			continue
		}
		if !isDir {
			continue
		}

		rawID := domain.RawSessionID(name)
		txPath, fidelity, stat, txErr := locateTranscript(convDir)
		if txErr != nil {
			markScopeIncomplete(&sd, txPath, rawID, txErr.Error())
			continue
		}
		if txPath == "" {
			continue
		}

		var meta CachedSummaryMeta
		if summaryErr == nil {
			meta = summaries[rawID]
			if meta.ProjectDir != "" && config.IsProjectExcluded(cfg, meta.ProjectDir) {
				continue
			}
		}

		sd.Candidates = append(sd.Candidates, domain.DiscoveredCandidate{
			Locator: domain.SourceLocator{
				SourceKind: a.kind,
				ScopeKey:   scopeKey,
				SourcePath: txPath,
			},
			RawSessionID:     rawID,
			QuickFingerprint: computeQuickFingerprint(txPath, stat, fidelity, meta, summaryErr != nil),
			Fidelity:         fidelity,
		})
	}

	return sd, nil
}

func (a *Adapter) discoverTargeted(ctx context.Context, scope domain.ExtractScope, cfg domain.SourceConfig) ([]domain.ScopeDiscovery, error) {
	target := config.NormalizePath(scope.Path)
	if target == "" {
		return nil, nil
	}
	if scope.SourceKind == "" && a.belongsToOtherCustomRoot(cfg, target) {
		return nil, nil
	}

	info, err := os.Stat(target)
	if err != nil {
		if isPathAbsent(err) {
			base := filepath.Base(target)
			if scope.SourceKind == "" && base != fullTranscriptName && base != fallbackTranscript {
				return nil, nil
			}
			rootDir, _ := deriveRootAndSessionFromPath(target)
			return []domain.ScopeDiscovery{{
				SourceKind: a.kind,
				ScopeKey:   domain.ScopeKey(config.NormalizePath(rootDir)),
				Status:     domain.CompleteInventory(),
			}}, nil
		}
		rootDir, rawID := deriveRootAndSessionFromPath(target)
		return []domain.ScopeDiscovery{{
			SourceKind: a.kind,
			ScopeKey:   domain.ScopeKey(config.NormalizePath(rootDir)),
			Status:     domain.IncompleteInventory(err.Error()),
			FailedItems: []domain.FailedItem{{
				SourcePath:   target,
				RawSessionID: rawID,
				Reason:       err.Error(),
			}},
		}}, nil
	}

	if info.IsDir() {
		name := filepath.Base(target)
		parent := filepath.Dir(target)
		if reConversationUUID.MatchString(name) && filepath.Base(parent) == brainDirName {
			rootDir := filepath.Dir(parent)
			sd := a.discoverSingleConversation(ctx, rootDir, domain.RawSessionID(name), target, cfg)
			return []domain.ScopeDiscovery{sd}, nil
		}
		sd, err := a.discoverRoot(ctx, target, cfg)
		if err != nil {
			return nil, err
		}
		return []domain.ScopeDiscovery{sd}, nil
	}

	base := filepath.Base(target)
	var fidelity domain.SourceFidelity
	switch base {
	case fullTranscriptName:
		fidelity = domain.SourceFidelityFull
	case fallbackTranscript:
		fidelity = domain.SourceFidelityTruncatedOnly
	default:
		return nil, nil
	}

	rootDir, rawID := deriveRootAndSessionFromPath(target)
	normRoot := config.NormalizePath(rootDir)
	scopeKey := domain.ScopeKey(normRoot)
	sd := domain.ScopeDiscovery{
		SourceKind: a.kind,
		ScopeKey:   scopeKey,
		Status:     domain.CompleteInventory(),
	}

	meta, summaryErr := readSingleSummary(ctx, normRoot, rawID)
	if summaryErr != nil {
		sd.Status = domain.IncompleteInventory(fmt.Sprintf("read %s: %v", summaryDBFile, summaryErr))
		sd.FailedItems = append(sd.FailedItems, domain.FailedItem{
			SourcePath: filepath.Join(normRoot, summaryDBFile),
			Reason:     summaryErr.Error(),
		})
	} else if meta.ProjectDir != "" && config.IsProjectExcluded(cfg, meta.ProjectDir) {
		return []domain.ScopeDiscovery{sd}, nil
	}

	sd.Candidates = append(sd.Candidates, domain.DiscoveredCandidate{
		Locator: domain.SourceLocator{
			SourceKind: a.kind,
			ScopeKey:   scopeKey,
			SourcePath: target,
		},
		RawSessionID:     rawID,
		QuickFingerprint: computeQuickFingerprint(target, info, fidelity, meta, summaryErr != nil),
		Fidelity:         fidelity,
	})
	return []domain.ScopeDiscovery{sd}, nil
}

func (a *Adapter) discoverSingleConversation(
	ctx context.Context,
	rootDir string,
	rawID domain.RawSessionID,
	convDir string,
	cfg domain.SourceConfig,
) domain.ScopeDiscovery {
	normRoot := config.NormalizePath(rootDir)
	scopeKey := domain.ScopeKey(normRoot)
	sd := domain.ScopeDiscovery{
		SourceKind: a.kind,
		ScopeKey:   scopeKey,
		Status:     domain.CompleteInventory(),
	}

	meta, summaryErr := readSingleSummary(ctx, normRoot, rawID)
	if summaryErr != nil {
		sd.Status = domain.IncompleteInventory(fmt.Sprintf("read %s: %v", summaryDBFile, summaryErr))
		sd.FailedItems = append(sd.FailedItems, domain.FailedItem{
			SourcePath: filepath.Join(normRoot, summaryDBFile),
			Reason:     summaryErr.Error(),
		})
	} else if meta.ProjectDir != "" && config.IsProjectExcluded(cfg, meta.ProjectDir) {
		return sd
	}

	txPath, fidelity, stat, txErr := locateTranscript(convDir)
	if txErr != nil {
		markScopeIncomplete(&sd, txPath, rawID, txErr.Error())
		return sd
	}
	if txPath == "" {
		return sd
	}

	sd.Candidates = append(sd.Candidates, domain.DiscoveredCandidate{
		Locator: domain.SourceLocator{
			SourceKind: a.kind,
			ScopeKey:   scopeKey,
			SourcePath: txPath,
		},
		RawSessionID:     rawID,
		QuickFingerprint: computeQuickFingerprint(txPath, stat, fidelity, meta, summaryErr != nil),
		Fidelity:         fidelity,
	})
	return sd
}

func (a *Adapter) belongsToOtherCustomRoot(cfg domain.SourceConfig, target string) bool {
	other := domain.SourceKindAntigravityCLI
	if a.kind == domain.SourceKindAntigravityCLI {
		other = domain.SourceKindAntigravityDesktop
	}
	for _, raw := range cfg.CustomRoots[other] {
		norm := config.NormalizePath(raw)
		if norm == "" {
			continue
		}
		if pathWithin(norm, target) {
			return true
		}
	}
	return false
}

func pathWithin(root, candidate string) bool {
	if root == candidate {
		return true
	}
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	sep := string(filepath.Separator)
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+sep))
}

func deriveRootAndSessionFromPath(target string) (string, domain.RawSessionID) {
	base := filepath.Base(target)
	if base == fullTranscriptName || base == fallbackTranscript {
		logsDir := filepath.Dir(target)
		sysDir := filepath.Dir(logsDir)
		convDir := filepath.Dir(sysDir)
		brainDir := filepath.Dir(convDir)
		if filepath.Base(logsDir) == logsDirName &&
			filepath.Base(sysDir) == systemGeneratedDir &&
			reConversationUUID.MatchString(filepath.Base(convDir)) &&
			filepath.Base(brainDir) == brainDirName {
			return filepath.Dir(brainDir), domain.RawSessionID(filepath.Base(convDir))
		}
		parentDir := filepath.Dir(target)
		parentBase := filepath.Base(parentDir)
		if reConversationUUID.MatchString(parentBase) {
			return filepath.Dir(parentDir), domain.RawSessionID(parentBase)
		}
		fallbackID := parentBase
		if fallbackID == "" || fallbackID == "." || fallbackID == string(filepath.Separator) {
			fallbackID = strings.TrimSuffix(base, filepath.Ext(base))
		}
		return parentDir, domain.RawSessionID(fallbackID)
	}

	if reConversationUUID.MatchString(base) && filepath.Base(filepath.Dir(target)) == brainDirName {
		return filepath.Dir(filepath.Dir(target)), domain.RawSessionID(base)
	}
	return target, ""
}

func (a *Adapter) Parse(ctx context.Context, candidate domain.DiscoveredCandidate, prev *domain.SyncState) (domain.SourceParseOutcome, error) {
	if err := ctx.Err(); err != nil {
		return domain.SourceParseOutcome{}, err
	}
	txPath := candidate.Locator.SourcePath
	info, statErr := os.Stat(txPath)
	if statErr != nil {
		return domain.SourceParseOutcome{}, &domain.SourceUnreadableError{
			Path:   txPath,
			Reason: statErr.Error(),
			Err:    statErr,
		}
	}

	data, err := os.ReadFile(txPath)
	if err != nil {
		return domain.SourceParseOutcome{}, &domain.SourceUnreadableError{
			Path:   txPath,
			Reason: err.Error(),
			Err:    err,
		}
	}

	scan, err := scanTranscript(data, txPath)
	if err != nil {
		return domain.SourceParseOutcome{}, err
	}
	if len(scan.steps) == 0 {
		return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeEmptyShell}, nil
	}

	rootDir := string(candidate.Locator.ScopeKey)
	meta, summaryErr := readSingleSummary(ctx, rootDir, candidate.RawSessionID)
	if summaryErr != nil {
		if cached, ok := decodeCursorMeta(prev); ok {
			meta = cached
		}
	}

	fidelity := candidate.Fidelity
	if !fidelity.Valid() {
		if filepath.Base(txPath) == fullTranscriptName {
			fidelity = domain.SourceFidelityFull
		} else {
			fidelity = domain.SourceFidelityTruncatedOnly
		}
		candidate.Fidelity = fidelity
	}

	fingerprint := computeContentFingerprint(scan.steps, meta, fidelity)
	if prev != nil && prev.Fingerprint == fingerprint && prev.Fidelity == fidelity {
		return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeUnchanged}, nil
	}

	fallbackStart := info.ModTime().UTC()
	if fallbackStart.IsZero() {
		fallbackStart = time.Unix(0, 0).UTC()
	}

	draft, substantive := buildCanonicalDraft(candidate, scan, meta, fingerprint, fallbackStart)
	if !substantive {
		return domain.SourceParseOutcome{Kind: domain.SourceParseOutcomeEmptyShell}, nil
	}

	return domain.SourceParseOutcome{
		Kind:  domain.SourceParseOutcomeDraft,
		Draft: &draft,
	}, nil
}

func locateTranscript(convDir string) (string, domain.SourceFidelity, fs.FileInfo, error) {
	logDir := filepath.Join(convDir, systemGeneratedDir, logsDirName)
	candidates := []struct {
		name     string
		fidelity domain.SourceFidelity
	}{
		{fullTranscriptName, domain.SourceFidelityFull},
		{fallbackTranscript, domain.SourceFidelityTruncatedOnly},
	}

	for _, c := range candidates {
		p := filepath.Join(logDir, c.name)
		info, err := os.Stat(p)
		if err != nil {
			if isPathAbsent(err) {
				continue
			}
			return p, "", nil, err
		}
		if info.Mode().IsRegular() {
			return p, c.fidelity, info, nil
		}
	}
	return "", "", nil, nil
}

func entryIsDir(path string, entry fs.DirEntry) (bool, error) {
	if entry.IsDir() {
		return true, nil
	}
	if entry.Type()&fs.ModeSymlink != 0 {
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		return info.IsDir(), nil
	}
	return false, nil
}

func isPathAbsent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func markScopeIncomplete(sd *domain.ScopeDiscovery, path string, rawID domain.RawSessionID, reason string) {
	if sd.Status.Kind != domain.InventoryIncomplete {
		sd.Status = domain.IncompleteInventory(reason)
	}
	sd.FailedItems = append(sd.FailedItems, domain.FailedItem{
		SourcePath:   path,
		RawSessionID: rawID,
		Reason:       reason,
	})
}

func computeQuickFingerprint(
	txPath string,
	stat fs.FileInfo,
	fidelity domain.SourceFidelity,
	meta CachedSummaryMeta,
	summaryLocked bool,
) domain.ContentHash {
	h := sha256.New()
	writeStr := func(s string) {
		var lenBuf [8]byte
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		_, _ = h.Write(lenBuf[:])
		_, _ = h.Write([]byte(s))
	}
	writeInt64 := func(v int64) {
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], uint64(v))
		_, _ = h.Write(buf[:])
	}

	writeStr("engram:antigravity:quick:v1")
	writeStr(txPath)
	writeStr(string(fidelity))
	if stat != nil {
		writeInt64(stat.Size())
		writeInt64(stat.ModTime().UTC().UnixNano())
	}
	if summaryLocked {
		writeStr("locked")
	} else {
		writeStr("ok")
		writeStr(meta.Title)
		writeStr(meta.ProjectDir)
		writeStr(string(meta.ParentRawID))
		if meta.IsSubagent {
			writeStr("1")
		} else {
			writeStr("0")
		}
	}
	return domain.ContentHash(hex.EncodeToString(h.Sum(nil)))
}
