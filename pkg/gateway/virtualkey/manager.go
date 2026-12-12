package virtualkey

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/configmgr"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
)

var (
	ErrVirtualKeyNotCarried    = errors.New("virtual key is not carried")
	ErrVirtualKeyNotConfigured = errors.New("virtual key is not configured")
	ErrVirtualKeyExists        = errors.New("virtual key id already exists")
)

type VirtualKeyListOptions struct {
	Tag string
}

type VirtualKeyManager struct {
	base  *configmgr.BaseConfigManager[VirtualKey]
	store configstore.ConfigStore

	mu         sync.RWMutex
	mutations  sync.Mutex
	cacheFills sync.RWMutex
	guard      configmgr.MutationGuard[VirtualKey]

	dynamicKeyIndex map[string]string
	limiters        *limiterController
}

func NewVirtualKeyManager(store configstore.ConfigStore, guards ...configmgr.MutationGuard[VirtualKey]) *VirtualKeyManager {
	m := NewVirtualKeyManagerWithClock(store, nil)
	m.guard = configmgr.SelectMutationGuard(guards)
	return m
}

func NewVirtualKeyManagerWithClock(store configstore.ConfigStore, clock Clock) *VirtualKeyManager {
	return &VirtualKeyManager{
		base: configmgr.NewBaseConfigManager(store, configmgr.Definition[VirtualKey]{
			GetID:  virtualKeyID,
			Decode: decodeVirtualKeyItem,
			Clone:  cloneVirtualKey,
			MatchesListQuery: func(key VirtualKey, query configmgr.ListQuery) bool {
				return query.Tag == "" || key.Tag == query.Tag
			},
			NotConfiguredErr: func(string) error {
				return ErrVirtualKeyNotConfigured
			},
			StoreNilErr: func() error {
				return fmt.Errorf("virtual key store is not configured")
			},
		}),
		store:           store,
		dynamicKeyIndex: map[string]string{},
		limiters:        newLimiterController(clock),
	}
}

func (m *VirtualKeyManager) Reset() {
	m.mutations.Lock()
	defer m.mutations.Unlock()
	m.cacheFills.Lock()
	m.base.Reset()

	m.mu.Lock()
	m.dynamicKeyIndex = map[string]string{}
	m.mu.Unlock()
	m.cacheFills.Unlock()
	m.limiters.reset()
}

func (m *VirtualKeyManager) GetByKey(ctx context.Context, key string) (VirtualKey, error) {
	if key == "" {
		return VirtualKey{}, ErrVirtualKeyNotCarried
	}

	m.mu.RLock()
	dynamicID, ok := m.dynamicKeyIndex[key]
	store := m.store
	m.mu.RUnlock()

	if ok {
		if virtualKey, cached := m.base.GetCached(dynamicID); cached && virtualKey.Key == key {
			return virtualKey, nil
		}
	}

	if store == nil {
		return VirtualKey{}, ErrVirtualKeyNotConfigured
	}

	// Coordinate cache misses with publication, independently of potentially
	// slow limiter retirement. Cached bearer lookups use neither lock.
	m.cacheFills.RLock()
	defer m.cacheFills.RUnlock()
	item, err := store.GetByIndex(ctx, "key", key)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return VirtualKey{}, ErrVirtualKeyNotConfigured
		}
		return VirtualKey{}, fmt.Errorf("load virtual key by value: %w", err)
	}

	virtualKey, err := decodeVirtualKeyItem("", item)
	if err != nil {
		return VirtualKey{}, err
	}
	if virtualKey.Key != key {
		return VirtualKey{}, ErrVirtualKeyNotConfigured
	}
	m.base.Cache(virtualKey)
	m.cacheDynamicKeys(virtualKey)
	m.limiters.remember(ctx, virtualKey)
	return cloneVirtualKey(virtualKey), nil
}

func (m *VirtualKeyManager) GetByID(ctx context.Context, id string) (VirtualKey, error) {
	m.cacheFills.RLock()
	defer m.cacheFills.RUnlock()

	if id == "" {
		return VirtualKey{}, fmt.Errorf("id is required")
	}

	virtualKey, err := m.base.Get(ctx, id)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return VirtualKey{}, ErrVirtualKeyNotConfigured
		}
		if errors.Is(err, ErrVirtualKeyNotConfigured) {
			return VirtualKey{}, err
		}
		return VirtualKey{}, fmt.Errorf("load virtual key %q: %w", id, err)
	}
	m.cacheDynamicKeys(virtualKey)
	m.limiters.remember(ctx, virtualKey)
	return cloneVirtualKey(virtualKey), nil
}

