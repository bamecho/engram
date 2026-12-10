package domain

import (
	"errors"
	"fmt"
)

var (
	ErrSessionNotFound         = errors.New("session not found")
	ErrTargetHeadNotFound      = errors.New("target head node not found")
	ErrSourceMissing           = errors.New("source missing")
	ErrFidelityDowngradeBlocked = errors.New("fidelity downgrade blocked")
	ErrArchiveWriteLockBusy    = errors.New("archive write lock busy")
	ErrSourceUnreadable        = errors.New("source unreadable")
	ErrSourceCorrupted         = errors.New("source corrupted")
	ErrTreeInvariantViolation  = errors.New("tree invariant violation")
	ErrHasChildSubagents       = errors.New("session has child subagents")
)

type SourceUnreadableError struct {
	Path   string
	Reason string
	Err    error
}

func (e *SourceUnreadableError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("source unreadable (%s): %s", e.Path, e.Reason)
	}
	return fmt.Sprintf("source unreadable: %s", e.Reason)
}

func (e *SourceUnreadableError) Is(target error) bool {
	return target == ErrSourceUnreadable
}

func (e *SourceUnreadableError) Unwrap() error {
	return e.Err
}

type SourceCorruptedError struct {
	Path   string
	Reason string
	Err    error
}

func (e *SourceCorruptedError) Error() string {
	if e.Path != "" {
		return fmt.Sprintf("source corrupted (%s): %s", e.Path, e.Reason)
	}
	return fmt.Sprintf("source corrupted: %s", e.Reason)
}

func (e *SourceCorruptedError) Is(target error) bool {
	return target == ErrSourceCorrupted
}

func (e *SourceCorruptedError) Unwrap() error {
	return e.Err
}

type TreeInvariantViolationError struct {
	Reason string
}

func (e *TreeInvariantViolationError) Error() string {
	return fmt.Sprintf("tree invariant violation: %s", e.Reason)
}

func (e *TreeInvariantViolationError) Is(target error) bool {
	return target == ErrTreeInvariantViolation
}

type HasChildSubagentsError struct {
	SessionID SessionID
	ChildIDs  []SessionID
}

func (e *HasChildSubagentsError) Error() string {
	return fmt.Sprintf("session %s has %d child subagent(s)", e.SessionID, len(e.ChildIDs))
}

func (e *HasChildSubagentsError) Is(target error) bool {
	return target == ErrHasChildSubagents
}
