package fleet

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestParseProviders(t *testing.T) {
	for query, want := range map[string]string{
		"name=a":                              "", // not reported: the field is left out
		"providers=":                          `"providers":[]`,
		"providers=google,evil,openai,google": `"providers":["google","openai"]`,
	} {
		q, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(ClusterInfo{Providers: parseProviders(q)})
		if err != nil {
			t.Fatal(err)
		}
		if want == "" && strings.Contains(string(b), "providers") || !strings.Contains(string(b), want) {
			t.Errorf("%s: got %s, want %s", query, b, want)
		}
	}
}
