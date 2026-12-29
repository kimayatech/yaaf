package version

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A release publishes images, packages and docs under one version. Prereleases have
// no "latest" image tag, so a stale or floating tag breaks the install commands.
func TestReleaseVersionIsConsistent(t *testing.T) {
	read := func(path string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(path)))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for path, want := range map[string]string{
		"ui-kit/package.json":                    `"version": "` + Version + `"`,
		"clients/js/package.json":                `"version": "` + Version + `"`,
		"examples/embed-javascript/package.json": `"@yaaf-ai/client": "` + Version + `"`,
		"examples/embed-vue/package.json":        `"@yaaf-ai/client": "` + Version + `"`,
		"studio/package.json":                    `"@yaaf-ai/react": "` + Version + `"`,
		"examples/embed-quickstart/package.json": `"@yaaf-ai/react": "` + Version + `"`,
		"clients/python/pyproject.toml":          `version = "` + Version + `"`,
		"deploy/helm/yaaf/Chart.yaml":            `appVersion: "` + Version + `"`,
		"deploy/helm/yaaf-dataplane/Chart.yaml":  `appVersion: "` + Version + `"`,
	} {
		if !strings.Contains(read(path), want) {
			t.Errorf("%s does not contain %s", path, want)
		}
	}
	image := regexp.MustCompile(`ghcr\.io/kimayatech/yaaf-[a-z-]+:([A-Za-z0-9_.-]+)`)
	for _, path := range []string{"README.md", "docs/getting-started.md", "deploy/docker-compose.yml", "deploy/helm/yaaf/values.yaml"} {
		found := image.FindAllStringSubmatch(read(path), -1)
		if len(found) == 0 {
			t.Errorf("%s names no yaaf image", path)
		}
		for _, m := range found {
			if m[1] != Version {
				t.Errorf("%s uses %s, want tag %s", path, m[0], Version)
			}
		}
	}
}
