package scenarios

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// TestDefaultOptionsMarshalYAML marshals the default options of every registered
// scenario. yaml.v3 panics when two fields of a struct share a key.
func TestDefaultOptionsMarshalYAML(t *testing.T) {
	for _, name := range GetScenarioNames() {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("yaml.Marshal panicked: %v", r)
				}
			}()

			if _, err := yaml.Marshal(GetScenario(name).DefaultOptions); err != nil {
				t.Fatalf("yaml.Marshal failed: %v", err)
			}
		})
	}
}
