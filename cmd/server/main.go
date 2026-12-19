// MongoRPC Server - an RPC API for MongoDB, served over gRPC, gRPC-Web and
// Connect (protobuf or JSON) on a single port.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/vanguard/vanguardgrpc"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	reflectionv1 "google.golang.org/grpc/reflection/grpc_reflection_v1"
	reflectionv1alpha "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
	mongorpcapi "github.com/mongorpc/mongorpc/internal/api/mongorpc"
	"github.com/mongorpc/mongorpc/internal/config"
	"github.com/mongorpc/mongorpc/internal/mcpserver"
	"github.com/mongorpc/mongorpc/internal/middleware"
	"github.com/mongorpc/mongorpc/internal/oauth"
	"github.com/mongorpc/mongorpc/internal/observability"
	"github.com/mongorpc/mongorpc/internal/repository/mongodb"
	"github.com/mongorpc/mongorpc/internal/rules"
	"github.com/mongorpc/mongorpc/internal/transport"
)

// version is set at build time with -ldflags "-X main.version=v1.2.3".
// Builds without it fall back to the module version from go install, or "dev".
var version = ""

func buildVersion() string {
	if version != "" {
		return strings.TrimPrefix(version, "v")
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return "dev"
}

func main() {
	app := &cli.App{
		Name:    "mongorpc",
		Version: buildVersion(),
		Usage:   "An RPC API for MongoDB over gRPC, gRPC-Web and Connect",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "address",
				Aliases: []string{"a"},
				Usage:   "Server listen address",
				EnvVars: []string{"SERVER_ADDRESS"},
				Value:   "localhost:50051",
			},
			&cli.StringFlag{
				Name:    "mongodb-uri",
				Aliases: []string{"m"},
				Usage:   "MongoDB connection URI",
				EnvVars: []string{"MONGODB_URI"},
				Value:   "mongodb://localhost:27017",
			},
			&cli.StringFlag{
				Name:    "database",
				Aliases: []string{"d"},
				Usage:   "Default MongoDB database",
				EnvVars: []string{"MONGODB_DATABASE"},
				Value:   "mongorpc",
			},
			&cli.StringFlag{
				Name:    "metrics-address",
				Usage:   "Metrics server address",
				EnvVars: []string{"METRICS_ADDRESS"},
				Value:   ":9090",
			},
			&cli.Float64Flag{
				Name:    "rate-limit",
				Usage:   "Requests per second rate limit",
				EnvVars: []string{"RATE_LIMIT"},
				Value:   100,
			},
			&cli.IntFlag{
				Name:    "rate-burst",
				Usage:   "Rate limit burst size",
				EnvVars: []string{"RATE_BURST"},
				Value:   200,
			},
			&cli.StringSliceFlag{
				Name:    "api-keys",
				Usage:   "Valid API keys for authentication",
				EnvVars: []string{"API_KEYS"},
			},
			&cli.StringFlag{
				Name:    "jwt-secret",
				Usage:   "HMAC secret for verifying bearer JWTs (HS256/384/512)",
				EnvVars: []string{"MONGORPC_JWT_SECRET", "JWT_SECRET"},
			},
			&cli.StringFlag{
				Name:    "jwt-issuer",
				Usage:   "Required JWT issuer (iss claim), if set",
				EnvVars: []string{"MONGORPC_JWT_ISSUER"},
			},
			&cli.StringFlag{
				Name:    "jwt-audience",
				Usage:   "Required JWT audience (aud claim), if set",
				EnvVars: []string{"MONGORPC_JWT_AUDIENCE"},
			},
			&cli.StringFlag{
				Name:    "oauth-issuer",
				Usage:   "Issuer URL of an external OAuth authorization server whose access tokens (RS/PS/ES/EdDSA, via JWKS) are accepted; enables MCP OAuth discovery",
				EnvVars: []string{"MONGORPC_OAUTH_ISSUER"},
			},
			&cli.StringFlag{
				Name:    "oauth-resource",
				Usage:   "Public URL of the MCP endpoint (e.g. https://db.example.com/mcp); tokens must be issued for it. Required with --oauth-issuer",
				EnvVars: []string{"MONGORPC_OAUTH_RESOURCE"},
			},
			&cli.StringFlag{
				Name:    "oauth-audience",
				Usage:   "Required aud claim of OAuth access tokens, if the authorization server cannot use the resource URL (defaults to --oauth-resource)",
				EnvVars: []string{"MONGORPC_OAUTH_AUDIENCE"},
			},
			&cli.StringFlag{
				Name:    "oauth-jwks-url",
				Usage:   "JWKS URL of the authorization server (discovered from the issuer's metadata when empty)",
				EnvVars: []string{"MONGORPC_OAUTH_JWKS_URL"},
			},
			&cli.StringSliceFlag{
				Name:    "oauth-scopes",
				Usage:   "Scopes every OAuth access token must carry; advertised to MCP clients",
				EnvVars: []string{"MONGORPC_OAUTH_SCOPES"},
			},
			&cli.IntFlag{
				Name:    "circuit-breaker-threshold",
				Usage:   "Consecutive backend failures before the circuit opens (0 disables)",
				EnvVars: []string{"CIRCUIT_BREAKER_THRESHOLD"},
				Value:   5,
			},
			&cli.DurationFlag{
				Name:    "circuit-breaker-timeout",
				Usage:   "How long the circuit stays open before a trial request",
				EnvVars: []string{"CIRCUIT_BREAKER_TIMEOUT"},
				Value:   30 * time.Second,
			},
			&cli.DurationFlag{
				Name:    "watch-heartbeat",
				Usage:   "How often an idle Watch stream sends its latest resume token",
				EnvVars: []string{"MONGORPC_WATCH_HEARTBEAT"},
				Value:   mongorpcapi.DefaultWatchHeartbeat,
			},
			&cli.BoolFlag{
				Name:    "watch-pre-images",
				Usage:   "Turn on change stream pre-images for collections watched under read rules, so deletes reach live queries (MongoDB 6.0+)",
				EnvVars: []string{"MONGORPC_WATCH_PRE_IMAGES"},
				Value:   true,
			},
			&cli.DurationFlag{
				Name:    "idempotency-ttl",
				Usage:   "How long a write's idempotency_key is remembered",
				EnvVars: []string{"MONGORPC_IDEMPOTENCY_TTL"},
				Value:   mongorpcapi.DefaultIdempotencyTTL,
			},
			&cli.BoolFlag{
				Name:    "debug",
				Usage:   "Enable debug logging",
				EnvVars: []string{"DEBUG"},
			},
			&cli.BoolFlag{
				Name:    "enable-tracing",
				Usage:   "Enable OpenTelemetry tracing",
				EnvVars: []string{"ENABLE_TRACING"},
			},
			&cli.StringFlag{
				Name:    "admin-key",
				Usage:   "Admin API key for privileged operations",
				EnvVars: []string{"MONGORPC_ADMIN_KEY"},
			},
			&cli.StringFlag{
				Name:    "admin-secret",
				Usage:   "Admin API secret for privileged operations",
				EnvVars: []string{"MONGORPC_ADMIN_SECRET"},
			},
			&cli.StringSliceFlag{
				Name:    "cors-origins",
				Usage:   "Origins allowed to call the API from a browser (\"*\" for any); CORS is off when empty",
				EnvVars: []string{"CORS_ORIGINS"},
			},
			&cli.BoolFlag{
				Name:    "mcp",
				Usage:   "Serve a Model Context Protocol endpoint for AI agents at /mcp (stateless Streamable HTTP)",
				EnvVars: []string{"MONGORPC_MCP"},
			},
			&cli.BoolFlag{
				Name:    "mcp-allow-writes",
				Usage:   "Expose the MCP insert, update and delete tools (rules still apply)",
				EnvVars: []string{"MONGORPC_MCP_ALLOW_WRITES"},
			},
			&cli.IntFlag{
				Name:    "mcp-max-results",
				Usage:   "Most documents an MCP find or aggregate call returns (max 1000)",
				EnvVars: []string{"MONGORPC_MCP_MAX_RESULTS"},
				Value:   100,
			},
			&cli.StringFlag{
				Name:    "rules",
				Usage:   "Path to security rules YAML file",
				EnvVars: []string{"MONGORPC_RULES"},
			},
		},
		Action: run,
	}

	if err := app.Run(os.Args); err != nil {
		slog.Error("Application error", "error", err)
		os.Exit(1)
	}
}

