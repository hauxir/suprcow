package manager

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
)

// closedShareID is stored in place of a share ID once a PR closes. It refuses
// new links until teardown has finished, however long that takes or if it fails.
// Real IDs are hex, so it can't collide with one.
const closedShareID = "closed"

// ErrPRClosed is returned when creating a link for a PR that has closed.
var ErrPRClosed = errors.New("PR is closed")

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
	return id, id != "" && id != closedShareID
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
	if err != nil {
		return "", err
	}
	if id == closedShareID {
		return "", ErrPRClosed
	}
	if id != "" {
		return id, nil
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
	return m.endShares(pr, func() error {
		id, err := m.store.GetShareID(m.project, pr)
		if err != nil || id == closedShareID { // keep the marker
			return err
		}
		return m.store.DeleteShareID(m.project, pr)
	})
}

// closeShares revokes a PR's links and refuses new ones until clearShares.
func (m *Manager) closeShares(pr int) error {
	return m.endShares(pr, func() error {
		return m.store.PutShareID(m.project, pr, closedShareID)
	})
}

// forgetShares drops all share state for a PR whose record is gone, so nothing
// comes back to life if it is reopened.
func (m *Manager) forgetShares(pr int) error {
	return m.endShares(pr, func() error {
		return m.store.DeleteShareID(m.project, pr)
	})
}

// endShares runs an update that invalidates a PR's links, then notifies.
func (m *Manager) endShares(pr int, update func() error) error {
	m.shareMu.Lock()
	err := update()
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

// clearShares lifts a PR's closed marker when the PR is open again or was never
// known. Live links are left alone.
func (m *Manager) clearShares(pr int) error {
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	id, err := m.store.GetShareID(m.project, pr)
	if err != nil || id != closedShareID {
		return err
	}
	return m.store.DeleteShareID(m.project, pr)
}

// OnSharesRevoked registers fn to run after every successful RevokeShares,
// whether a member revoked the links or the PR closed.
func (m *Manager) OnSharesRevoked(fn func(pr int)) {
	m.shareMu.Lock()
	defer m.shareMu.Unlock()
	m.onSharesRevoked = fn
}
