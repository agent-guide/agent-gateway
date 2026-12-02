package provider

type ModelCapabilitySource string

const (
	// ModelCapabilityReported marks an upstream model's capability values, including an all-zero result.
	ModelCapabilityReported ModelCapabilitySource = "model"
	// ModelCapabilityDefault tells the catalog to use the configured Provider's capability summary.
	ModelCapabilityDefault ModelCapabilitySource = "provider_defaults"
)

// ModelInfo describes a model available from a provider.
type ModelInfo struct {
	ID               string
	Name             string
	DisplayName      string
	Description      string
	Capabilities     ModelCapabilities
	CapabilitySource ModelCapabilitySource
}

// Usage contains token consumption information. TotalTokens is the
// upstream-reported total when available and InputTokens+OutputTokens
// otherwise. CachedTokens counts the prompt tokens served from a
// provider-side cache (a subset of InputTokens); ReasoningTokens counts
// completion tokens spent on reasoning (a subset of OutputTokens). The
// detail fields are zero when the upstream does not report them.
type Usage struct {
	InputTokens     int
	OutputTokens    int
	TotalTokens     int
	CachedTokens    int
	ReasoningTokens int
}
