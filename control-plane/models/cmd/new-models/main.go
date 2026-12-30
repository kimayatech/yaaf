// Command new-models lists the models that Anthropic, OpenAI and Google released lately
// and that catalog.json has no price for, one "provider model" per line. It reads
// ANTHROPIC_API_KEY, OPENAI_API_KEY and GEMINI_API_KEY and fails if one is missing.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/models"
)

// Older models without a price were left out on purpose. Google doesn't give dates.
const recent = 60 * 24 * time.Hour

func main() {
	log.SetFlags(0)
	client := &http.Client{Timeout: 30 * time.Second}
	failed := false
	for _, p := range []struct{ provider, env string }{
		{"anthropic", "ANTHROPIC_API_KEY"}, {"openai", "OPENAI_API_KEY"}, {"google", "GEMINI_API_KEY"},
	} {
		key := strings.TrimSpace(os.Getenv(p.env))
		if key == "" {
			log.Printf("%s is not set", p.env)
			failed = true
			continue
		}
		served, err := models.List(context.Background(), client, p.provider, enterprise.DefaultModelProviderBaseURL(p.provider), key)
		if err == nil && len(served) == 0 {
			err = fmt.Errorf("the list is empty")
		}
		if err != nil {
			log.Printf("listing %s models: %v", p.provider, err)
			failed = true
			continue
		}
		var new []models.Model
		for _, m := range served {
			if m.Created.IsZero() || time.Since(m.Created) < recent {
				new = append(new, m)
			}
		}
		if len(new) == 0 {
			continue // Suggest would have nothing to choose from
		}
		for _, id := range models.Suggest(p.provider, new) {
			if _, listed := models.Current().PriceOf(id); !listed {
				fmt.Println(p.provider, id)
			}
		}
	}
	if failed {
		os.Exit(1)
	}
}
