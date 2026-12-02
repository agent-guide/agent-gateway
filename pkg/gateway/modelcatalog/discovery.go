package modelcatalog

import (
	"context"
	"time"
)

type providerDiscovery struct {
	reportSequence uint64
	modelsSequence uint64
	report         []ProviderModelSnapshot
	models         map[string]ProviderModelSnapshot
}

// discoveryQueue is protected by the service mutex. One worker refreshes
// providers off the request path and exits when the queue is empty.
type discoveryQueue struct {
	ctx      context.Context
	cancel   context.CancelFunc
	started  bool
	done     chan struct{}
	watched  map[string]map[string]bool
	pending  map[string]bool
	sequence uint64
}

type ModelBinding struct {
	ProviderID    string
	UpstreamModel string
}

// StartDiscovery starts queued discovery after gateway assembly succeeds.
func StartDiscovery(svc Service) {
	s := svc.(*service)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.discovery.started = true
	s.startDiscoveryWorkerLocked()
}

// SetDiscoveryBindings tracks the published bindings that need discovered
// capabilities. It schedules work without waiting for the upstream.
func SetDiscoveryBindings(svc Service, bindings []ModelBinding) {
	s, ok := svc.(*service)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	needed := make(map[string]map[string]bool)
	for _, binding := range bindings {
		policy, configured := s.models[[2]string{binding.ProviderID, binding.UpstreamModel}]
		if !configured || (policy.Enabled && policy.CapabilityOverrides == nil) {
			if needed[binding.ProviderID] == nil {
				needed[binding.ProviderID] = make(map[string]bool)
			}
			needed[binding.ProviderID][binding.UpstreamModel] = true
		}
	}
	for providerID := range s.discovery.pending {
		if needed[providerID] == nil {
			delete(s.discovery.pending, providerID)
		}
	}
	for providerID, models := range needed {
		for upstreamModel := range models {
			_, discovered := s.snapshots[providerID].models[upstreamModel]
			if !discovered && !s.discovery.watched[providerID][upstreamModel] {
				s.queueDiscoveryLocked(providerID)
				break
			}
		}
	}
	s.discovery.watched = needed
}

// RediscoverProvider warms bindings after a committed provider change.
func RediscoverProvider(svc Service, providerID string) {
	if s, ok := svc.(*service); ok {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.discovery.watched[providerID] != nil {
			s.queueDiscoveryLocked(providerID)
		}
	}
}

func (s *service) queueDiscoveryLocked(providerID string) {
	if s.discovery.ctx.Err() != nil {
		return
	}
	if s.discovery.pending == nil {
		s.discovery.pending = map[string]bool{}
	}
	s.discovery.pending[providerID] = true
	s.startDiscoveryWorkerLocked()
}

func (s *service) startDiscoveryWorkerLocked() {
	if s.discovery.started && s.discovery.done == nil && len(s.discovery.pending) != 0 {
		s.discovery.done = make(chan struct{})
		go s.runDiscovery()
	}
}

func (s *service) runDiscovery() {
	for {
		s.mu.Lock()
		var id string
		for providerID := range s.discovery.pending {
			id = providerID
			delete(s.discovery.pending, id)
			break
		}
		if id == "" || s.discovery.ctx.Err() != nil {
			close(s.discovery.done)
			s.discovery.done = nil
			s.mu.Unlock()
			return
		}
		missing := false
		for model := range s.discovery.watched[id] {
			if _, discovered := s.snapshots[id].models[model]; !discovered {
				missing = true
				break
			}
		}
		s.mu.Unlock()

		if !missing {
			continue
		}
		ctx, cancel := context.WithTimeout(s.discovery.ctx, 5*time.Second)
		_ = s.RefreshProvider(ctx, id)
		cancel()
	}
}

// StopDiscovery cancels and joins the worker before the host closes storage.
func StopDiscovery(ctx context.Context, svc Service) error {
	s, ok := svc.(*service)
	if !ok {
		return nil
	}
	s.discovery.cancel()
	s.mu.RLock()
	done := s.discovery.done
	s.mu.RUnlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
