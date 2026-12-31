package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"flag"
	"github.com/kimayatech/yaaf/runtime/hardening"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/kimayatech/yaaf/control-plane/broker"
	"github.com/kimayatech/yaaf/control-plane/enterprise"
	"github.com/kimayatech/yaaf/control-plane/jobs"
	"github.com/kimayatech/yaaf/control-plane/knowledge"
	"github.com/kimayatech/yaaf/control-plane/knowledge/filetext"
	"github.com/kimayatech/yaaf/control-plane/models"
	"github.com/kimayatech/yaaf/control-plane/persist"
	"github.com/kimayatech/yaaf/control-plane/server"
	"github.com/kimayatech/yaaf/control-plane/store"
	"github.com/kimayatech/yaaf/control-plane/vault"
	"github.com/kimayatech/yaaf/runtime/dataplane"
	"github.com/kimayatech/yaaf/runtime/drivers"
	"github.com/kimayatech/yaaf/runtime/mcpproxy"
	"github.com/kimayatech/yaaf/runtime/workspace"
)

// studioConfig reads the sign-in page's legal links, and turns on PostHog analytics in
// Studio when both of its settings are there.
func studioConfig() server.StudioConfig {
	cfg := server.StudioConfig{TermsURL: webURL("YAAF_TERMS_URL"), PrivacyURL: webURL("YAAF_PRIVACY_URL")}
	key, host := os.Getenv("YAAF_STUDIO_POSTHOG_KEY"), os.Getenv("YAAF_STUDIO_POSTHOG_HOST")
	if key == "" && host == "" {
		return cfg
	}
	if key == "" || host == "" {
		log.Printf("WARNING: Studio analytics are off: set both YAAF_STUDIO_POSTHOG_KEY and YAAF_STUDIO_POSTHOG_HOST")
		return cfg
	}
	cfg.PostHog = &server.PostHogConfig{Key: key, Host: host}
	return cfg
}

// webURL reads a setting that Studio uses as a link, and ignores anything but a web address.
func webURL(name string) string {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return ""
	}
	if u, err := url.Parse(v); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		log.Printf("WARNING: %s is ignored: it must be a full web address, such as https://example.com/terms", name)
		return ""
	}
	return v
}

