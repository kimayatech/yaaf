package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/kimayatech/yaaf/runtime/hardening"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kimayatech/yaaf/runtime/fleetclient"
)

func main() {
	cpURL := flag.String("control-plane", "http://127.0.0.1:8080", "Control Plane URL to dial outbound")
	clusterID := flag.String("cluster-id", "byoc-local-1", "Unique BYOC cluster ID")
	clusterName := flag.String("cluster-name", "BYOC Agent Plane", "Human-readable cluster name")
	region := flag.String("region", "us-east-1", "Cloud region label")
	token := flag.String("token", "", "Cluster authentication token (prefer YAAF_CLUSTER_TOKEN or -token-file: a flag value is readable by local processes in /proc/<pid>/cmdline)")
	tokenFile := flag.String("token-file", os.Getenv("YAAF_CLUSTER_TOKEN_FILE"), "File holding the cluster authentication token")
	dataDir := flag.String("data-dir", ".yaaf-dataplane", "Local workspace & snapshot directory")
	repoRoot := flag.String("repo-root", ".", "Repository root containing workers/")
	driverMode := flag.String("driver", "process", "Runtime driver: process | docker | gke-gvisor | kubernetes")
	tlsCert := flag.String("tls-cert", os.Getenv("YAAF_TLS_CERT"), "Client mTLS certificate path (optional)")
	tlsKey := flag.String("tls-key", os.Getenv("YAAF_TLS_KEY"), "Client mTLS private key path (optional)")
	tlsCA := flag.String("tls-ca", os.Getenv("YAAF_TLS_CA"), "Control Plane CA certificate path (optional)")
	flag.Parse()
	clusterToken, err := resolveClusterToken(*token, *tokenFile, os.Getenv("YAAF_CLUSTER_TOKEN"))
	if err != nil {
		log.Fatal(err)
	}
	if *token != "" {
		log.Printf("WARNING: -token puts the cluster token on the command line, where local processes can read it. Use YAAF_CLUSTER_TOKEN or -token-file instead.")
	}
	if err := hardening.ProtectProcess(); err != nil {
		log.Printf("WARNING: could not protect process memory from workers: %v", err)
	}

	absRepo, err := filepath.Abs(*repoRoot)
	if err != nil {
		log.Fatal(err)
	}
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		log.Fatal(err)
	}

	providerEnv := map[string]string{}
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
		"OPENAI_API_KEY", "OPENAI_BASE_URL",
		"PI_API_KEY", "PI_BASE_URL",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_ADK_BASE_URL", "YAAF_AGY_MODE",
	} {
		if v := os.Getenv(k); v != "" {
			providerEnv[k] = v
		}
	}

	client, err := fleetclient.New(fleetclient.Config{
		ControlPlaneURL: *cpURL,
		ClusterID:       *clusterID,
		ClusterName:     *clusterName,
		Region:          *region,
		ClusterToken:    clusterToken,
		DataDir:         absData,
		RepoRoot:        absRepo,
		DriverMode:      *driverMode,
		ProviderEnv:     providerEnv,
		TLSCertPath:     *tlsCert,
		TLSKeyPath:      *tlsKey,
		TLSCAPath:       *tlsCA,
	})
	if err != nil {
		log.Fatalf("init byoc dataplane: %v", err)
	}
	defer func() {
		// Stopped sandboxes have about 35 seconds to save their files.
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		_ = client.Close(ctx)
	}()

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	for {
		ready := make(chan struct{})
		go func() {
			<-ready
			log.Printf("yaaf BYOC Data Plane %q connected outbound to %s (region=%s, driver=%s)", *clusterID, *cpURL, *region, *driverMode)
		}()
		err := client.Run(ctx, ready)
		if ctx.Err() != nil {
			return
		}
		log.Printf("fleet stream disconnected (%v); reconnecting in 3s...", err)
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

// resolveClusterToken prefers a token file, then the -token flag (kept for
// compatibility), then YAAF_CLUSTER_TOKEN.
func resolveClusterToken(flagVal, file, envVal string) (string, error) {
	if strings.TrimSpace(file) != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read cluster token file: %w", err)
		}
		return strings.TrimSpace(string(b)), nil
	}
	if strings.TrimSpace(flagVal) != "" {
		return strings.TrimSpace(flagVal), nil
	}
	return strings.TrimSpace(envVal), nil
}
