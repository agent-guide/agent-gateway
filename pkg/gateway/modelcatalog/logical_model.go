package modelcatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/agent-guide/agent-gateway/pkg/configmgr"
	"github.com/agent-guide/agent-gateway/pkg/llm/provider"
)

type SelectionStrategy string

const (
	SelectionAuto     SelectionStrategy = "auto"
	SelectionPriority SelectionStrategy = "priority"
	SelectionWeighted SelectionStrategy = "weighted"
)

type FallbackPolicy struct {
	Enabled bool `json:"enabled,omitempty"`
	MaxNum  int  `json:"max_num,omitempty"`
}

type ModelCandidate struct {
	ProviderID          string                   `json:"provider_id"`
	UpstreamModel       string                   `json:"upstream_model"`
	Weight              int                      `json:"weight,omitempty"`
	Priority            int                      `json:"priority,omitempty"`
	CapabilityOverrides ModelCapabilityOverrides `json:"capability_overrides,omitzero"`
}

// ModelCapabilityOverrides changes individual capabilities on one logical
// candidate. A nil field inherits the provider model's capability.
type ModelCapabilityOverrides struct {
	Streaming       *bool `json:"streaming,omitempty"`
	Tools           *bool `json:"tools,omitempty"`
	Vision          *bool `json:"vision,omitempty"`
	Embeddings      *bool `json:"embeddings,omitempty"`
	ContextWindow   *int  `json:"context_window,omitempty"`
	MaxOutputTokens *int  `json:"max_output_tokens,omitempty"`
}

func (o *ModelCapabilityOverrides) UnmarshalJSON(data []byte) error {
	type overrides ModelCapabilityOverrides
	var decoded overrides
	if err := decodeModelJSON(data, &decoded); err != nil {
		return err
	}
	*o = ModelCapabilityOverrides(decoded)
	return nil
}

func (o ModelCapabilityOverrides) Apply(caps provider.ModelCapabilities) provider.ModelCapabilities {
	caps.Streaming = withOverride(caps.Streaming, o.Streaming)
	caps.Tools = withOverride(caps.Tools, o.Tools)
	caps.Vision = withOverride(caps.Vision, o.Vision)
	caps.Embeddings = withOverride(caps.Embeddings, o.Embeddings)
	caps.ContextWindow = withOverride(caps.ContextWindow, o.ContextWindow)
	caps.MaxOutputTokens = withOverride(caps.MaxOutputTokens, o.MaxOutputTokens)
	return caps
}

func withOverride[T any](value T, override *T) T {
	if override != nil {
		return *override
	}
	return value
}

func copyOverride[T any](value *T) *T {
	if value == nil {
		return nil
	}
	return new(*value)
}

func (o ModelCapabilityOverrides) clone() ModelCapabilityOverrides {
	return ModelCapabilityOverrides{
		Streaming:       copyOverride(o.Streaming),
		Tools:           copyOverride(o.Tools),
		Vision:          copyOverride(o.Vision),
		Embeddings:      copyOverride(o.Embeddings),
		ContextWindow:   copyOverride(o.ContextWindow),
		MaxOutputTokens: copyOverride(o.MaxOutputTokens),
	}
}

// LogicalModel owns model scheduling independently of any HTTP ingress.
type LogicalModel struct {
	ReadOnly    bool              `json:"read_only,omitempty"`
	ID          string            `json:"id"`
	Description string            `json:"description,omitempty"`
	Disabled    bool              `json:"disabled"`
	Strategy    SelectionStrategy `json:"strategy,omitempty"`
	Fallback    FallbackPolicy    `json:"fallback,omitempty"`
	Candidates  []ModelCandidate  `json:"candidates"`
}

