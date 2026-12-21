package plugin

import (
	"github.com/ethpandaops/spamoor/plugins/pq-registration/registration"
	"github.com/ethpandaops/spamoor/scenario"
)

// PluginDescriptor defines the plugin metadata and scenarios.
var PluginDescriptor = scenario.PluginDescriptor{
	Name:        "pq-registration",
	Description: "EIP-8483 post-quantum registration requests",
	Categories: []*scenario.Category{
		{
			Name:        "Post-Quantum",
			Description: "Post-quantum migration scenarios",
			Descriptors: []*scenario.Descriptor{
				&registration.ScenarioDescriptor,
			},
		},
	},
}
