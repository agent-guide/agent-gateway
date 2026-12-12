package virtualkey

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/configstore"
)

// PreserveGrantRequirement applies the server's replacement rule. An
// omitted marker cannot turn a revoked key into an unrestricted one.
func (key *VirtualKey) PreserveGrantRequirement(current VirtualKey) {
	key.RouteGrantRequired = len(key.AllowedRouteIDs) == 0 && (current.RouteGrantRequired || key.RouteGrantRequired)
}

// RevokeRoutes removes matching grants without changing unrestricted keys.
// Empty allowlists normally grant all routes, so remember the loss of the
// last explicit grant independently of the administrator's disabled flag.
func (key *VirtualKey) RevokeRoutes(remove func(string) bool) bool {
	before := len(key.AllowedRouteIDs)
	key.AllowedRouteIDs = slices.DeleteFunc(key.AllowedRouteIDs, remove)
	if len(key.AllowedRouteIDs) == before {
		return false
	}
	if len(key.AllowedRouteIDs) == 0 {
		key.AllowedRouteIDs = nil
		key.Disabled = true
		key.RouteGrantRequired = true
	}
	return true
}

// RouteGrantRevoker wraps the route delete so the final check covers every
// write in the transaction, including changes caused by the delete itself.
type RouteGrantRevoker func(keys configstore.ConfigStore, deleteRoute func() error) error

// RevokeRouteGrants participates in the caller's route deletion transaction.
// Fence older cache fills at publication. Existing limiter generations
// remain valid because revocation changes neither key identity nor policy.
func (m *VirtualKeyManager) RevokeRouteGrants(ctx context.Context, id string, transact func(RouteGrantRevoker) error) error {
	m.mutations.Lock()
	defer m.mutations.Unlock()

	changed := map[string]VirtualKey{}
	err := transact(func(store configstore.ConfigStore, deleteRoute func() error) error {
		items, err := store.List(ctx)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		expected := make(map[string]VirtualKey, len(items))
		for _, item := range items {
			key, err := decodeVirtualKeyItem("", item)
			if err != nil {
				return err
			}
			if _, duplicate := expected[key.ID]; duplicate {
				return fmt.Errorf("duplicate stored virtual key ID %q", key.ID)
			}
			if key.RevokeRoutes(func(route string) bool { return route == id }) {
				key.UpdatedAt = now
				if err := store.Update(ctx, &key); err != nil {
					return fmt.Errorf("revoke route %q from virtual key %q: %w", id, key.ID, err)
				}
				changed[key.ID] = key
			}
			expected[key.ID] = key
		}
		if err := deleteRoute(); err != nil {
			return err
		}
		return verifyRevocation(ctx, store, expected, changed)
	})
	m.cacheFills.Lock()
	defer m.cacheFills.Unlock()
	if err != nil {
		// A commit error may have arrived after persistence. Force authoritative
		// reads for affected keys instead of assuming that it rolled back.
		for id := range changed {
			m.base.Evict(id)
		}
		return err
	}
	m.base.CacheMany(changed)
	return nil
}

// Verify the final inventory once all updates have run. A later write can
// affect a previously checked key, including its expiry or unrelated grants.
func verifyRevocation(ctx context.Context, store configstore.ConfigStore, expected, changed map[string]VirtualKey) error {
	items, err := store.List(ctx)
	if err != nil {
		return err
	}
	for _, item := range items {
		got, err := decodeVirtualKeyItem("", item)
		if err != nil {
			return err
		}
		want, found := expected[got.ID]
		if _, updated := changed[got.ID]; updated {
			want.UpdatedAt = got.UpdatedAt // assigned by the store
			changed[got.ID] = got
		}
		if !found || !reflect.DeepEqual(got, want) {
			return fmt.Errorf("cannot verify route revocation for virtual key %q", got.ID)
		}
		delete(expected, got.ID)
	}
	if len(expected) != 0 {
		return fmt.Errorf("missing virtual keys after route revocation")
	}
	return nil
}