func (m *LogicalModel) Normalize() {
	m.ID = strings.TrimSpace(m.ID)
	if m.Strategy == "" {
		m.Strategy = SelectionAuto
	}
	for i := range m.Candidates {
		m.Candidates[i].ProviderID = strings.TrimSpace(m.Candidates[i].ProviderID)
		m.Candidates[i].UpstreamModel = strings.TrimSpace(m.Candidates[i].UpstreamModel)
	}
}
func (m LogicalModel) Validate() error {
	if m.ID == "" || strings.Contains(m.ID, "/") {
		return fmt.Errorf("logical model id must be nonempty and slash-free")
	}
	switch m.Strategy {
	case "", SelectionAuto, SelectionPriority, SelectionWeighted:
	default:
		return fmt.Errorf("invalid strategy %q", m.Strategy)
	}
	if m.Fallback.MaxNum < 0 || m.Fallback.MaxNum > 5 {
		return fmt.Errorf("fallback.max_num must be between 0 and 5")
	}
	if len(m.Candidates) == 0 || len(m.Candidates) > 1024 {
		return fmt.Errorf("logical model %q requires candidates", m.ID)
	}
	seen := map[[2]string]bool{}
	for _, c := range m.Candidates {
		key := [2]string{c.ProviderID, c.UpstreamModel}
		if c.ProviderID == "" || c.UpstreamModel == "" || seen[key] || c.Weight < 0 || c.Weight > 1000000 {
			return fmt.Errorf("logical model %q has an invalid or duplicate candidate", m.ID)
		}
		if withOverride(0, c.CapabilityOverrides.ContextWindow) < 0 || withOverride(0, c.CapabilityOverrides.MaxOutputTokens) < 0 {
			return fmt.Errorf("logical model %q candidate %q/%q has negative capability limits", m.ID, c.ProviderID, c.UpstreamModel)
		}
		seen[key] = true
	}
	return nil
}
func (m LogicalModel) Clone() LogicalModel {
	m.Candidates = append([]ModelCandidate(nil), m.Candidates...)
	for i := range m.Candidates {
		m.Candidates[i].CapabilityOverrides = m.Candidates[i].CapabilityOverrides.clone()
	}
	return m
}
func DecodeStoredLogicalModel(data []byte) (any, error) {
	var m LogicalModel
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	m.Normalize()
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

func (m *LogicalModel) UnmarshalJSON(data []byte) error {
	type value LogicalModel
	var v value
	if err := decodeModelJSON(data, &v); err != nil {
		return err
	}
	*m = LogicalModel(v)
	return nil
}

func (c *Catalog) ListLogicalModels(ctx context.Context) ([]LogicalModel, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]LogicalModel, 0, len(c.logicalModels))
	for _, m := range c.logicalModels {
		out = append(out, m.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (c *Catalog) GetLogicalModel(ctx context.Context, id string) (*LogicalModel, bool, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.logicalModels[id]
	if !ok {
		return nil, false, nil
	}
	v := m.Clone()
	return &v, true, nil
}

func (c *Catalog) CreateLogicalModel(ctx context.Context, m LogicalModel) error {
	return c.mutateLogical(ctx, configmgr.MutationCreate, m.ID, &m)
}

func (c *Catalog) UpdateLogicalModel(ctx context.Context, m LogicalModel) error {
	return c.mutateLogical(ctx, configmgr.MutationUpdate, m.ID, &m)
}

func (c *Catalog) DeleteLogicalModel(ctx context.Context, id string) error {
	return c.mutateLogical(ctx, configmgr.MutationDelete, id, nil)
}

func (c *Catalog) mutateLogical(ctx context.Context, action configmgr.MutationAction, id string, m *LogicalModel) error {
	if _, ok := c.staticLogicalModels[strings.TrimSpace(id)]; ok {
		return ErrStaticModelReadOnly
	}
	if m != nil {
		v := m.Clone()
		v.ReadOnly = false
		v.Normalize()
		if err := v.Validate(); err != nil {
			return err
		}
		m = &v
		id = v.ID
	}
	return configmgr.GuardMutation(c.logicalGuard, ctx, action, id, m, func(ctx context.Context) error {
		c.writeMu.Lock()
		defer c.writeMu.Unlock()
		if c.logicalStore == nil {
			return fmt.Errorf("logical model store is not configured")
		}
		var err error
		switch action {
		case configmgr.MutationCreate:
			err = c.logicalStore.Create(ctx, m)
		case configmgr.MutationUpdate:
			err = c.logicalStore.Update(ctx, m)
		case configmgr.MutationDelete:
			err = c.logicalStore.Delete(ctx, id)
		}
		if err != nil {
			return err
		}
		// Publish the committed object without introducing another failing I/O operation.
		c.mu.Lock()
		defer c.mu.Unlock()
		if action == configmgr.MutationDelete {
			delete(c.logicalModels, id)
		} else {
			c.logicalModels[id] = m.Clone()
		}
		return nil
	})
}
