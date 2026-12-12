package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
)

// ErrSessionBusy is returned when waiting for an in-flight turn on the same
// session is cancelled (client disconnect or turn timeout). Fail-closed and
// client-correctable: retry once the running turn finishes.
var ErrSessionBusy = errors.New("builtin session has a turn in flight")

// ErrSessionLimitExceeded is returned when an agent is at its session cap and
// no idle session can be evicted. Fail-closed: the new session is rejected,
// never queued.
var ErrSessionLimitExceeded = errors.New("builtin agent session limit exceeded")

// Sessions are in-memory conversation histories. A gateway restart or
// eviction drops the conversation.
//
// Turns on the SAME session are serialized: each session carries a serial
// slot held for the whole turn, so a later turn always sees the earlier
// turn's exchange and appends in execution order. The wait is context-aware
// and happens BEFORE the agent concurrency semaphore is taken, so waiting
// same-session turns never occupy max_concurrent_turns slots.
const (
	sessionIdleTTL      = time.Hour
	maxSessionsPerAgent = 128
	// maxSessionMessages bounds one session's history; the oldest messages are
	// dropped beyond it.
	maxSessionMessages = 200
	maxSessionBytes    = 4 << 20
)

type session struct {
	id    string
	owner string
	// serial is a capacity-1 slot held for the full duration of a turn on
	// this session; acquisition selects against the caller's context.
	serial chan struct{}
	// busy counts turns holding or waiting on serial; the evictor skips busy
	// sessions. Guarded by the store mutex.
	busy int
	// pendingPermission pins a suspended interactive turn's session while no
	// turn holds serial. Without this pin the TTL/cap evictors can delete the
	// history and task board before the checkpoint is resumed.
	pendingPermission string

	messages   []*schema.Message
	lastAccess time.Time
	// taskBoard is the session's plantask storage, created lazily when the
	// agent enables the plantask middleware. Evicted with the session.
	taskBoard *planTaskBoard
}

// sessionStore keys sessions by agent id then session id. It survives
// metadata updates. Runtime changes retire the old owner and conversation.
type sessionStore struct {
	mu     sync.Mutex
	agents map[string]map[string]*session
}

func newSessionStore() *sessionStore {
	return &sessionStore{agents: map[string]map[string]*session{}}
}

// sessionHandle is one turn's exclusive hold on a session. Always release
// it after the turn, including when the final event cannot be delivered.
type sessionHandle struct {
	store *sessionStore
	sess  *session
}

// Fence creation with definition publication and admission. A rejected new
// turn must never reserve an ID or evict a conversation. Existing sessions
// wait for their serial slot before competing for agent capacity.
func (h *Host) beginSession(ctx context.Context, agentID, sessionID, owner string, version DefinitionVersion, limit int) (*sessionHandle, []*schema.Message, error) {
	h.mu.Lock()
	if h.closed || h.tracked && h.versions[agentID] != version {
		h.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: builtin definition retired", ErrInvalidRequest)
	}
	canCreate := limit == 0 || h.active[agentID] < limit
	sess, created, err := h.sessions.reserve(ctx, agentID, sessionID, owner, canCreate)
	if created && limit > 0 {
		h.active[agentID]++
	}
	h.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	handle := &sessionHandle{store: h.sessions, sess: sess}
	if created {
		return handle, nil, nil
	}
	select {
	case sess.serial <- struct{}{}:
	case <-ctx.Done():
		h.sessions.mu.Lock()
		sess.busy--
		h.sessions.mu.Unlock()
		return nil, nil, fmt.Errorf("%w: %v", ErrSessionBusy, ctx.Err())
	}
	if limit > 0 && !h.admit(agentID, limit) {
		handle.release()
		return nil, nil, ErrTurnLimitExceeded
	}
	return handle, append([]*schema.Message(nil), sess.messages...), nil
}

