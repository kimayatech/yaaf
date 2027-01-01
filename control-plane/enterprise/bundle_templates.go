package enterprise

import (
	"embed"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

//go:embed bundle_templates/*.json
var bundleTemplateFiles embed.FS

// bundleTemplateOrder is the order the templates are offered in.
var bundleTemplateOrder = []string{"support-assistant", "customer-support", "hr-ops", "it-ops", "field-ops", "software-factory", "ops-copilot", "scheduled-reporter"}

// BundleTemplates are the bundles that come with yaaf: starting points a workspace applies
// as they are and then changes. Their agents name no harness or model; whoever applies one
// chooses them.
func BundleTemplates() []Bundle {
	entries, err := bundleTemplateFiles.ReadDir("bundle_templates")
	if err != nil {
		panic(err)
	}
	var out []Bundle
	for _, e := range entries {
		raw, err := bundleTemplateFiles.ReadFile("bundle_templates/" + e.Name())
		if err != nil {
			panic(err)
		}
		var b Bundle
		if err := json.Unmarshal(raw, &b); err != nil {
			panic(fmt.Sprintf("bundle template %s: %v", e.Name(), err))
		}
		out = append(out, b)
	}
	rank := func(b Bundle) int {
		if i := slices.Index(bundleTemplateOrder, b.Name); i >= 0 {
			return i
		}
		return len(bundleTemplateOrder)
	}
	slices.SortStableFunc(out, func(a, b Bundle) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out
}
