package vault_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bamecho/engram/internal/domain"
	"github.com/bamecho/engram/internal/vault"
)

func TestVaultArchiveDedupAndOfflineRead(t *testing.T) {
	ctx := context.Background()
	blobsDir := filepath.Join(t.TempDir(), "blobs")
	v, err := vault.New(blobsDir)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	payload := []byte("\x89PNG\r\n\x1a\nfake-image-payload-for-dedup")
	sum := sha256.Sum256(payload)
	wantHash := domain.ContentHash(hex.EncodeToString(sum[:]))

	inlineAtt, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-inline",
		NodeID:       "n1",
		OriginalPath: "/orig/inline.png",
		Source:       domain.InlineAttachmentSource(payload, "image/png", "inline.png"),
	})
	if err != nil {
		t.Fatalf("Archive inline: %v", err)
	}
	if inlineAtt.AttachmentID != "att-inline" || inlineAtt.NodeID != "n1" ||
		inlineAtt.MediaType != "image/png" || inlineAtt.OriginalName != "inline.png" ||
		inlineAtt.OriginalPath != "/orig/inline.png" {
		t.Fatalf("metadata mismatch: %+v", inlineAtt)
	}
	if inlineAtt.State.Kind != domain.AttachmentStateArchived ||
		inlineAtt.State.ContentHash != wantHash ||
		inlineAtt.State.ByteSize != int64(len(payload)) {
		t.Fatalf("unexpected inline state: %+v", inlineAtt.State)
	}

	// Verify content-addressed shard layout <blobsDir>/<hash[:2]>/<hash>.
	expectedBlobPath := filepath.Join(blobsDir, string(wantHash[:2]), string(wantHash))
	if _, err := os.Stat(expectedBlobPath); err != nil {
		t.Fatalf("expected blob at %s: %v", expectedBlobPath, err)
	}

	// Local file with identical content deduplicates to the exact same SHA-256 hash.
	srcFile := filepath.Join(t.TempDir(), "photo.png")
	if err := os.WriteFile(srcFile, payload, 0o600); err != nil {
		t.Fatalf("write source file: %v", err)
	}
	fileAtt, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-file",
		NodeID:       "n2",
		OriginalPath: srcFile,
		Source:       domain.LocalFileAttachmentSource(srcFile, "image/png", "photo.png"),
	})
	if err != nil {
		t.Fatalf("Archive local file: %v", err)
	}
	if fileAtt.State != inlineAtt.State {
		t.Fatalf("dedup state mismatch: got %+v, want %+v", fileAtt.State, inlineAtt.State)
	}

	// Remove source file and verify offline read still returns identical bytes.
	if err := os.Remove(srcFile); err != nil {
		t.Fatalf("remove source file: %v", err)
	}
	gotBytes, err := v.Read(ctx, wantHash)
	if err != nil {
		t.Fatalf("Read offline blob: %v", err)
	}
	if !bytes.Equal(gotBytes, payload) {
		t.Fatalf("offline read content mismatch: got %q, want %q", gotBytes, payload)
	}
}

