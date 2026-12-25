package claudeagent

import "github.com/Phong95/aec-agent-go/components/llmhub"

// init registers the factory in the default llm registry under "claude-agent". Importing
// this package is how a host turns the provider on; providers/all leaves it out.
func init() {
	llmhub.RegisterProvider(providerName, func(cfg llmhub.ProviderConfig) (llmhub.Provider, error) {
		p, err := New(cfg)
		if err != nil {
			return nil, err
		}
		return p, nil
	})
}
