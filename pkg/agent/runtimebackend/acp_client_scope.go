package runtimebackend

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"

	agentexecution "github.com/agent-guide/agent-gateway/pkg/agent/execution"
)

func acpClientThread(scope, thread string) string {
	if scope == "" {
		return thread
	}
	raw, _ := json.Marshal([]string{scope, thread})
	digest := sha256.Sum256(raw)
	return "client:" + hex.EncodeToString(digest[:])
}

// Keep native ownership capacity independent from HTTP execution occupancy.
const acpSessionOwnerCap = 1024

type acpScopeKey struct{ agent, id string }
type acpSessionKey struct {
	agent, id  string
	generation uint64
}
type acpSessionOwner struct {
	scope  string
	access uint64
}

// Bind native identifiers to the authenticated dispatcher identity. Ownership
// is process-local; an identifier alone cannot restore it after restart or LRU
// eviction. The native ownership proof has its own bounded capacity and no
// expiry policy; it does not replace native session listing/pagination.
type acpClientScopes struct {
	mu          sync.Mutex
	sessions    map[acpSessionKey]acpSessionOwner
	permissions map[acpScopeKey]string
	sequence    uint64
}

func (s *acpClientScopes) rememberSession(key acpSessionKey, scope string) error {
	if scope == "" || key.id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessions == nil {
		s.sessions = make(map[acpSessionKey]acpSessionOwner)
	}
	if old, ok := s.sessions[key]; ok && old.scope != scope {
		return agentexecution.NewError(agentexecution.ErrorSessionNotFound, "session is not available to this client")
	}
	if _, exists := s.sessions[key]; !exists && len(s.sessions) >= acpSessionOwnerCap {
		var oldest acpSessionKey
		var access uint64
		first := true
		for candidate, entry := range s.sessions {
			if first || entry.access < access {
				oldest, access, first = candidate, entry.access, false
			}
		}
		delete(s.sessions, oldest)
	}
	s.sequence++
	s.sessions[key] = acpSessionOwner{scope, s.sequence}
	return nil
}
func (s *acpClientScopes) ownsSession(key acpSessionKey, scope string) bool {
	if scope == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.sessions[key]
	if !ok || entry.scope != scope {
		return false
	}
	s.sequence++
	entry.access = s.sequence
	s.sessions[key] = entry
	return true
}

func (s *acpClientScopes) pruneSessions(configs map[string]acpAgentConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.sessions {
		if configs[key.agent].config.Generation != key.generation {
			delete(s.sessions, key)
		}
	}
}

func (s *acpClientScopes) bindPermission(agent, id, scope string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.permissions == nil {
		s.permissions = make(map[acpScopeKey]string)
	}
	s.permissions[acpScopeKey{agent, id}] = scope
}
func (s *acpClientScopes) forgetPermission(agent, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.permissions, acpScopeKey{agent, id})
}
func (s *acpClientScopes) ownsPermission(agent, id, scope string) bool {
	if scope == "" {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	owner, ok := s.permissions[acpScopeKey{agent, id}]
	return ok && owner == scope
}