func (s *sessionStore) reserve(ctx context.Context, agentID, sessionID, owner string, canCreate bool) (*session, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	byID := s.agents[agentID]
	s.evictExpiredLocked(byID)
	if sess := byID[sessionID]; sess != nil {
		if sess.owner != owner {
			return nil, false, fmt.Errorf("%w: session unavailable", ErrInvalidRequest)
		}
		sess.busy++
		return sess, false, nil
	}
	if !canCreate {
		return nil, false, ErrTurnLimitExceeded
	}
	if byID == nil {
		byID = map[string]*session{}
		s.agents[agentID] = byID
	}
	s.evictForCapLocked(byID)
	if len(byID) >= maxSessionsPerAgent {
		return nil, false, ErrSessionLimitExceeded
	}
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	sess := &session{id: sessionID, owner: owner, serial: make(chan struct{}, 1), busy: 1, lastAccess: time.Now()}
	sess.serial <- struct{}{}
	byID[sessionID] = sess
	return sess, true, nil
}

// Retain a suffix of complete turns. Never start the next request with
// an orphaned tool result or keep half of an oversized exchange.
func trimHistory(messages []*schema.Message) []*schema.Message {
	start, size := len(messages), 0
	for i := len(messages) - 1; i >= 0 && len(messages)-i <= maxSessionMessages; i-- {
		raw, err := json.Marshal(messages[i])
		if err != nil || messages[i] == nil || len(raw) > maxSessionBytes-size {
			break
		}
		size += len(raw)
		if messages[i].Role == schema.User {
			start = i
		}
	}
	return append([]*schema.Message(nil), messages[start:]...)
}

func (h *sessionHandle) commit(history []*schema.Message) {
	// The serial slot protects messages. Encoding outside store.mu lets
	// unrelated sessions proceed during size accounting.
	h.sess.messages = trimHistory(history)
}

func (h *sessionHandle) release() {
	h.store.mu.Lock()
	h.sess.lastAccess = time.Now()
	h.sess.busy--
	h.store.mu.Unlock()
	<-h.sess.serial
}

func (h *sessionHandle) sessionID() string {
	return h.sess.id
}

// board returns the session's plantask storage, creating it on first use.
func (h *sessionHandle) board() *planTaskBoard {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	if h.sess.taskBoard == nil {
		h.sess.taskBoard = newPlanTaskBoard()
	}
	return h.sess.taskBoard
}

// Pin by request identity. Late cleanup of one approval must never unpin
// a later round on the same session.
func (h *sessionHandle) pin(id string) {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	h.sess.pendingPermission = id
}

func (h *sessionHandle) pendingID() string {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	return h.sess.pendingPermission
}

func (s *sessionStore) unpin(p *pendingPermission) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unpinLocked(p)
}

func (s *sessionStore) unpinLocked(p *pendingPermission) {
	if sess := s.agents[p.agentID][p.sessionID]; sess != nil && sess.pendingPermission == p.requestID {
		sess.pendingPermission = ""
	}
}

// evictExpiredLocked drops sessions idle past the TTL. Sessions with turns in
// flight or waiting are never evicted. Caller holds s.mu.
func (s *sessionStore) evictExpiredLocked(byID map[string]*session) {
	now := time.Now()
	for id, sess := range byID {
		if sess.busy == 0 && sess.pendingPermission == "" && now.Sub(sess.lastAccess) > sessionIdleTTL {
			delete(byID, id)
		}
	}
}

// evictForCapLocked makes room for one new session by dropping the oldest
// idle sessions. It runs only on the create path so reusing an existing
// session never evicts a neighbor (or, before the busy marker existed, the
// reused session itself). Caller holds s.mu.
func (s *sessionStore) evictForCapLocked(byID map[string]*session) {
	for len(byID) >= maxSessionsPerAgent {
		oldestID := ""
		var oldest time.Time
		for id, sess := range byID {
			if sess.busy > 0 || sess.pendingPermission != "" {
				continue
			}
			if oldestID == "" || sess.lastAccess.Before(oldest) {
				oldestID = id
				oldest = sess.lastAccess
			}
		}
		if oldestID == "" {
			return
		}
		delete(byID, oldestID)
	}
}

// sessionCount reports live sessions for one agent (workspace view).
func (s *sessionStore) sessionCount(agentID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.agents[agentID])
}
