package manager

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
)

// ShareID returns the ID that a PR's share links must carry to be valid. It
// reports false when the PR is unknown or has no live links.
func (m *Manager) ShareID(pr int) (string, bool) {
	if _, ok := m.Get(pr); !ok {
		return "", false
	}
	id, err := m.store.GetShareID(m.project, pr)
	if err != nil {
		log.Printf("share id pr=%d: %v", pr, err)
		return "", false
	}
	return id, id != ""
}

// EnsureShareID returns the PR's share ID, creating a random one if needed.
func (m *Manager) EnsureShareID(pr int) (string, error) {
	m.shareMu.Lock()
	defer m.shareMu.Unlock()

	if _, ok, err := m.store.Get(m.project, pr); err != nil {
		return "", err
	} else if !ok {
		return "", ErrUnknownPR
	}
	id, err := m.store.GetShareID(m.project, pr)
	if err != nil || id != "" {
		return id, err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate share id: %w", err)
	}
	id = hex.EncodeToString(b)
	return id, m.store.PutShareID(m.project, pr, id)
}

// RevokeShares invalidates every share link issued for a PR and disconnects
// guests who are already connected.
func (m *Manager) RevokeShares(pr int) error {
	m.shareMu.Lock()
	err := m.store.DeleteShareID(m.project, pr)
	revoked := m.onSharesRevoked
	m.shareMu.Unlock()
	if err != nil {
		return err
	}
	if revoked != nil {
		revoked(pr)
	}
	return nil
}

// OnSharesRevoked registers fn to run after every successful RevokeShares,
// whether a member revoked the links or the PR closed.
func (m *Manager) OnSharesRevoked(fn func(pr int)) {
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	m.onSharesRevoked = fn
}
