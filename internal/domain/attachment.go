package domain

import (
	"fmt"
	"strings"
)

type AttachmentSourceKind string

const (
	AttachmentSourceInlineBytes AttachmentSourceKind = "inline_bytes"
	AttachmentSourceLocalFile   AttachmentSourceKind = "local_file"
	AttachmentSourceUnresolved  AttachmentSourceKind = "unresolved"
)

type AttachmentSource struct {
	Kind         AttachmentSourceKind `json:"kind"`
	Bytes        []byte               `json:"bytes,omitempty"`
	Path         string               `json:"path,omitempty"`
	Reason       string               `json:"reason,omitempty"`
	MediaType    MediaType            `json:"media_type,omitempty"`
	OriginalName string               `json:"original_name,omitempty"`
}

func InlineAttachmentSource(data []byte, mediaType MediaType, originalName string) AttachmentSource {
	return AttachmentSource{
		Kind:         AttachmentSourceInlineBytes,
		Bytes:        data,
		MediaType:    mediaType,
		OriginalName: originalName,
	}
}

func LocalFileAttachmentSource(path string, mediaType MediaType, originalName string) AttachmentSource {
	return AttachmentSource{
		Kind:         AttachmentSourceLocalFile,
		Path:         path,
		MediaType:    mediaType,
		OriginalName: originalName,
	}
}

func UnresolvedAttachmentSource(reason string, mediaType MediaType, originalName string) AttachmentSource {
	return AttachmentSource{
		Kind:         AttachmentSourceUnresolved,
		Reason:       reason,
		MediaType:    mediaType,
		OriginalName: originalName,
	}
}

func (s AttachmentSource) Validate() error {
	switch s.Kind {
	case AttachmentSourceInlineBytes:
		if strings.TrimSpace(string(s.MediaType)) == "" {
			return fmt.Errorf("inline_bytes attachment source requires media_type")
		}
		if s.Path != "" {
			return fmt.Errorf("inline_bytes attachment source must not specify path")
		}
		if s.Reason != "" {
			return fmt.Errorf("inline_bytes attachment source must not specify reason")
		}
		return nil
	case AttachmentSourceLocalFile:
		if strings.TrimSpace(string(s.MediaType)) == "" {
			return fmt.Errorf("local_file attachment source requires media_type")
		}
		if strings.TrimSpace(s.Path) == "" {
			return fmt.Errorf("local_file attachment source requires path")
		}
		if len(s.Bytes) > 0 {
			return fmt.Errorf("local_file attachment source must not specify inline bytes")
		}
		if s.Reason != "" {
			return fmt.Errorf("local_file attachment source must not specify reason")
		}
		return nil
	case AttachmentSourceUnresolved:
		if strings.TrimSpace(s.Reason) == "" {
			return fmt.Errorf("unresolved attachment source requires reason")
		}
		if s.Path != "" {
			return fmt.Errorf("unresolved attachment source must not specify path")
		}
		if len(s.Bytes) > 0 {
			return fmt.Errorf("unresolved attachment source must not specify inline bytes")
		}
		return nil
	default:
		return fmt.Errorf("invalid attachment source kind %q", s.Kind)
	}
}

type RawAttachmentRef struct {
	AttachmentID AttachmentID     `json:"attachment_id"`
	NodeID       NodeID           `json:"node_id"`
	OriginalPath string           `json:"original_path,omitempty"`
	Source       AttachmentSource `json:"source"`
}

type AttachmentStateKind string

const (
	AttachmentStateArchived        AttachmentStateKind = "archived"
	AttachmentStateMissingOnSource AttachmentStateKind = "missing_on_source"
)

type AttachmentState struct {
	Kind        AttachmentStateKind `json:"kind"`
	ContentHash ContentHash         `json:"content_hash,omitempty"`
	ByteSize    int64               `json:"byte_size,omitempty"`
	Reason      string              `json:"reason,omitempty"`
}

func ArchivedAttachmentState(hash ContentHash, byteSize int64) AttachmentState {
	return AttachmentState{
		Kind:        AttachmentStateArchived,
		ContentHash: hash,
		ByteSize:    byteSize,
	}
}

func MissingAttachmentState(reason string) AttachmentState {
	return AttachmentState{
		Kind:   AttachmentStateMissingOnSource,
		Reason: reason,
	}
}

func (s AttachmentState) Validate() error {
	switch s.Kind {
	case AttachmentStateArchived:
		if strings.TrimSpace(string(s.ContentHash)) == "" {
			return fmt.Errorf("archived attachment requires content_hash")
		}
		if s.ByteSize < 0 {
			return fmt.Errorf("archived attachment byte_size must be non-negative")
		}
		if s.Reason != "" {
			return fmt.Errorf("archived attachment must not carry missing reason")
		}
		return nil
	case AttachmentStateMissingOnSource:
		if strings.TrimSpace(s.Reason) == "" {
			return fmt.Errorf("missing_on_source attachment requires reason")
		}
		if s.ContentHash != "" || s.ByteSize != 0 {
			return fmt.Errorf("missing_on_source attachment must not carry content_hash or byte_size")
		}
		return nil
	default:
		return fmt.Errorf("invalid attachment state kind %q", s.Kind)
	}
}

type SessionAttachment struct {
	AttachmentID AttachmentID    `json:"attachment_id"`
	NodeID       NodeID          `json:"node_id"`
	MediaType    MediaType       `json:"media_type"`
	OriginalName string          `json:"original_name,omitempty"`
	OriginalPath string          `json:"original_path,omitempty"`
	State        AttachmentState `json:"state"`
}
