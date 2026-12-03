package main

import (
	"fmt"
	"log"
	"net/http"
	"net/http/pprof"
	"os"
	"time"

	"github.com/paveltovchigrechko/metrics-service/internal/buildinfo"
	"github.com/paveltovchigrechko/metrics-service/internal/config"
	"github.com/paveltovchigrechko/metrics-service/internal/encryption"
	"github.com/paveltovchigrechko/metrics-service/internal/grpcserver"
	"github.com/paveltovchigrechko/metrics-service/internal/logger"
	"github.com/paveltovchigrechko/metrics-service/internal/middleware"
	"github.com/paveltovchigrechko/metrics-service/internal/server"
)

// pprofAddrEnv is the environment variable with the address of the pprof HTTP server, e.g. "localhost:6060".
// If it is empty, profiling is disabled.
const pprofAddrEnv = "PPROF_ADDR"

// Build information, set at build time:
//
//	go build -ldflags "-X main.buildVersion=v1.0.0 -X main.buildDate=$(date +%F) -X main.buildCommit=$(git rev-parse --short HEAD)"
var (
	buildVersion string
	buildDate    string
	buildCommit  string
)

func main() {
	buildinfo.Print(os.Stdout, buildVersion, buildDate, buildCommit)

	err := run()
	if err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := config.SetServerConfig(os.Args[1:])
	if err != nil {
		return err
	}

	l, err := logger.New()
	if err != nil {
		return err
	}
	defer l.Sync() // Flush at the end

	startPprof(os.Getenv(pprofAddrEnv))

	middlewares := []func(http.Handler) http.Handler{
		logger.LoggerMiddleware(l),
	}

	if cfg.TrustedSubnet != "" {
		trustedSubnet, err := middleware.TrustedSubnetMiddleware(cfg.TrustedSubnet)
		if err != nil {
			return err
		}
		middlewares = append(middlewares, trustedSubnet)
	}

	if cfg.Key != "" {
		middlewares = append(middlewares,
			middleware.VerifyHashMiddleware(cfg.Key),
			middleware.SignResponseMiddleware(cfg.Key),
		)
	}

	// The agent gzips and then encrypts the body, so decrypt before decompressing.
	if cfg.CryptoKey != "" {
		privateKey, err := encryption.LoadPrivateKey(cfg.CryptoKey)
		if err != nil {
			return fmt.Errorf("load crypto key: %w", err)
		}
		middlewares = append(middlewares, middleware.DecryptMiddleware(privateKey))
	}

	middlewares = append(middlewares, middleware.GZIPMiddleware)

	serv, err := server.New(cfg, middlewares...)

	if err != nil {
		return err
	}
	defer serv.StopDB()
	defer serv.StopAudit() // Runs before StopDB: flush audit events after the server stopped.

	// The HTTP middleware above does not see gRPC calls, so check them here.
	if cfg.GRPCAddress != "" && cfg.TrustedSubnet != "" {
		subnetInterceptor, err := grpcserver.TrustedSubnetInterceptor(cfg.TrustedSubnet)
		if err != nil {
			return err
		}
		serv.UseGRPCInterceptors(subnetInterceptor)
	}

	err = serv.Run()
	if err != nil {
		return err
	}

	return nil
}

// startPprof serves the pprof endpoints (/debug/pprof/) on a separate address in the background.
// It uses its own mux instead of http.DefaultServeMux, so the profiling handlers are never exposed on the public router.
// If addr is empty, nothing is started.
func startPprof(addr string) {
	if addr == "" {
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("pprof is listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("pprof server error: %v", err)
		}
	}()
}
