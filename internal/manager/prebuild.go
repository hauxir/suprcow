package manager

import (
	"context"
	"fmt"
	"log"
)

// prebuildJob is one PR's queued or running webhook build.
type prebuildJob struct {
	cancel context.CancelFunc
}

// startPrebuild builds a PR's images in the background when `prebuild` is on,
// so the first visit finds them in the build cache and only has to start
// containers. It replaces any build already queued or running for the PR.
func (m *Manager) startPrebuild(pr int, sha string) {
	if !m.cfg.Prebuild {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &prebuildJob{cancel: cancel}

	m.mu.Lock()
	if old := m.prebuilds[pr]; old != nil {
		old.cancel()
	}
	m.prebuilds[pr] = job
	m.mu.Unlock()

	m.prebuildWG.Add(1)
	go func() {
		defer m.prebuildWG.Done()
		defer func() {
			cancel()
			m.mu.Lock()
			if m.prebuilds[pr] == job {
				delete(m.prebuilds, pr)
			}
			m.mu.Unlock()
		}()
		// A cancelled build was replaced or is no longer wanted: not a failure.
		if err := m.prebuild(ctx, pr, sha); err != nil && ctx.Err() == nil {
			log.Printf("prebuild pr=%d: %v", pr, err)
		}
	}()
}

// cancelPrebuild stops a PR's queued or running webhook build, if any.
func (m *Manager) cancelPrebuild(pr int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if job := m.prebuilds[pr]; job != nil {
		job.cancel()
	}
}

// prebuild checks out sha and builds the stack's images without starting
// anything. It holds the PR's lock while it runs, so a visit that arrives
// mid-build waits for it and then starts from the images it built.
func (m *Manager) prebuild(ctx context.Context, pr int, sha string) (err error) {
	// One build at a time, so a burst of pushes can't swamp the host. Wait for
	// the slot before taking the PR's lock: a queued build must not block a visit.
	select {
	case m.prebuildSem <- struct{}{}:
		defer func() { <-m.prebuildSem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	l := m.lockFor(pr)
	l.Lock()
	defer l.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	e, ok, err := m.store.Get(m.project, pr)
	if err != nil || !ok {
		return err
	}
	// Skip a SHA a later push replaced, and a stack that came up while this
	// build was queued (its spawn built the images itself).
	if e.SHA != sha || e.IsLive() {
		return nil
	}

	ph := startPhases()
	defer func() {
		last, summary := ph.finish()
		switch {
		case err == nil:
			log.Printf("prebuild pr=%d sha=%.7s lite=%t ok: %s", pr, sha, e.Lite, summary)
		case ctx.Err() != nil:
			log.Printf("prebuild pr=%d sha=%.7s lite=%t cancelled in %s: %s", pr, sha, e.Lite, last, summary)
		default:
			log.Printf("prebuild pr=%d sha=%.7s lite=%t failed in %s: %s", pr, sha, e.Lite, last, summary)
		}
	}()

	// The git steps take about a second and must not be killed half way (a
	// killed reset leaves the worktree's index locked), so only the build can
	// be cancelled.
	spec, err := m.prepare(context.WithoutCancel(ctx), e, ph)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	ph.begin("build")
	if err := m.backend.Build(ctx, spec); err != nil {
		return fmt.Errorf("compose build: %w", err)
	}
	return nil
}
