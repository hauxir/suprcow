// Package store persists Environment records so the daemon survives restarts
// and can reconcile against Docker on boot.
package store

import "github.com/hauxir/suprcow/internal/env"

// Store is the persistence interface for environments. Implementations must be
// safe for concurrent use.
type Store interface {
	// Get returns the environment for (project, pr), or ok=false if absent.
	Get(project string, pr int) (*env.Environment, bool, error)
	// Put inserts or replaces an environment.
	Put(e *env.Environment) error
	// Delete removes an environment record (used on PR teardown).
	Delete(project string, pr int) error
	// List returns all known environments.
	List() ([]*env.Environment, error)

	// Share IDs live apart from environment records: a spawn holds its record
	// for minutes and writes it back, which would undo a concurrent revoke.

	// GetShareID returns the PR's current share ID, or "" if it has none.
	GetShareID(project string, pr int) (string, error)
	// PutShareID sets the PR's share ID.
	PutShareID(project string, pr int, id string) error
	// DeleteShareID removes the PR's share ID (no-op if absent).
	DeleteShareID(project string, pr int) error

	// Close releases resources.
	Close() error
}