func TestVaultArchiveMissingAndUnresolvedNonBlocking(t *testing.T) {
	ctx := context.Background()
	v, err := vault.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	missingPath := filepath.Join(t.TempDir(), "does-not-exist.png")
	missingAtt, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-missing",
		NodeID:       "n1",
		OriginalPath: missingPath,
		Source:       domain.LocalFileAttachmentSource(missingPath, "image/png", "missing.png"),
	})
	if err != nil {
		t.Fatalf("missing local file must not return error: %v", err)
	}
	if missingAtt.State.Kind != domain.AttachmentStateMissingOnSource || missingAtt.State.Reason == "" {
		t.Fatalf("expected MissingOnSource with reason, got %+v", missingAtt.State)
	}
	if err := missingAtt.State.Validate(); err != nil {
		t.Fatalf("invalid MissingOnSource state: %v", err)
	}

	// Passing a directory as a local file also yields MissingOnSource cleanly.
	dirPath := t.TempDir()
	dirAtt, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-dir",
		NodeID:       "n2",
		OriginalPath: dirPath,
		Source:       domain.LocalFileAttachmentSource(dirPath, "image/png", "dir"),
	})
	if err != nil {
		t.Fatalf("directory local file must not return error: %v", err)
	}
	if dirAtt.State.Kind != domain.AttachmentStateMissingOnSource {
		t.Fatalf("expected MissingOnSource for directory, got %+v", dirAtt.State)
	}

	// Unresolved source with explicit media type.
	unresolvedWithType, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-unres-1",
		NodeID:       "n3",
		Source:       domain.UnresolvedAttachmentSource("unsupported step.media shape", "image/webp", "clip.webp"),
	})
	if err != nil {
		t.Fatalf("Archive unresolved: %v", err)
	}
	if unresolvedWithType.State.Kind != domain.AttachmentStateMissingOnSource ||
		unresolvedWithType.State.Reason != "unsupported step.media shape" ||
		unresolvedWithType.MediaType != "image/webp" ||
		unresolvedWithType.OriginalName != "clip.webp" {
		t.Fatalf("unexpected unresolved attachment: %+v", unresolvedWithType)
	}

	// Unresolved source without media type falls back so ValidateSessionTree accepts it (02-R10).
	unresolvedMinimal, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-unres-2",
		NodeID:       "n3",
		Source:       domain.UnresolvedAttachmentSource("unknown media payload", "", ""),
	})
	if err != nil {
		t.Fatalf("Archive unresolved minimal: %v", err)
	}
	if unresolvedMinimal.State.Kind != domain.AttachmentStateMissingOnSource ||
		unresolvedMinimal.MediaType == "" {
		t.Fatalf("expected MissingOnSource with fallback media type, got %+v", unresolvedMinimal)
	}

	// Invalid source must still return a validation error.
	if _, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "att-bad",
		NodeID:       "n4",
		Source:       domain.AttachmentSource{Kind: "bogus"},
	}); err == nil {
		t.Fatalf("expected error for invalid AttachmentSource")
	}
}

func TestVaultReadRejectsPathTraversalAndMalformedHash(t *testing.T) {
	ctx := context.Background()
	v, err := vault.New(filepath.Join(t.TempDir(), "blobs"))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	badHashes := []domain.ContentHash{
		"",
		"../etc/passwd",
		"../../outside",
		"01/../../etc/passwd",
		"ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789",
		"short",
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
	}
	for _, h := range badHashes {
		if _, err := v.Read(ctx, h); err == nil {
			t.Fatalf("expected Read to reject invalid hash %q", h)
		}
	}
}