func (m *VirtualKeyManager) List(ctx context.Context, opts VirtualKeyListOptions) ([]VirtualKey, error) {
	m.cacheFills.RLock()
	defer m.cacheFills.RUnlock()
	keys, err := m.base.List(ctx, configmgr.ListQuery{Tag: opts.Tag})
	if err != nil {
		return nil, err
	}

	m.cacheDynamicKeys(keys...)
	for i := range keys {
		m.limiters.remember(ctx, keys[i])
		keys[i] = cloneVirtualKey(keys[i])
	}
	return keys, nil
}

func (m *VirtualKeyManager) Create(ctx context.Context, key VirtualKey) error {
	key = cloneVirtualKey(key)
	return configmgr.GuardMutation(m.guard, ctx, configmgr.MutationCreate, key.ID, &key, func(ctx context.Context) error {
		return m.create(ctx, key)
	})
}

func (m *VirtualKeyManager) create(ctx context.Context, key VirtualKey) error {
	m.mutations.Lock()
	defer m.mutations.Unlock()
	// Serialize the identity check with writes, including for keys that
	// have not been loaded since startup.
	if _, err := m.GetByID(ctx, key.ID); err == nil {
		return ErrVirtualKeyExists
	} else if !errors.Is(err, ErrVirtualKeyNotConfigured) {
		return err
	}
	if key.Key == "" {
		return fmt.Errorf("key is required")
	}
	key.NormalizeTimestamps(time.Now().UTC())
	if err := m.persist(ctx, key, configmgr.MutationCreate); err != nil {
		return err
	}
	m.cacheDynamicKeys(key)
	m.limiters.publishPolicy(ctx, key.ID, key.RateLimits, false)
	return nil
}

func (m *VirtualKeyManager) Update(ctx context.Context, id string, key VirtualKey) error {
	return m.update(ctx, id, configmgr.MutationUpdate, cloneVirtualKey(key))
}

// MutationSetDisabled carries only the desired flag. Enabling must validate
// the current grants under the same coordinator as route deletion.
const MutationSetDisabled configmgr.MutationAction = "set_disabled"

func (m *VirtualKeyManager) SetDisabled(ctx context.Context, id string, disabled bool) error {
	return m.update(ctx, id, MutationSetDisabled, VirtualKey{Disabled: disabled})
}

func (m *VirtualKeyManager) update(ctx context.Context, id string, action configmgr.MutationAction, key VirtualKey) error {
	return configmgr.GuardMutation(m.guard, ctx, action, id, &key, func(ctx context.Context) error {
		m.mutations.Lock()
		defer m.mutations.Unlock()
		current, err := m.GetByID(ctx, id)
		if err != nil {
			return err
		}
		if action == MutationSetDisabled {
			current.Disabled = key.Disabled
			key = current
		}
		key.PreserveGrantRequirement(current)
		key.ID, key.Key = id, current.Key
		key.CreatedAt, key.UpdatedAt = current.CreatedAt, time.Now().UTC()
		if err := m.persist(ctx, key, configmgr.MutationUpdate); err != nil {
			return err
		}
		if !rateLimitsEqual(current.RateLimits, key.RateLimits) {
			m.limiters.publishPolicy(ctx, id, key.RateLimits, false)
		}
		return nil
	})
}

