// Command odb is the account-pool-balancer: an OpenAI/Anthropic
// compatible proxy for new-api in front of a pool of AI upstream accounts,
// with a web console at /.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"account-pool-balancer/internal/server"
)

var buildRevision = ""

func resolvedRevision() string {
	if r := strings.TrimSpace(buildRevision); r != "" && r != "unknown" {
		if len(r) > 12 {
			return r[:12]
		}
		return r
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			if s.Key == "vcs.revision" && s.Value != "" {
				if len(s.Value) > 12 {
					return s.Value[:12]
				}
				return s.Value
			}
		}
	}
	return "dev"
}

func envBool(k string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	budget, err := strconv.Atoi(env("ODB_TH_BUFFER_MB", "2048"))
	if err != nil {
		log.Fatal("invalid ODB_TH_BUFFER_MB")
	}
	bufferMB := flag.Int("th-buffer-mb", budget, "TokenHarbor shared input-buffer budget in MiB (also capped by GOMEMLIMIT)")
	addr := flag.String("addr", env("ODB_ADDR", ":8790"), "listen address")
	dataDir := flag.String("data", env("ODB_DATA_DIR", "./data"), "data directory (config, metadata, logs)")
	auditKeyID := flag.String("mistral-cache-audit-key-id", env("ODB_MISTRAL_CACHE_AUDIT_KEY_ID", ""), "opt-in Mistral cache fingerprints for one enabled client key ID (30 minutes / 128 requests; no bodies)")
	flag.Parse()

	srv, err := server.New(*dataDir, server.Options{
		AdminUsername:          os.Getenv("ODB_ADMIN_USERNAME"),
		AdminPassword:          os.Getenv("ODB_ADMIN_PASSWORD"),
		TokenHarborBufferedMB:  *bufferMB,
		MistralCacheAuditKeyID: *auditKeyID,
		Slot:                   strings.TrimSpace(os.Getenv("ODB_SLOT")),
		Revision:               resolvedRevision(),
		Standby:                envBool("ODB_STANDBY"),
		GatewayControlURL:      strings.TrimSpace(os.Getenv("ODB_GATEWAY_CONTROL_URL")),
		GatewayTokenFile:       strings.TrimSpace(os.Getenv("ODB_GATEWAY_TOKEN_FILE")),
	})
	if err != nil {
		log.Fatalf("startup: %v", err)
	}
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for range hup {
			if err := srv.Reload(); err != nil {
				log.Printf("reload: %v", err)
			} else {
				log.Printf("config reloaded")
			}
		}
	}()

	handoffSig := make(chan os.Signal, 2)
	signal.Notify(handoffSig, syscall.SIGUSR1, syscall.SIGUSR2)
	go func() {
		for sig := range handoffSig {
			switch sig {
			case syscall.SIGUSR1:
				if err := srv.BeginHandoff(); err != nil {
					log.Printf("handoff begin: %v", err)
				} else {
					log.Printf("handoff: state flushed and frozen for blue/green switchover")
				}
			case syscall.SIGUSR2:
				srv.CancelHandoff()
				log.Printf("handoff: canceled; resumed metadata writes and quota polling")
			}
		}
	}()

	shutdownSec := 30
	if raw := env("ODB_SHUTDOWN_TIMEOUT_SEC", ""); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 5 && n <= 300 {
			shutdownSec = n
		}
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { srv.Run(runCtx); close(done) }()

	hs := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	go func() {
		<-sigCtx.Done()
		// Drain active HTTP requests cleanly before canceling srv.Run so in-flight
		// LLM streams finish rather than being aborted at T=0 on SIGTERM.
		shut, cancel := context.WithTimeout(context.Background(), time.Duration(shutdownSec)*time.Second)
		defer cancel()
		_ = hs.Shutdown(shut)
		runCancel()
	}()
	log.Printf("odb listening on %s, data dir %s", *addr, *dataDir)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		runCancel()
		<-done
		log.Fatalf("listen: %v", err)
	}
	<-done
}
