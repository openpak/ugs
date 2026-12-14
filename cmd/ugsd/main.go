// Command ugsd serves the Unity Gaming Services hostnames Gang Beasts dials, from
// OpenPak's own Postgres state. Plain HTTP on the block base (Traefik ends the guest TLS in
// front, the same arrangement as servers/t17), one handler per hostname, health on base+1.
// When UGS_RELAY_HOST is set, ugsd also serves the Unity Relay UDP transport and Unity QoS
// UDP probe responder. Nothing is ever forwarded to Unity.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"time"

	"openpak/ugs/internal/qos"
	"openpak/ugs/internal/relay"
	"openpak/ugs/internal/serve"
	"openpak/ugs/internal/store"
)

func main() {
	listeners := newHTTPGroup()
	defer listeners.stop()
	addr := flag.String("addr", ":22680", "HTTP listen address (Traefik terminates guest TLS in front)")
	healthAddr := flag.String("health-addr", ":22681", "health listen address")
	flag.Parse()

	dsn := os.Getenv("UGS_DATABASE_URL")
	if dsn == "" {
		log.Fatal("UGS_DATABASE_URL is required")
	}
	ctx := listeners.ctx
	db, err := store.Open(ctx, dsn)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer db.Close()

	cfg := serve.Config{RelayHost: os.Getenv("UGS_RELAY_HOST"), Region: os.Getenv("UGS_REGION")}
	if v := os.Getenv("UGS_RELAY_PORT"); v != "" {
		if cfg.RelayPort, err = strconv.Atoi(v); err != nil {
			log.Fatal("UGS_RELAY_PORT must be a number")
		}
	}
	if v := os.Getenv("UGS_QOS_PORT"); v != "" {
		if cfg.QoSPort, err = strconv.Atoi(v); err != nil {
			log.Fatal("UGS_QOS_PORT must be a number")
		}
	}
	if cfg.RelayHost != "" {
		if cfg.RelayPort == 0 {
			cfg.RelayPort = serve.DefaultRelayPort
		}
		if cfg.QoSPort == 0 {
			cfg.QoSPort = serve.DefaultQoSPort
		}
		relaySrv, err := relay.Listen(fmt.Sprintf(":%d", cfg.RelayPort))
		if err != nil {
			log.Fatalf("relay udp listen :%d: %v", cfg.RelayPort, err)
		}
		defer relaySrv.Close()

		if allocs, err := db.ActiveAllocations(ctx); err != nil {
			slog.Warn("relay preload failed", "err", err)
		} else {
			for _, a := range allocs {
				if idBytes, ok := serve.ParseUUID16(a.ID); ok {
					_ = relaySrv.RegisterHost(idBytes, a.ConnectionData, a.HMACKey, a.MaxConnections)
				}
			}
		}
		go func() {
			if err := relaySrv.Serve(ctx); err != nil {
				slog.Error("relay udp serve", "err", err)
			}
		}()

		qosSrv, err := qos.Listen(fmt.Sprintf(":%d", cfg.QoSPort))
		if err != nil {
			log.Fatalf("qos udp listen :%d: %v", cfg.QoSPort, err)
		}
		defer qosSrv.Close()
		go func() {
			if err := qosSrv.Serve(ctx); err != nil {
				slog.Error("qos udp serve", "err", err)
			}
		}()

		cfg.Relay = relaySrv
		log.Printf("relay udp :%d qos udp :%d advertising %s", cfg.RelayPort, cfg.QoSPort, cfg.RelayHost)
	}

	srv, err := serve.New(ctx, db, cfg)
	if err != nil {
		log.Fatalf("serve: %v", err)
	}
	if cfg.RelayHost == "" {
		slog.Warn("relay: UGS_RELAY_HOST not set; allocations and matches are not issued")
	}
	go func() {
		for range time.Tick(time.Minute) {
			if err := db.Sweep(ctx, 600); err != nil {
				slog.Error("sweep", "err", err)
			}
		}
	}()
	{
		h := http.NewServeMux()
		h.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
			c, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if db.Ping(c) != nil {
				http.Error(w, `{"status":"down"}`, http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status":"ok"}`)
		})
		h.HandleFunc("/internal/accounts/", eraseHandler("ugs", eraseNothing))
		listeners.listen(&http.Server{Addr: *healthAddr, Handler: h})
	}
	log.Printf("ugsd listening %s health %s", *addr, *healthAddr)
	listeners.listen(&http.Server{Addr: *addr, Handler: srv})
	listeners.wait()
}