func TestVaultPruneOrphansRespectsActiveSetProtectionWindowAndTempFiles(t *testing.T) {
	ctx := context.Background()
	blobsDir := filepath.Join(t.TempDir(), "blobs")

	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	v, err := vault.New(blobsDir, vault.WithProtectionWindow(5*time.Minute), vault.WithClock(clock))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	blobA := []byte("active-blob-A")
	blobB := []byte("orphan-old-blob-B-123456")
	blobC := []byte("inflight-recent-blob-C")

	attA, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "a", NodeID: "n1",
		Source: domain.InlineAttachmentSource(blobA, "image/png", "a.png"),
	})
	if err != nil {
		t.Fatal(err)
	}
	attB, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "b", NodeID: "n1",
		Source: domain.InlineAttachmentSource(blobB, "image/png", "b.png"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Create an active .tmp staging file at t0.
	freshTmp := filepath.Join(blobsDir, "stage-fresh.tmp")
	if err := os.WriteFile(freshTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(freshTmp, now, now)

	// Advance 4 minutes: archive blobC (simulating concurrent extract just before prune at t+6m).
	now = now.Add(4 * time.Minute)
	attC, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "c", NodeID: "n1",
		Source: domain.InlineAttachmentSource(blobC, "image/png", "c.png"),
	})
	if err != nil {
		t.Fatal(err)
	}
	recentTmp := filepath.Join(blobsDir, "stage-recent.tmp")
	if err := os.WriteFile(recentTmp, []byte("inflight"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(recentTmp, now, now)

	// Advance to t0 + 6 minutes:
	// - attA is active (keep)
	// - attB is unreferenced AND age 6m >= 5m (reclaim!)
	// - attC is unreferenced BUT age 2m < 5m (R8 protection window keeps it!)
	// - freshTmp age 6m >= 5m (stale .tmp cleaned up without counting as blob)
	// - recentTmp age 2m < 5m (active .tmp kept)
	now = now.Add(2 * time.Minute)
	active := map[domain.ContentHash]struct{}{
		attA.State.ContentHash: {},
	}

	out1, err := v.PruneOrphans(ctx, active)
	if err != nil {
		t.Fatalf("PruneOrphans #1: %v", err)
	}
	if out1.ReclaimedBlobCount != 1 || out1.ReclaimedBytes != int64(len(blobB)) {
		t.Fatalf("PruneOrphans #1 outcome = %+v, want count=1 bytes=%d", out1, len(blobB))
	}

	if _, err := v.Read(ctx, attA.State.ContentHash); err != nil {
		t.Fatalf("active blob A must remain readable: %v", err)
	}
	if _, err := v.Read(ctx, attB.State.ContentHash); err == nil {
		t.Fatalf("orphan blob B should have been reclaimed")
	}
	if _, err := v.Read(ctx, attC.State.ContentHash); err != nil {
		t.Fatalf("recent blob C within protection window must remain readable: %v", err)
	}
	if _, err := os.Stat(freshTmp); !os.IsNotExist(err) {
		t.Fatalf("stale .tmp file should have been cleaned up")
	}
	if _, err := os.Stat(recentTmp); err != nil {
		t.Fatalf("recent .tmp file within protection window should be preserved: %v", err)
	}

	// Advance another 4 minutes (blobC now age 6m >= 5m) and prune again -> blobC reclaimed.
	now = now.Add(4 * time.Minute)
	out2, err := v.PruneOrphans(ctx, active)
	if err != nil {
		t.Fatalf("PruneOrphans #2: %v", err)
	}
	if out2.ReclaimedBlobCount != 1 || out2.ReclaimedBytes != int64(len(blobC)) {
		t.Fatalf("PruneOrphans #2 outcome = %+v, want count=1 bytes=%d", out2, len(blobC))
	}
	if _, err := v.Read(ctx, attC.State.ContentHash); err == nil {
		t.Fatalf("expired orphan blob C should have been reclaimed")
	}

	// WithProtectionWindow(0) disables the window for immediate deterministic pruning.
	vZero, err := vault.New(blobsDir, vault.WithProtectionWindow(0), vault.WithClock(clock))
	if err != nil {
		t.Fatalf("vault.New zero window: %v", err)
	}
	out3, err := vZero.PruneOrphans(ctx, nil)
	if err != nil {
		t.Fatalf("PruneOrphans zero window: %v", err)
	}
	if out3.ReclaimedBlobCount != 1 || out3.ReclaimedBytes != int64(len(blobA)) {
		t.Fatalf("PruneOrphans zero window outcome = %+v, want count=1 bytes=%d", out3, len(blobA))
	}
}

func TestVaultDedupRefreshesProtectionWindowAndUnreadableFileIsNonBlocking(t *testing.T) {
	ctx := context.Background()
	blobsDir := filepath.Join(t.TempDir(), "blobs")
	now := time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)
	v, err := vault.New(blobsDir, vault.WithProtectionWindow(5*time.Minute), vault.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}

	data := []byte("reused-blob-payload")
	att1, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "a1", NodeID: "n1",
		Source: domain.InlineAttachmentSource(data, "image/png", "a.png"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Re-archive same content at t+4m (simulating dedup during concurrent extract before commit).
	now = now.Add(4 * time.Minute)
	if _, err := v.Archive(ctx, domain.RawAttachmentRef{
		AttachmentID: "a2", NodeID: "n2",
		Source: domain.InlineAttachmentSource(data, "image/png", "a2.png"),
	}); err != nil {
		t.Fatal(err)
	}

	// At t+6m (only 2m after dedup refresh), prune with empty active set must still protect the blob.
	now = now.Add(2 * time.Minute)
	out, err := v.PruneOrphans(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if out.ReclaimedBlobCount != 0 {
		t.Fatalf("deduplicated blob should have refreshed protection window, got %+v", out)
	}
	if _, err := v.Read(ctx, att1.State.ContentHash); err != nil {
		t.Fatalf("blob should still be readable: %v", err)
	}

	// Permission-denied local file -> MissingOnSource (non-blocking) when not running as root.
	if os.Geteuid() != 0 {
		noRead := filepath.Join(t.TempDir(), "secret.png")
		if err := os.WriteFile(noRead, []byte("secret"), 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(noRead, 0o600) })

		att, err := v.Archive(ctx, domain.RawAttachmentRef{
			AttachmentID: "a-perm", NodeID: "n3",
			OriginalPath: noRead,
			Source:       domain.LocalFileAttachmentSource(noRead, "image/png", "secret.png"),
		})
		if err != nil {
			t.Fatalf("permission-denied local file must not return error: %v", err)
		}
		if att.State.Kind != domain.AttachmentStateMissingOnSource {
			t.Fatalf("expected MissingOnSource for unreadable file, got %+v", att.State)
		}
	}
}
