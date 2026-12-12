package virtualkey

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/agent-guide/agent-gateway/pkg/configmgr"
	"github.com/agent-guide/agent-gateway/pkg/configstore"
)

var (
	ErrVirtualKeyNotCarried    = errors.New("virtual key is not carried")
	ErrVirtualKeyNotConfigured = errors.New("virtual key is not configured")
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
			PrepareCreate: func(key VirtualKey) (any, VirtualKey, error) {
				if key.ID == "" {
					return nil, VirtualKey{}, fmt.Errorf("id is required")
				}
				if key.Key == "" {
					return nil, VirtualKey{}, fmt.Errorf("key is required")
				}
				if err := key.ValidateConfiguration(); err != nil {
					return nil, VirtualKey{}, err
				}
				key.NormalizeTimestamps(time.Now().UTC())
				return storedVirtualKey{key: &key, tag: key.Tag}, key, nil
			},
			PrepareUpdate: func(id string, current VirtualKey, key VirtualKey) (any, VirtualKey, error) {
				key.PreserveGrantRequirement(current)
				if err := key.ValidateConfiguration(); err != nil {
					return nil, VirtualKey{}, err
				}
				key.ID = id
				key.Key = current.Key
				key.CreatedAt = current.CreatedAt
				key.UpdatedAt = time.Now().UTC()
				return &key, key, nil
			},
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
	m.cacheDynamicKey(virtualKey.ID, virtualKey.Key)
	m.limiters.remember(virtualKey)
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
	m.cacheDynamicKey(virtualKey.ID, virtualKey.Key)
	m.limiters.remember(virtualKey)
	return cloneVirtualKey(virtualKey), nil
}

func (m *VirtualKeyManager) List(ctx context.Context, opts VirtualKeyListOptions) ([]VirtualKey, error) {
	m.cacheFills.RLock()
	defer m.cacheFills.RUnlock()
	keys, err := m.base.List(ctx, configmgr.ListQuery{Tag: opts.Tag})
	if err != nil {
		return nil, err
	}

	cached := make(map[string]VirtualKey, len(keys))
	for _, key := range keys {
		cached[key.ID] = key
	}
	m.cacheDynamicKeys(cached)
	for _, key := range keys {
		m.limiters.remember(key)
	}
	for i := range keys {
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
	m.cacheFills.Lock()
	err := m.base.Create(ctx, key)
	m.cacheFills.Unlock()
	if err != nil {
		return err
	}
	m.cacheDynamicKey(key.ID, key.Key)
	m.limiters.remove(ctx, key.ID, key.RateLimits, false)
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
		m.cacheFills.Lock()
		err = m.base.Update(ctx, id, key)
		m.cacheFills.Unlock()
		if err != nil {
			return err
		}
		if !rateLimitsEqual(current.RateLimits, key.RateLimits) {
			m.limiters.remove(ctx, id, key.RateLimits, false)
		}
		return nil
	})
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

	m.mu.Lock()
	delete(m.dynamicKeyIndex, current.Key)
	m.mu.Unlock()
	m.limiters.remove(ctx, id, nil, true)
	return nil
}

// cacheDynamicKey indexes a virtual key's bearer value -> id. It takes only the
// immutable scalar identity fields, never the full VirtualKey, so it cannot
// alias the cached object's mutable slices or policy pointers even if the
// caller passes an un-cloned cached value.
func (m *VirtualKeyManager) cacheDynamicKey(id, bearerKey string) {
	if id == "" || bearerKey == "" {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dynamicKeyIndex == nil {
		m.dynamicKeyIndex = map[string]string{}
	}
	m.dynamicKeyIndex[bearerKey] = id
}

func (m *VirtualKeyManager) cacheDynamicKeys(keys map[string]VirtualKey) {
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
	if len(key.AllowedRouteIDs) > 0 {
		key.AllowedRouteIDs = append([]string(nil), key.AllowedRouteIDs...)
	}
	key.RateLimits = cloneRateLimits(key.RateLimits)
	return key
}

func cloneRateLimits(limits *VirtualKeyRateLimits) *VirtualKeyRateLimits {
	if limits == nil {
		return nil
	}
	cloned := *limits
	if limits.LLM != nil {
		value := *limits.LLM
		cloned.LLM = &value
	}
	if limits.MCP != nil {
		value := *limits.MCP
		cloned.MCP = &value
	}
	if limits.Agent != nil {
		value := *limits.Agent
		cloned.Agent = &value
	}
	return &cloned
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