func main() {
	filetext.Main() // if the server started this process to read a file
	addr := flag.String("addr", envOr("YAAF_ADDR", ":8080"), "Control plane HTTP listen address")
	dataDir := flag.String("data-dir", envOr("YAAF_DATA_DIR", ".yaaf"), "Data directory for local state, workspaces, and snapshots")
	repoRoot := flag.String("repo-root", envOr("YAAF_REPO_ROOT", "."), "Repository root containing workers/")
	driverMode := flag.String("driver", envOr("YAAF_DRIVER", "process"), "Agent plane runtime driver: process | docker | gke-gvisor | kubernetes | bedrock-agentcore | vertex-agent-engine | azure-foundry")
	publicURL := flag.String("public-url", os.Getenv("YAAF_PUBLIC_URL"), "Public Control Plane URL for OAuth callbacks")
	studioDir := flag.String("studio-dir", os.Getenv("YAAF_STUDIO_DIR"), "Optional path to a built Studio (studio/dist) to serve on the same origin")
	databaseURL := flag.String("database-url", os.Getenv("YAAF_DATABASE_URL"), "PostgreSQL connection URL (optional; defaults to local file store)")
	redisAddr := flag.String("redis-addr", os.Getenv("YAAF_REDIS_ADDR"), "Redis host:port for multi-replica SSE pub/sub & distributed locks")
	s3Endpoint := flag.String("s3-endpoint", os.Getenv("YAAF_S3_ENDPOINT"), "S3/MinIO endpoint for workspace snapshots")
	s3Bucket := flag.String("s3-bucket", os.Getenv("YAAF_S3_BUCKET"), "S3/MinIO bucket name")
	s3Region := flag.String("s3-region", "us-east-1", "S3 region")
	tlsCert := flag.String("tls-cert", os.Getenv("YAAF_TLS_CERT"), "Server TLS cert path (optional)")
	tlsKey := flag.String("tls-key", os.Getenv("YAAF_TLS_KEY"), "Server TLS key path (optional)")
	tlsClientCA := flag.String("tls-client-ca", os.Getenv("YAAF_TLS_CLIENT_CA"), "Client CA cert for mTLS BYOC clusters (optional)")
	flag.Parse()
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

	pub := *publicURL
	if pub == "" {
		if (*addr)[0] == ':' {
			pub = "http://127.0.0.1" + *addr
		} else {
			pub = "http://" + *addr
		}
	}

	var repo store.Repository
	var pgDB *sql.DB
	if *databaseURL != "" {
		pgDB, err = sql.Open("pgx", *databaseURL)
		if err != nil {
			log.Fatalf("open postgres: %v", err)
		}
		if err := pgDB.Ping(); err != nil {
			log.Fatalf("ping postgres: %v", err)
		}
		if err := store.AutoMigrate(pgDB); err != nil {
			log.Fatalf("auto-migrate postgres: %v", err)
		}
		repo = store.NewPostgresStore(pgDB)
		defer pgDB.Close()
		log.Printf("connected to PostgreSQL and applied migrations")
	} else {
		repo, err = store.New(absData)
		if err != nil {
			log.Fatalf("init local store: %v", err)
		}
	}

	v := vault.New(os.Getenv("YAAF_VAULT_SECRET"), pub)
	if kmsName, err := v.ConfigureKMSFromEnv(); err != nil {
		log.Fatalf("configure cloud KMS: %v", err)
	} else if kmsName != "" {
		log.Printf("vault: enabled %s envelope encryption", kmsName)
	}
	if v.UsesDevKey() {
		log.Printf("YAAF_VAULT_SECRET is not set: stored keys and connections are encrypted with a built-in development key. Set it (or YAAF_KMS_PROVIDER) before storing real credentials.")
	}
	if pgDB != nil {
		if err := v.AttachPostgres(pgDB); err != nil {
			log.Fatalf("attach postgres to vault: %v", err)
		}
	} else if err := v.AttachFile(filepath.Join(absData, "control-plane", "vault.json")); err != nil {
		log.Fatalf("attach vault file: %v", err)
	}

	br := broker.New()
	bgCtx, bgCancel := context.WithCancel(context.Background())
	defer bgCancel()
	if *redisAddr != "" {
		if _, err := br.AttachRedis(bgCtx, *redisAddr); err != nil {
			log.Fatalf("attach redis %s: %v", *redisAddr, err)
		}
		log.Printf("attached Redis multi-replica event bus at %s", *redisAddr)
	}

	var objStore workspace.ObjectStore
	if *s3Endpoint != "" && *s3Bucket != "" {
		objStore = workspace.NewS3ObjectStore(workspace.S3Config{
			Endpoint:  *s3Endpoint,
			Bucket:    *s3Bucket,
			Region:    *s3Region,
			AccessKey: os.Getenv("YAAF_S3_ACCESS_KEY"),
			SecretKey: os.Getenv("YAAF_S3_SECRET_KEY"),
		})
		log.Printf("enabled S3/MinIO object store (%s/%s)", *s3Endpoint, *s3Bucket)
	} else if pgDB != nil && *redisAddr != "" {
		// Several instances may run a thread's turns, so its files can't stay on one's disk.
		objStore = store.SnapshotStore{DB: pgDB}
	}

	providerEnv := map[string]string{}
	for _, k := range []string{
		"ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL",
		"OPENAI_API_KEY", "OPENAI_BASE_URL",
		"PI_API_KEY", "PI_BASE_URL",
		"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_ADK_BASE_URL", "YAAF_AGY_MODE",
	} {
		if val := os.Getenv(k); val != "" {
			providerEnv[k] = val
		}
	}

	// Workers on Vertex AI Agent Engine call back on this server's public URL.
	var hyperscaler drivers.HyperscalerConfig
	if *driverMode == "vertex-agent-engine" && *publicURL != "" && os.Getenv("YAAF_WORKER_PROXY_URL") == "" {
		hyperscaler.WorkerProxyURL = strings.TrimRight(*publicURL, "/") + dataplane.WorkerProxyPath
	}

	dp, err := dataplane.New(dataplane.Config{
		DataDir:        absData,
		RepoRoot:       absRepo,
		DriverMode:     *driverMode,
		HyperscalerCfg: hyperscaler,
		ObjectStore:    objStore,
		ProviderEnv:    providerEnv,
		MemoryStore:    repo,
		AuthBroker:     v,
		ApprovalBroker: br,
	})
	if err != nil {
		log.Fatalf("init dataplane: %v", err)
	}
	defer dp.Close(context.Background())

	if os.Getenv("YAAF_JWT_SECRET") == "" {
		log.Printf("YAAF_JWT_SECRET is not set: end-user tokens are signed with a random key and stop working on restart")
	}
	srv := server.New(repo, v, br, dp, os.Getenv("YAAF_JWT_SECRET"))
	srv.Fleet.SetRepoRoot(absRepo)
	if pgDB != nil {
		embedder, _ := mcpproxy.DefaultEmbedder().(*mcpproxy.OpenAIEmbedder)
		srv.Knowledge = &knowledge.Postgres{DB: pgDB, Embedder: embedder}
	} else if srv.Knowledge, err = knowledge.NewLocal(filepath.Join(absData, "knowledge")); err != nil {
		log.Fatalf("read the documents: %v", err)
	}
	if err := srv.Fleet.AttachTokenStore(v); err != nil {
		log.Printf("WARNING: could not load BYOC cluster join tokens: %v", err)
	}
	if tok := os.Getenv("YAAF_CLUSTER_TOKEN"); tok != "" {
		srv.Fleet.SetClusterSecret(tok)
	}
	srv.TrustProxyHeaders = os.Getenv("YAAF_TRUST_PROXY_HEADERS") == "1" || os.Getenv("YAAF_TRUST_PROXY_HEADERS") == "true"
	srv.AllowedOrigins = append(srv.AllowedOrigins, pub)
	srv.PublicURL = pub
	for _, o := range strings.Split(os.Getenv("YAAF_ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o == "" {
			continue
		}
		u, err := url.Parse(o)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			log.Fatalf("YAAF_ALLOWED_ORIGINS entry %q must be an origin like https://yaaf.example.com", o)
		}
		srv.AllowedOrigins = append(srv.AllowedOrigins, o)
	}
	srv.AllowProcessOpenSignup = envTrue("YAAF_ALLOW_PROCESS_OPEN_SIGNUP")
	srv.MaxWorkspacesPerOrg = envLimit("YAAF_MAX_WORKSPACES_PER_ORG", srv.MaxWorkspacesPerOrg)
	srv.MaxClustersPerOrg = envLimit("YAAF_MAX_CLUSTERS_PER_ORG", srv.MaxClustersPerOrg)
	if v := strings.TrimSpace(os.Getenv("YAAF_DEFAULT_ORG_LIMITS")); v != "" {
		dec := json.NewDecoder(strings.NewReader(v))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&srv.DefaultOrgLimits); err != nil {
			log.Fatalf("YAAF_DEFAULT_ORG_LIMITS: %v", err)
		}
		if err := srv.DefaultOrgLimits.Validate(); err != nil {
			log.Fatalf("YAAF_DEFAULT_ORG_LIMITS: %v", err)
		}
	}
	if v := strings.TrimSpace(os.Getenv("YAAF_ACCOUNT_URL")); v != "" {
		page, err := server.NewAccountPage(v, os.Getenv("YAAF_ACCOUNT_LABEL"), os.Getenv("YAAF_ACCOUNT_SECRET"))
		if err != nil {
			log.Fatal(err)
		}
		srv.AccountPage = page
	}
	srv.MaxTurnsPerWorkspace = envLimit("YAAF_MAX_TURNS_PER_WORKSPACE", srv.MaxTurnsPerWorkspace)
	srv.MaxSchedulesPerWorkspace = envLimit("YAAF_MAX_SCHEDULES_PER_WORKSPACE", srv.MaxSchedulesPerWorkspace)
	if v := strings.TrimSpace(os.Getenv("YAAF_MIN_SCHEDULE_INTERVAL")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			log.Fatalf("YAAF_MIN_SCHEDULE_INTERVAL %q must be a duration like 15m, or 0", v)
		}
		srv.MinScheduleInterval = d
	}
	srv.Environment = strings.TrimSpace(os.Getenv("YAAF_ENVIRONMENT"))
	if src := strings.TrimSpace(os.Getenv("YAAF_MODEL_CATALOG")); src != "" {
		if err := models.CheckSource(src); err != nil {
			log.Fatalf("YAAF_MODEL_CATALOG: %v", err)
		}
		models.Follow(context.Background(), src, time.Hour)
	}
	if exp := server.NewOTelExporterFromEnv(); exp != nil {
		srv.OTel = exp
		log.Printf("otel: exporting run traces to %s", exp.Endpoint())
	}
	srv.AllowPrivateWebhooks = os.Getenv("YAAF_ALLOW_PRIVATE_WEBHOOKS") == "1" || os.Getenv("YAAF_ALLOW_PRIVATE_WEBHOOKS") == "true"
	srv.AllowPrivateProbes = os.Getenv("YAAF_ALLOW_PRIVATE_PROBES") == "1" || os.Getenv("YAAF_ALLOW_PRIVATE_PROBES") == "true"
	v.SetAllowPrivateEndpoints(srv.AllowPrivateProbes)

	// Members, sessions, keys, SSO settings, audit, usage and runs survive restarts:
	// in Postgres when configured (shared by replicas), otherwise in the data dir.
	var gp enterprise.Persistence
	if pgDB != nil {
		gp = &persist.Postgres{DB: pgDB}
	} else {
		fp, err := persist.NewFile(filepath.Join(absData, "control-plane"))
		if err != nil {
			log.Fatalf("init control-plane state dir: %v", err)
		}
		gp = fp
	}
	if err := srv.Governance.UsePersistence(gp); err != nil {
		log.Fatalf("load control-plane state: %v", err)
	}
	srv.Fleet.AttachState(gp)
	if n := envLimit("YAAF_INSTANCE_TIMEOUT_SECONDS", 60); n > 0 {
		srv.SetInstanceTimeout(time.Duration(n) * time.Second)
	} else {
		log.Fatalf("YAAF_INSTANCE_TIMEOUT_SECONDS must be at least 1")
	}
	if pgDB != nil {
		srv.Jobs.AttachStore(jobs.NewPostgresJobStore(pgDB))
	} else {
		srv.Jobs.AttachStore(jobs.NewPersistenceJobStore(gp))
	}
	if queue := strings.TrimSpace(os.Getenv("YAAF_WAKE_QUEUE")); queue != "" {
		if os.Getenv("YAAF_JWT_SECRET") == "" {
			log.Fatalf("YAAF_WAKE_QUEUE needs YAAF_JWT_SECRET: wake-ups booked before a restart must still work after it")
		}
		if err := srv.EnableWake(server.WakeConfig{Queue: queue, PublicURL: *publicURL, Endpoint: os.Getenv("YAAF_WAKE_ENDPOINT")}); err != nil {
			log.Fatalf("YAAF_WAKE_QUEUE: %v", err)
		}
		log.Printf("wake: Cloud Tasks wakes the server for schedules (%s)", queue)
	}
	if err := srv.Scheduler.UsePersistence(gp); err != nil {
		log.Fatalf("load schedules: %v", err)
	}
	srv.OIDC.Pending = srv.Governance.OIDCPendingStore()
	srv.SAML.Pending = srv.Governance.SAMLPendingStore()
	srv.OrgOIDC.Pending, srv.OrgSAML.Pending = srv.OIDC.Pending, srv.SAML.Pending
	srv.Channels.AttachState(gp)
	srv.FinishDeletions(bgCtx)
	srv.RestoreChannels()
	if pgDB != nil {
		go srv.WatchChannels(bgCtx)
	}

	configureIdentity(srv)
	if srv.Governance.SSO().OpenSignup {
		// Turned on in Studio before this check existed, or under another driver.
		if err := srv.OpenSignupError(); err != nil {
			log.Printf("WARNING: %v", err)
		}
	}
	if srv.Governance.AuthEnforced() && v.UsesDevKey() {
		log.Fatalf("authentication is enforced but YAAF_VAULT_SECRET (or YAAF_KMS_PROVIDER) is not set: stored keys would be encrypted with the public development key. Set YAAF_VAULT_SECRET to a long random value.")
	}
	if !srv.Governance.AuthEnforced() && !isLoopbackAddr(*addr) {
		log.Printf("WARNING: listening on %s without authentication: anyone who can reach it is an admin. Set YAAF_ENFORCE_AUTH=1 with YAAF_ADMIN_API_KEY or SSO.", *addr)
	}
	// Last, because these start runs.
	srv.RecoverRuns(bgCtx, pgDB != nil)
	srv.Jobs.Start(bgCtx, 4)
	srv.WatchWork(bgCtx)
	if srv.Program, err = os.Executable(); err != nil {
		log.Printf("WARNING: PDF and Word files and Git repositories are read without limits: %v", err)
	}
	srv.Files.Program = srv.Program
	defer srv.Files.Close()
	stopKnowledge := srv.WatchKnowledge(bgCtx)
	srv.Scheduler.Start(bgCtx, 15*time.Second)

	var handler http.Handler = srv.Handler()
	if *studioDir != "" {
		handler = server.WithStudio(handler, *studioDir, studioConfig())
	}

	httpSrv := &http.Server{
		Addr:    *addr,
		Handler: handler,
	}

	if *tlsClientCA != "" {
		caPEM, err := os.ReadFile(*tlsClientCA)
		if err != nil {
			log.Fatalf("read tls-client-ca: %v", err)
		}
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(caPEM)
		httpSrv.TLSConfig = &tls.Config{
			MinVersion: tls.VersionTLS13,
			ClientCAs:  pool,
			ClientAuth: tls.VerifyClientCertIfGiven,
		}
	}

	go func() {
		log.Printf("yaaf Control Plane listening on %s (driver=%s, mcp-proxy=%s)", *addr, dp.DriverName(), dp.MCPProxyURL())
		var listenErr error
		if *tlsCert != "" && *tlsKey != "" {
			listenErr = httpSrv.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			listenErr = httpSrv.ListenAndServe()
		}
		if listenErr != nil && listenErr != http.ErrServerClosed {
			log.Fatalf("listen: %v", listenErr)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	got := <-sig

	// Turns get time to finish, unless someone pressed Ctrl-C. A second signal ends the wait.
	grace := shutdownGrace()
	if got == os.Interrupt {
		grace = 0
	}
	drainCtx, drained := context.WithTimeout(context.Background(), grace)
	go func() {
		<-sig
		drained()
	}()
	backCtx, back := context.WithTimeout(context.Background(), 5*time.Second)
	stopKnowledge(backCtx)
	back()
	srv.Drain(drainCtx)
	drained()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	// Drain webhook deliveries (and drop waiting retries) before exiting.
	if err := srv.Close(ctx); err != nil {
		log.Printf("webhooks: %v", err)
	}
	if srv.OTel != nil {
		_ = srv.OTel.Close(ctx)
	}
}

// shutdownGrace is how long running turns get to finish on shutdown. The platform must
// wait a few seconds longer before it kills the process: Kubernetes waits 30 seconds by
// default, Cloud Run always 10.
func shutdownGrace() time.Duration {
	def := 20
	if os.Getenv("K_SERVICE") != "" {
		def = 4
	}
	return time.Duration(envLimit("YAAF_SHUTDOWN_GRACE_SECONDS", def)) * time.Second
}

// configureIdentity applies identity settings from the environment:
//
//	YAAF_ENFORCE_AUTH=1           require an API key or SSO session on every request
//	                              (1/true/yes; YAAF_AUTH_REQUIRED is accepted as an alias)
//	YAAF_ADMIN_API_KEY=<secret>   bootstrap admin key (e.g. for CI or first-time setup)
//	YAAF_WORKSPACE_NAME=<name>    display name of the workspace
//	YAAF_OIDC_ISSUER, YAAF_OIDC_CLIENT_ID, YAAF_OIDC_CLIENT_SECRET
//	                              enable OIDC single sign-on for Studio
//	YAAF_SSO_DOMAINS=acme.io,...  email domains allowed to sign in without an invite
//	YAAF_SSO_OPEN_SIGNUP=1        allow any SSO user to self-signup into an isolated organization + workspace
//	YAAF_SSO_DEFAULT_ROLE=viewer  role for new users from allowed domains
//	YAAF_TRUST_PROXY_HEADERS=1    honour X-Forwarded-Proto/Host (only behind a proxy that sets them)
//	YAAF_ALLOWED_ORIGINS=https://a.example,...
//	                              other origins that may use the API while authentication is off
//	YAAF_ENVIRONMENT=production   name shown in Studio's header (production, staging, ...)
//	YAAF_ALLOW_PRIVATE_WEBHOOKS=1 let run webhooks target private addresses (dev only)
//	YAAF_ALLOW_PRIVATE_PROBES=1   let connection tests, OAuth apps of workspaces and replies to a local Teams emulator reach private addresses (dev only)
func configureIdentity(srv *server.Server) {
	g := srv.Governance
	enforce := authEnforcedByEnv()
	if enforce {
		g.SetEnforceAuth(true)
	}
	if key := os.Getenv("YAAF_ADMIN_API_KEY"); key != "" {
		g.RegisterAPIKey(key, enterprise.Principal{Subject: "bootstrap-admin", Role: enterprise.RoleAdmin})
	}
	if name := os.Getenv("YAAF_WORKSPACE_NAME"); name != "" {
		g.UpdateWorkspace(enterprise.Workspace{Name: name})
	}
	if issuer := os.Getenv("YAAF_OIDC_ISSUER"); issuer != "" {
		var domains []string
		for _, d := range strings.Split(os.Getenv("YAAF_SSO_DOMAINS"), ",") {
			if d = strings.TrimSpace(d); d != "" {
				domains = append(domains, d)
			}
		}
		openSignup := envTrue("YAAF_SSO_OPEN_SIGNUP")
		if openSignup {
			if err := srv.OpenSignupError(); err != nil {
				log.Fatalf("invalid SSO configuration: %v", err)
			}
		}
		_, err := g.UpdateSSO(enterprise.SSOConfig{
			Enabled:      true,
			Protocol:     "oidc",
			Issuer:       issuer,
			ClientID:     os.Getenv("YAAF_OIDC_CLIENT_ID"),
			ClientSecret: os.Getenv("YAAF_OIDC_CLIENT_SECRET"),
			EnforceSSO:   enforce,
			OpenSignup:   openSignup,
			Domains:      domains,
			DefaultRole:  enterprise.Role(os.Getenv("YAAF_SSO_DEFAULT_ROLE")),
		})
		if err != nil {
			log.Fatalf("invalid SSO configuration: %v", err)
		}
		log.Printf("OIDC single sign-on enabled (issuer=%s, openSignup=%v)", issuer, openSignup)
	}
}

// envLimit reads a limit from the environment; 0 means unlimited.
func envLimit(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		log.Fatalf("%s must be 0 (unlimited) or a positive number, not %q", name, raw)
	}
	return n
}

// envTrue reports whether an environment flag is set to 1, true or yes.
func envTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// authEnforcedByEnv reads YAAF_ENFORCE_AUTH, or its older alias YAAF_AUTH_REQUIRED.
func authEnforcedByEnv() bool {
	return envTrue("YAAF_ENFORCE_AUTH") || envTrue("YAAF_AUTH_REQUIRED")
}

// isLoopbackAddr reports whether a listen address only accepts local connections.
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
