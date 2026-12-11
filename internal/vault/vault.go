package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bamecho/engram/internal/domain"
)

const (
	defaultProtectionWindow     = 5 * time.Minute
	fallbackUnresolvedMediaType = domain.MediaType("application/octet-stream")
	copyBufSize                 = 32 * 1024
)

type Option func(*Vault)

func WithProtectionWindow(d time.Duration) Option {
	return func(v *Vault) {
		if d < 0 {
			d = 0
		}
		v.protectionWindow = d
	}
}

func WithClock(fn func() time.Time) Option {
	return func(v *Vault) {
		if fn != nil {
			v.now = fn
		}
	}
}

type Vault struct {
	blobsDir         string
	protectionWindow time.Duration
	now              func() time.Time
}

var _ domain.AttachmentVault = (*Vault)(nil)

func New(blobsDir string, opts ...Option) (*Vault, error) {
	blobsDir = strings.TrimSpace(blobsDir)
	if blobsDir == "" {
		return nil, fmt.Errorf("vault blobs directory is required")
	}
	blobsDir = filepath.Clean(blobsDir)
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return nil, fmt.Errorf("create vault directory %s: %w", blobsDir, err)
	}
	v := &Vault{
		blobsDir:         blobsDir,
		protectionWindow: defaultProtectionWindow,
		now:              func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v, nil
}

func (v *Vault) Archive(ctx context.Context, ref domain.RawAttachmentRef) (domain.SessionAttachment, error) {
	if err := ctx.Err(); err != nil {
		return domain.SessionAttachment{}, err
	}
	if err := ref.Source.Validate(); err != nil {
		return domain.SessionAttachment{}, err
	}

	att := domain.SessionAttachment{
		AttachmentID: ref.AttachmentID,
		NodeID:       ref.NodeID,
		MediaType:    ref.Source.MediaType,
		OriginalName: ref.Source.OriginalName,
		OriginalPath: ref.OriginalPath,
	}

	switch ref.Source.Kind {
	case domain.AttachmentSourceUnresolved:
		if strings.TrimSpace(string(att.MediaType)) == "" {
			att.MediaType = fallbackUnresolvedMediaType
		}
		att.State = domain.MissingAttachmentState(ref.Source.Reason)
		return att, nil

	case domain.AttachmentSourceInlineBytes:
		hash, err := v.storeBytes(ctx, ref.Source.Bytes)
		if err != nil {
			return domain.SessionAttachment{}, err
		}
		att.State = domain.ArchivedAttachmentState(hash, int64(len(ref.Source.Bytes)))
		return att, nil

	case domain.AttachmentSourceLocalFile:
		state, err := v.storeLocalFile(ctx, ref.Source.Path)
		if err != nil {
			return domain.SessionAttachment{}, err
		}
		att.State = state
		return att, nil

	default:
		return domain.SessionAttachment{}, fmt.Errorf("unsupported attachment source kind %q", ref.Source.Kind)
	}
}

func (v *Vault) Read(ctx context.Context, hash domain.ContentHash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !isValidContentHash(hash) {
		return nil, fmt.Errorf("invalid content hash %q", hash)
	}
	data, err := os.ReadFile(v.blobPath(hash))
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", hash, err)
	}
	return data, nil
}

func (v *Vault) PruneOrphans(ctx context.Context, activeHashes map[domain.ContentHash]struct{}) (domain.PruneOutcome, error) {
	if err := ctx.Err(); err != nil {
		return domain.PruneOutcome{}, err
	}

	now := v.now()
	var outcome domain.PruneOutcome

	err := filepath.WalkDir(v.blobsDir, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		name := d.Name()
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}

		if strings.HasSuffix(name, ".tmp") {
			// Only remove abandoned staging files that have aged past the protection window.
			if v.protectionWindow > 0 && now.Sub(info.ModTime()) >= v.protectionWindow {
				_ = os.Remove(path)
			}
			return nil
		}

		hash := domain.ContentHash(name)
		if !isValidContentHash(hash) {
			return nil
		}
		if _, active := activeHashes[hash]; active {
			return nil
		}
		if v.protectionWindow > 0 && now.Sub(info.ModTime()) < v.protectionWindow {
			return nil
		}

		if err := os.Remove(path); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("remove orphan blob %s: %w", hash, err)
		}
		outcome.ReclaimedBlobCount++
		outcome.ReclaimedBytes += info.Size()
		return nil
	})
	if err != nil {
		return outcome, err
	}
	return outcome, nil
}

