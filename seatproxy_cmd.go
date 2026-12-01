package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/dmmdea/offload-harness/internal/seatproxy"
)

func runSeatProxy(args []string) error {
	fs := flag.NewFlagSet("seat-proxy", flag.ExitOnError)
	fs.String("config", "", "config file path")
	listenFlag := fs.String("listen", "127.0.0.1:11436", "listen address (default: 127.0.0.1:11436)")
	upstreamFlag := fs.String("upstream", "", "upstream llama-swap base URL (default: http://127.0.0.1:11437)")
	waitFlag := fs.Duration("wait", seatproxy.DefaultWait, "max time to queue a model-loading request behind an active GPU lease")
	_ = fs.Parse(args)

	// Load config so modelaffinity.SetGPULease, SetSeatPins and SetCardOrder are
	// armed from the exact same resolution rules as the rest of the harness.
	_, _ = loadCfgWithSource(fs)

	upstream := *upstreamFlag
	if upstream == "" {
		upstream = "http://127.0.0.1:11437"
	}
	handler, err := seatproxy.New(seatproxy.Config{
		Upstream: upstream,
		Wait:     *waitFlag,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", *listenFlag)
	if err != nil {
		return fmt.Errorf("seat-proxy: listen %s: %w", *listenFlag, err)
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	log.Printf("seat-proxy: listening on %s -> %s (lease wait %s)", ln.Addr(), upstream, *waitFlag)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("seat-proxy: serve: %w", err)
	}
	return nil
}
