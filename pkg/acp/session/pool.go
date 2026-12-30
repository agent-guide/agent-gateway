package session

import (
	"fmt"
	"sync"
	"time"
)

// PoolStats contains only gateway-wide counts. No scope or session data is exposed.
type PoolStats struct {
	Active, Idle, Starting, Readers, Closing, Limit int
	Rejections, InitializeFailures                  uint64
}

func (s PoolStats) Total() int {
	return s.Active + s.Idle + s.Starting + s.Readers + s.Closing
}

func (m *Manager) PoolStats() PoolStats {
	if m == nil {
		return PoolStats{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	stats := PoolStats{
		Limit:              m.pool.MaxTotalInstances,
		Starting:           m.starting,
		Readers:            m.readers,
		Closing:            m.closing,
		Rejections:         m.rejections,
		InitializeFailures: m.initializeFailures,
	}
	for scope := range m.instances {
		if m.active.IsActive(scope) {
			stats.Active++
		} else {
			stats.Idle++
		}
	}
	return stats
}

func (m *Manager) addPendingWriterLocked(owner string) {
	if m.pendingWriters == nil {
		m.pendingWriters = make(map[string]int)
	}
	m.pendingWriters[owner]++
}

func (m *Manager) releasePendingWriterLocked(owner string) {
	m.pendingWriters[owner]--
	if m.pendingWriters[owner] == 0 {
		delete(m.pendingWriters, owner)
	}
}

// Equivalent to PoolStats.Total without checking each writer's activity.
func (m *Manager) slotsUsedLocked() int {
	return len(m.instances) + m.starting + m.readers + m.closing
}

func (m *Manager) globalFullLocked() bool {
	return m.pool.MaxTotalInstances > 0 && m.slotsUsedLocked() >= m.pool.MaxTotalInstances
}

func (m *Manager) atCapacityLocked(cfg Config) bool {
	return m.globalFullLocked() || m.ownerFullLocked(cfg)
}

func (m *Manager) ownerFullLocked(cfg Config) bool {
	count := m.pendingWriters[cfg.OwnerID]
	if cfg.MaxInstances <= 0 || count+len(m.instances) < cfg.MaxInstances {
		return false
	}
	for _, item := range m.instances {
		if item != nil && item.instance != nil && item.instance.cfg.OwnerID == cfg.OwnerID {
			count++
		}
	}
	return count >= cfg.MaxInstances
}

// reclaimLocked detaches stale processes before a start and reports whether
// the pool is still full. Only a global shortage calls for a gateway-wide
// sweep. With spare capacity, session/load still needs its old writer gone.
func (m *Manager) reclaimLocked(cfg Config, sessionID string) (stale []*instance, full bool) {
	switch {
	case m.globalFullLocked():
		stale = m.collectIdleLocked("", "", time.Now())
	case m.ownerFullLocked(cfg):
		stale = m.collectIdleLocked(cfg.OwnerID, "", time.Now())
	case sessionID != "":
		return m.collectIdleLocked(cfg.OwnerID, sessionID, time.Now()), false
	default:
		return nil, false
	}
	return stale, m.atCapacityLocked(cfg)
}

// rejectLocked releases the pool lock before any process I/O.
func (m *Manager) rejectLocked(cfg Config, stale []*instance) error {
	m.rejections++
	global := m.globalFullLocked()
	m.unlockAndClose(stale)
	if global {
		return fmt.Errorf("%w: reached max_total_instances %d", ErrCapacityExceeded, m.pool.MaxTotalInstances)
	}
	return fmt.Errorf("%w: owner %q reached max_instances %d", ErrCapacityExceeded, cfg.OwnerID, cfg.MaxInstances)
}

// A concurrent cleanup can detach an expired writer or close an active writer
// before its subprocess releases the native session. Spare slots cannot make
// that session available. A turn already holds exclusive activity on its
// own scope, so a closed writer there belongs to a previous, finished turn.
func (m *Manager) sessionClosingLocked(ownerID, sessionID, acquiredScope string) bool {
	if sessionID == "" {
		return false
	}
	for inst := range m.detached {
		if inst.cfg.OwnerID == ownerID && inst.sessionID == sessionID {
			return true
		}
	}
	for scope, item := range m.instances {
		if scope != acquiredScope && item != nil && item.instance != nil &&
			item.instance.cfg.OwnerID == ownerID && item.instance.sessionID == sessionID &&
			item.instance.closed.Load() && m.active.IsActive(scope) {
			return true
		}
	}
	return false
}

// Transient readers share the gateway budget without displacing a live writer.
func (m *Manager) reserveReader(ownerID, fingerprint, sessionID string) error {
	m.mu.Lock()
	if !m.acceptsLocked(ownerID, fingerprint, true) {
		m.mu.Unlock()
		return ErrRuntimeConfigRetired
	}
	if m.sessionClosingLocked(ownerID, sessionID, "") {
		m.mu.Unlock()
		return ErrSessionBusy
	}
	// Readers can reclaim an expired session writer without a per-Agent cap.
	cfg := Config{OwnerID: ownerID}
	stale, full := m.reclaimLocked(cfg, sessionID)
	if full {
		return m.rejectLocked(cfg, stale)
	}
	m.readers++
	ok := false
	defer func() {
		if !ok {
			m.releaseReader()
		}
	}()
	m.unlockAndCloseCovered(stale, cleanupCoverage{global: true}) // Readers reserve only gateway capacity.
	if len(stale) > 0 && !m.accepts(ownerID, fingerprint, true) {
		return ErrRuntimeConfigRetired
	}
	ok = true
	return nil
}

func (m *Manager) releaseReader() {
	m.mu.Lock()
	m.readers--
	m.mu.Unlock()
}

// cleanupCoverage describes how much of a detached cleanup batch is already
// covered by the caller's own slot reservation.
type cleanupCoverage struct {
	global  bool   // caller holds one global slot (starting or readers)
	ownerID string // if non-empty, caller also holds one owner slot for this Agent
}

// A replacement already holds one global slot. Its writer reservation
// covers one detached writer only if both belong to the same Agent.
// A reader or a different Agent must leave the old owner's charge intact.
func (m *Manager) trackCleanupLocked(victims []*instance, cover cleanupCoverage) func() {
	if len(victims) == 0 {
		return func() {}
	}
	if m.detached == nil {
		m.detached = make(map[*instance]struct{})
	}
	// Track extra slots charged beyond the caller's coverage by count rather
	// than pinning specific victims, so capacity releases monotonically as
	// each process exits regardless of map order or exit timing.
	ownerPending := 0
	ownerCovered := false
	for _, inst := range victims {
		m.detached[inst] = struct{}{}
		if !ownerCovered && cover.ownerID != "" && cover.ownerID == inst.cfg.OwnerID {
			ownerCovered = true
			continue
		}
		m.addPendingWriterLocked(inst.cfg.OwnerID)
		if cover.ownerID != "" && cover.ownerID == inst.cfg.OwnerID {
			ownerPending++
		}
	}
	globalClosing := len(victims)
	if cover.global {
		globalClosing--
	}
	m.closing += globalClosing
	// Publish each exit independently. An unrelated adapter may still be
	// draining its pipes when this session is ready for another writer.
	closeOne := func(inst *instance) {
		defer func() {
			m.mu.Lock()
			delete(m.detached, inst)
			if globalClosing > 0 {
				globalClosing--
				m.closing--
			}
			if cover.ownerID != "" && inst.cfg.OwnerID == cover.ownerID {
				if ownerPending > 0 {
					ownerPending--
					m.releasePendingWriterLocked(inst.cfg.OwnerID)
				}
			} else {
				m.releasePendingWriterLocked(inst.cfg.OwnerID)
			}
			m.mu.Unlock()
		}()
		inst.close()
	}
	return sync.OnceFunc(func() {
		if len(victims) == 1 {
			closeOne(victims[0])
			return
		}
		var wg sync.WaitGroup
		for _, inst := range victims {
			wg.Go(func() { closeOne(inst) })
		}
		wg.Wait()
	})
}

func (m *Manager) unlockAndClose(victims []*instance) {
	m.unlockAndCloseCovered(victims, cleanupCoverage{})
}

func (m *Manager) unlockAndCloseCovered(victims []*instance, cover cleanupCoverage) {
	closeVictims := m.trackCleanupLocked(victims, cover)
	m.mu.Unlock()
	closeVictims()
}