func (v *Vault) storeBytes(ctx context.Context, data []byte) (domain.ContentHash, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	hash := domain.ContentHash(hex.EncodeToString(sum[:]))
	shardDir := filepath.Join(v.blobsDir, string(hash[:2]))
	target := filepath.Join(shardDir, string(hash))
	ts := v.now()

	if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(data)) {
		// Refresh mtime so a deduplicated blob stays inside the R8 prune protection window.
		_ = os.Chtimes(target, ts, ts)
		return hash, nil
	}

	if err := os.MkdirAll(shardDir, 0o755); err != nil {
		return "", fmt.Errorf("create blob shard dir %s: %w", shardDir, err)
	}

	tmp, err := os.CreateTemp(shardDir, "blob-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp blob file: %w", err)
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
		return "", fmt.Errorf("write temp blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync temp blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temp blob: %w", err)
	}
	_ = os.Chtimes(tmpPath, ts, ts)

	if err := os.Rename(tmpPath, target); err != nil {
		return "", fmt.Errorf("commit blob %s: %w", hash, err)
	}
	cleanup = false
	return hash, nil
}

func (v *Vault) storeLocalFile(ctx context.Context, srcPath string) (domain.AttachmentState, error) {
	src, err := os.Open(srcPath)
	if err != nil {
		return domain.MissingAttachmentState(err.Error()), nil
	}
	defer src.Close()

	info, err := src.Stat()
	if err != nil {
		return domain.MissingAttachmentState(err.Error()), nil
	}
	if info.IsDir() {
		return domain.MissingAttachmentState(fmt.Sprintf("%s is a directory", srcPath)), nil
	}

	// Stage in blobsDir so the final rename into the shard directory stays on one filesystem.
	tmp, err := os.CreateTemp(v.blobsDir, "stage-*.tmp")
	if err != nil {
		return domain.AttachmentState{}, fmt.Errorf("create staging blob file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	buf := make([]byte, copyBufSize)
	var size int64

	for {
		if err := ctx.Err(); err != nil {
			_ = tmp.Close()
			return domain.AttachmentState{}, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			hasher.Write(buf[:n])
			if _, writeErr := tmp.Write(buf[:n]); writeErr != nil {
				_ = tmp.Close()
				return domain.AttachmentState{}, fmt.Errorf("write staged blob: %w", writeErr)
			}
			size += int64(n)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = tmp.Close()
			return domain.MissingAttachmentState(readErr.Error()), nil
		}
	}

	hash := domain.ContentHash(hex.EncodeToString(hasher.Sum(nil)))
	shardDir := filepath.Join(v.blobsDir, string(hash[:2]))
	target := filepath.Join(shardDir, string(hash))
	ts := v.now()

	if existing, err := os.Stat(target); err == nil && existing.Mode().IsRegular() && existing.Size() == size {
		_ = tmp.Close()
		_ = os.Chtimes(target, ts, ts)
		return domain.ArchivedAttachmentState(hash, size), nil
	}

	if err := os.MkdirAll(shardDir, 0o755); err != nil {
		_ = tmp.Close()
		return domain.AttachmentState{}, fmt.Errorf("create blob shard dir %s: %w", shardDir, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return domain.AttachmentState{}, fmt.Errorf("sync staged blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return domain.AttachmentState{}, fmt.Errorf("close staged blob: %w", err)
	}
	_ = os.Chtimes(tmpPath, ts, ts)

	if err := os.Rename(tmpPath, target); err != nil {
		return domain.AttachmentState{}, fmt.Errorf("commit blob %s: %w", hash, err)
	}
	cleanup = false
	return domain.ArchivedAttachmentState(hash, size), nil
}

func (v *Vault) blobPath(hash domain.ContentHash) string {
	return filepath.Join(v.blobsDir, string(hash[:2]), string(hash))
}

func isValidContentHash(hash domain.ContentHash) bool {
	if len(hash) != sha256.Size*2 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}