func run(c *cli.Context) error {
	// Configure logging
	logLevel := slog.LevelInfo
	if c.Bool("debug") {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: logLevel,
	})))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Initialize tracing if enabled
	if c.Bool("enable-tracing") {
		shutdown, err := observability.InitTracer("mongorpc", "1.0.0")
		if err != nil {
			slog.Warn("Failed to initialize tracing", "error", err)
		} else {
			defer shutdown(ctx)
			slog.Info("OpenTelemetry tracing enabled")
		}
	}

	// Load configuration
	cfg := config.Load()
	cfg.ServerAddress = c.String("address")
	cfg.MongoDBURI = c.String("mongodb-uri")
	cfg.MongoDBDatabase = c.String("database")

	// Connect to MongoDB
	mongoClient, err := mongodb.New(ctx, cfg.MongoDBURI, cfg.MongoDBDatabase)
	if err != nil {
		return err
	}
	defer func() {
		if err := mongoClient.Close(ctx); err != nil {
			slog.Error("Failed to close MongoDB connection", "error", err)
		}
	}()

	// Build middleware chain
	unaryChain := []grpc.UnaryServerInterceptor{
		middleware.RecoveryInterceptor(),
		middleware.LoggingInterceptor(),
	}
	streamChain := []grpc.StreamServerInterceptor{
		middleware.StreamRecoveryInterceptor(),
		middleware.StreamLoggingInterceptor(),
	}

	// Add rate limiting
	rateLimiter := middleware.NewRateLimiter(c.Float64("rate-limit"), c.Int("rate-burst"))
	unaryChain = append(unaryChain, middleware.RateLimitInterceptor(rateLimiter))
	streamChain = append(streamChain, middleware.StreamRateLimitInterceptor(rateLimiter))

	// Add authentication. It always runs so that admin credentials and JWTs
	// are verified and the caller's identity is set from them, never from
	// client-supplied headers. Anonymous callers are only let through when
	// neither API keys nor a JWT secret are configured.
	apiKeys := c.StringSlice("api-keys")
	jwtSecret := c.String("jwt-secret")
	var oauthVerifier *oauth.Verifier
	if issuer := c.String("oauth-issuer"); issuer != "" {
		oauthVerifier, err = oauth.New(oauth.Config{
			Issuer:                issuer,
			Resource:              c.String("oauth-resource"),
			Audience:              c.String("oauth-audience"),
			JWKSURL:               c.String("oauth-jwks-url"),
			Scopes:                c.StringSlice("oauth-scopes"),
			ResourceDocumentation: "https://github.com/mongorpc/mongorpc/blob/main/docs/mcp.md",
		})
		if err != nil {
			return err
		}
		slog.Info("OAuth access tokens enabled", "issuer", issuer, "resource", oauthVerifier.Resource())
	} else if c.String("oauth-resource") != "" {
		return fmt.Errorf("--oauth-resource needs --oauth-issuer")
	}
	authConfig := &middleware.AuthConfig{
		APIKeys:        apiKeys,
		JWTSecret:      jwtSecret,
		JWTIssuer:      c.String("jwt-issuer"),
		JWTAudience:    c.String("jwt-audience"),
		OAuth:          oauthVerifier,
		AdminKey:       c.String("admin-key"),
		AdminSecret:    c.String("admin-secret"),
		AllowAnonymous: len(apiKeys) == 0 && jwtSecret == "" && oauthVerifier == nil,
		SkipMethods:    []string{}, // Add methods to skip auth
	}
	unaryChain = append(unaryChain, middleware.AuthInterceptor(authConfig))
	streamChain = append(streamChain, middleware.StreamAuthInterceptor(authConfig))
	if authConfig.AllowAnonymous {
		slog.Warn("No API keys, JWT secret or OAuth issuer configured: unauthenticated requests are allowed")
	} else {
		slog.Info("Authentication enabled", "num_keys", len(apiKeys), "jwt", jwtSecret != "")
	}

	// Add validation
	unaryChain = append(unaryChain, middleware.ValidationInterceptor())

	// Add rules engine
	var rulesEngine *rules.Engine

	rulesPath := c.String("rules")
	if rulesPath != "" {
		slog.Info("Loading rules from file", "path", rulesPath)
		rulesEngine, err = rules.LoadFromFile(rulesPath)
	} else {
		rulesEngine, err = rules.NewEngine()
		if err == nil {
			// Default to allow all if no rules file provided
			rulesEngine.SetDefaultAllow(rules.OpRead, true)
			rulesEngine.SetDefaultAllow(rules.OpList, true)
			rulesEngine.SetDefaultAllow(rules.OpCreate, true)
			rulesEngine.SetDefaultAllow(rules.OpUpdate, true)
			rulesEngine.SetDefaultAllow(rules.OpDelete, true)
		}
	}

	if err != nil {
		// Never serve without rules enforcement.
		return fmt.Errorf("failed to create rules engine: %w", err)
	}
	unaryChain = append(unaryChain, rules.RulesInterceptor(rulesEngine))
	streamChain = append(streamChain, rules.StreamRulesInterceptor(rulesEngine))

	// Add circuit breaker closest to the handlers so it only counts backend
	// failures, not rejected requests.
	if threshold := c.Int("circuit-breaker-threshold"); threshold > 0 {
		breaker := middleware.NewCircuitBreaker(middleware.CircuitBreakerConfig{
			FailureThreshold: threshold,
			Timeout:          c.Duration("circuit-breaker-timeout"),
			OnStateChange: func(from, to middleware.CircuitState) {
				slog.Warn("Circuit breaker state changed", "from", from.String(), "to", to.String())
			},
		})
		unaryChain = append(unaryChain, middleware.CircuitBreakerInterceptor(breaker))
		streamChain = append(streamChain, middleware.StreamCircuitBreakerInterceptor(breaker))
		slog.Info("Circuit breaker enabled", "threshold", threshold)
	}

	// Register services on a connect-go server. The gRPC-generated stubs are
	// adapted by vanguardgrpc, and the transport registrar threads the
	// grpc-go interceptor chain into every method, so the same middleware
	// runs whichever protocol the client speaks.
	connectServer := connect.NewServer()
	baseRegistrar := vanguardgrpc.NewServiceRegistrar(connectServer)
	// The local channel receives the same interceptor-wrapped services so
	// in-process callers (the MCP endpoint) go through the full chain.
	localChannel := transport.NewLocalChannel()
	registrar := transport.NewRegistrar(transport.Tee(baseRegistrar, localChannel), unaryChain, streamChain)

	// Register MongoRPC service
	adminKey := c.String("admin-key")
	adminSecret := c.String("admin-secret")
	if adminKey != "" && adminSecret != "" {
		slog.Info("Admin API enabled")
	}
	mongorpcService := mongorpcapi.NewServer(mongoClient, rulesEngine, adminKey, adminSecret)
	mongorpcService.SetWatchHeartbeat(c.Duration("watch-heartbeat"))
	mongorpcService.SetWatchPreImages(c.Bool("watch-pre-images"))
	mongorpcService.SetIdempotencyTTL(c.Duration("idempotency-ttl"))
	mongorpcv1.RegisterMongoRPCServer(registrar, mongorpcService)

	// Standard gRPC health checks, without auth so load balancers and
	// Kubernetes probes can reach them.
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(baseRegistrar, healthServer)

	// Enable reflection for debugging (grpcurl, buf curl). It sits behind the
	// same middleware as the API.
	reflectionOpts := reflection.ServerOptions{Services: registrar}
	reflectionv1.RegisterServerReflectionServer(registrar, reflection.NewServerV1(reflectionOpts))
	reflectionv1alpha.RegisterServerReflectionServer(registrar, reflection.NewServer(reflectionOpts))

	var routes []transport.Route
	if c.Bool("mcp") {
		mcpServer := mcpserver.New(mcpserver.Config{
			Conn:            localChannel,
			Auth:            middleware.NewAuthenticator(authConfig),
			OAuth:           oauthVerifier,
			DefaultDatabase: cfg.MongoDBDatabase,
			AllowWrites:     c.Bool("mcp-allow-writes"),
			MaxResults:      c.Int("mcp-max-results"),
			Version:         c.App.Version,
		})
		routes = append(routes, transport.Route{Pattern: mcpserver.Path, Handler: mcpServer.Handler()})
		if oauthVerifier != nil {
			// RFC 9728 metadata at the path-specific location, and at the
			// root for clients that only look there.
			meta := oauthVerifier.MetadataHandler()
			routes = append(routes, transport.Route{Pattern: oauthVerifier.MetadataPath(), Handler: meta})
			if oauthVerifier.MetadataPath() != oauth.MetadataPrefix {
				routes = append(routes, transport.Route{Pattern: oauth.MetadataPrefix, Handler: meta})
			}
			slog.Info("MCP OAuth discovery enabled", "metadata", oauthVerifier.MetadataURL())
		}
		slog.Info("MCP endpoint enabled", "path", mcpserver.Path, "writes", c.Bool("mcp-allow-writes"))
	}

	httpServer := transport.NewHTTPServer(
		cfg.ServerAddress,
		transport.NewHandler(connectServer, c.StringSlice("cors-origins"), routes...),
	)

	// Start metrics server
	metricsAddr := c.String("metrics-address")
	go func() {
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.Handler())
		mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		})
		metricsServer := &http.Server{
			Addr:              metricsAddr,
			Handler:           mux,
			ReadHeaderTimeout: 10 * time.Second,
		}
		slog.Info("Metrics server starting", "address", metricsAddr)
		if err := metricsServer.ListenAndServe(); err != nil {
			slog.Error("Metrics server error", "error", err)
		}
	}()

	// Start listening
	listener, err := net.Listen("tcp", cfg.ServerAddress)
	if err != nil {
		return err
	}

	// Handle graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-sigCh
		slog.Info("Shutting down server...")
		healthServer.Shutdown()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			slog.Error("Graceful shutdown failed", "error", err)
		}
		cancel()
	}()

	slog.Info("MongoRPC server starting",
		"address", cfg.ServerAddress,
		"protocols", "grpc,grpc-web,connect",
		"metrics", metricsAddr,
	)
	if err := httpServer.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
