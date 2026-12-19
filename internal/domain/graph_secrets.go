package domain

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v3"
)

// SecretStepType is the step that declares a secret of a workflow; its
// "resource" setting holds the secret's YAML.
const SecretStepType = "infra.secret"

// NoSecretValues refuses a graph whose secret step writes the secret's
// values: they would be stored in the workflow, its versions and exports,
// which every member reads. Only the name and keys belong there; values
// are set on the secret itself.
func NoSecretValues(g Graph) error {
	for _, n := range g.Nodes {
		if n.Type != SecretStepType {
			continue
		}
		text, _ := n.Params["resource"].(string)
		if strings.TrimSpace(text) == "" {
			continue
		}
		var doc map[string]any
		if yaml.Unmarshal([]byte(text), &doc) != nil {
			continue // not YAML yet: publishing says so
		}
		if _, ok := doc["data"]; ok {
			return Invalid("graph", fmt.Sprintf("step %q: a secret's values are never written in a workflow; set them on the secret (capi infra secret edit NAME --data KEY=VALUE, or the Infrastructure page)", n.Name))
		}
	}
	return nil
}
