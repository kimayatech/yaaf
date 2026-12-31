package spec

import (
	"strings"
	"testing"
)

func TestValidateChecks(t *testing.T) {
	for want, checks := range map[string][]Check{
		"":                 {{Name: "Tests", Command: "make test", Path: "shop/web", TimeoutSec: 3600}, {Name: "Lint", Command: "make lint"}},
		"needs a name":     {{Command: "true"}},
		"needs a command":  {{Name: "Tests", Command: " "}},
		"two checks":       {{Name: "a", Command: "true"}, {Name: "a", Command: "true"}},
		"must be a folder": {{Name: "a", Command: "true", Path: "../other"}},
		"timeoutSec":       {{Name: "a", Command: "true", TimeoutSec: 3601}},
		"at most 10":       make([]Check, 11),
	} {
		if err := ValidateChecks(checks); (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("want %q: %v", want, err)
		}
	}
}
