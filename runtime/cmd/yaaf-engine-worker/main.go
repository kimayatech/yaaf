// Command yaaf-engine-worker runs yaaf agents inside Vertex AI Agent Engine.
// It is the entrypoint of the image that deploy/vertex-agent-engine builds.
package main

import (
	"log"
	"net/http"
	"os"
	"time"

	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/engineworker"
	"github.com/kimayatech/yaaf/runtime/hardening"
)

func main() {
	if err := hardening.ProtectProcess(); err != nil {
		log.Printf("WARNING: could not protect process memory from workers: %v", err)
	}
	root := os.Getenv("YAAF_REPO_ROOT")
	if root == "" {
		root = "/yaaf"
	}
	port := os.Getenv("PORT") // set by Agent Engine
	if port == "" {
		port = "8080"
	}
	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           engineworker.Handler(&drivers.ProcessDriver{Entrypoints: drivers.WorkerEntrypoints(root)}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("yaaf engine worker listening on %s", srv.Addr)
	log.Fatal(srv.ListenAndServe())
}