// persist runs under mutations. SQLite assigns its own timestamps, so read
// them in the write transaction before publishing the key to either lookup.
func (m *VirtualKeyManager) persist(ctx context.Context, key VirtualKey, action configmgr.MutationAction) error {
	if err := key.ValidateConfiguration(); err != nil {
		return err
	}
	if m.store == nil {
		return fmt.Errorf("virtual key store is not configured")
	}
	m.cacheFills.Lock()
	defer m.cacheFills.Unlock()
	write := func(store configstore.ConfigStore) error {
		if action == configmgr.MutationCreate {
			return store.Create(ctx, storedVirtualKey{key: &key, tag: key.Tag})
		}
		return store.Update(ctx, &key)
	}
	if tx, ok := m.store.(configstore.TransactionalStore); ok {
		verified := false
		err := tx.Transaction(ctx, func(store configstore.ConfigStore) error {
			if err := write(store); err != nil {
				return err
			}
			item, err := store.Get(ctx, key.ID)
			if err != nil {
				return err
			}
			stored, err := decodeVirtualKeyItem(key.ID, item)
			if err != nil {
				return err
			}
			key.CreatedAt, key.UpdatedAt = stored.CreatedAt, stored.UpdatedAt
			if !key.ExpiresAt.Equal(stored.ExpiresAt) {
				return fmt.Errorf("cannot verify virtual key expiry for %q", key.ID)
			}
			key.ExpiresAt = stored.ExpiresAt
			if !reflect.DeepEqual(key, stored) {
				return fmt.Errorf("cannot verify virtual key %q", key.ID)
			}
			verified = true
			return nil
		})
		if err != nil {
			if verified {
				// The commit outcome is uncertain. Do not serve stale grants.
				m.limiters.suspend(key.ID)
				m.base.Evict(key.ID)
				m.forgetBearer(key.Key)
			}
			return err
		}
	} else if err := write(m.store); err != nil {
		return err
	}
	m.base.Cache(key)
	return nil
}

func (m *VirtualKeyManager) Admit(ctx context.Context, key VirtualKey, dimension RateLimitDimension) (Admission, error) {
	if m == nil || m.limiters == nil {
		return Admission{}, fmt.Errorf("virtual key limiter is not configured")
	}
	return m.limiters.admit(ctx, key, dimension)
}

type storedVirtualKey struct {
	key any
	tag string
}

func (k storedVirtualKey) ConfigStoreObject() any {
	return k.key
}

func (k storedVirtualKey) ConfigStoreTag() string {
	return k.tag
}

func (m *VirtualKeyManager) Delete(ctx context.Context, id string) error {
	m.mutations.Lock()
	defer m.mutations.Unlock()
	if id == "" {
		return fmt.Errorf("id is required")
	}

	current, err := m.GetByID(ctx, id)
	if err != nil {
		return err
	}
	m.cacheFills.Lock()
	err = m.base.Delete(ctx, id)
	m.cacheFills.Unlock()
	if err != nil {
		return err
	}

	m.forgetBearer(current.Key)
	m.limiters.publishPolicy(ctx, id, nil, true)
	return nil
}

// Force a full cache fill even if a subsequent route revocation warms the
// ID cache before the next request can reconcile a suspended policy.
func (m *VirtualKeyManager) forgetBearer(key string) {
	m.mu.Lock()
	delete(m.dynamicKeyIndex, key)
	m.mu.Unlock()
}

// The bearer index retains only immutable scalar identities.
func (m *VirtualKeyManager) cacheDynamicKeys(keys ...VirtualKey) {
	if len(keys) == 0 {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dynamicKeyIndex == nil {
		m.dynamicKeyIndex = map[string]string{}
	}
	for _, key := range keys {
		if key.ID == "" || key.Key == "" {
			continue
		}
		m.dynamicKeyIndex[key.Key] = key.ID
	}
}

func decodeVirtualKeyItem(keyID string, item any) (VirtualKey, error) {
	virtualKey, ok := item.(*VirtualKey)
	if !ok || virtualKey == nil || virtualKey.ID == "" || virtualKey.Key == "" {
		if keyID == "" {
			keyID = "<unknown>"
		}
		return VirtualKey{}, fmt.Errorf("virtual key %q has unexpected type %T", keyID, item)
	}

	if keyID != "" && virtualKey.ID != keyID {
		return VirtualKey{}, fmt.Errorf("stored virtual key ID does not match requested ID %q", keyID)
	}
	return cloneVirtualKey(*virtualKey), nil
}

func cloneVirtualKey(key VirtualKey) VirtualKey {
	key.AllowedRouteIDs = append([]string(nil), key.AllowedRouteIDs...)
	key.RateLimits = key.RateLimits.Clone()
	return key
}

func rateLimitsEqual(a, b *VirtualKeyRateLimits) bool {
	if a == nil || b == nil {
		return a == b
	}
	return rateLimitEqual(a.LLM, b.LLM) &&
		rateLimitEqual(a.MCP, b.MCP) &&
		rateLimitEqual(a.Agent, b.Agent)
}

func rateLimitEqual(a, b *RateLimit) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func virtualKeyID(key VirtualKey) string {
	return key.ID
}
