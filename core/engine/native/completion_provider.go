package native

import "context"

// ProviderCapabilities identifies the wire constraints for a completion path.
type ProviderCapabilities struct {
	StrictSessionSchema bool
	RequiresMaxTokens   bool
}

// CompletionProvider is the interface used by extraction. Probing remains on Completer.
type CompletionProvider interface {
	Capabilities() ProviderCapabilities
	Complete(context.Context, CompletionRequest) (CompletionResponse, error)
}

type bridgeCompletionProvider struct{ Completer }

func (bridgeCompletionProvider) Capabilities() ProviderCapabilities { return ProviderCapabilities{} }

type httpCompletionProvider struct {
	http      HTTPCompleter
	bridge    bool
	anthropic bool
}

func (p httpCompletionProvider) Capabilities() ProviderCapabilities {
	return ProviderCapabilities{
		StrictSessionSchema: !p.bridge,
		RequiresMaxTokens:   p.anthropic,
	}
}

func (h HTTPCompleter) provider(cfg map[string]any) httpCompletionProvider {
	provider := httpCompletionProvider{http: h, bridge: field(cfg, "mode") == "agent_bridge"}
	if u, err := completionURL(field(cfg, "endpoint")); err == nil && !provider.bridge {
		provider.anthropic = anthropicEndpoint(field(cfg, "provider"), u.Path)
	}
	return provider
}
