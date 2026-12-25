package store

import (
	"sync"
	"testing"

	"github.com/kimayatech/yaaf/spec"
)

// Readers get copies, so promoting while others read is safe (run with -race).
func TestAgentRecordsAreCopies(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateAgent(spec.AgentSpec{Metadata: spec.AgentMetadata{Name: "a"}, Runtime: spec.RuntimeSpec{Harness: spec.HarnessClaudeAgentSDK, Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	rec.Environments["prod"] = 42 // mutating a returned record must not reach the store
	if got, _ := st.GetAgent(rec.ID); got.Environments["prod"] == 42 {
		t.Fatal("GetAgent shares its map with the caller")
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_, _ = st.PromoteAgent(rec.ID, "staging", 1)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if a, ok := st.GetAgent(rec.ID); ok {
					_ = a.Environments["staging"]
				}
				for _, a := range st.ListAgents() {
					_ = a.Environments["dev"]
				}
			}
		}()
	}
	wg.Wait()
}
