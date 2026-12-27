package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
)

type shutdownApplication interface {
	Handler() http.Handler
	DocumentPreviewHandler() http.Handler
	BeginDrain()
	StopStreams()
	CloseContext(context.Context) error
}

func shutdownSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
}

// The watchdog covers startup and cleanup, including operations that ignore ctx.
func serve(signalContext context.Context, cfg config.Config, logger *slog.Logger, initialize func(context.Context) (shutdownApplication, error)) int {
	return serveWithListener(signalContext, cfg, nil, logger, initialize)
}

func serveWithListener(signalContext context.Context, cfg config.Config, listener net.Listener, logger *slog.Logger, initialize func(context.Context) (shutdownApplication, error)) int {
	return serveWithListeners(signalContext, cfg, listener, nil, logger, initialize)
}

func serveWithListeners(signalContext context.Context, cfg config.Config, listener net.Listener, preboundPreviewListener net.Listener, logger *slog.Logger, initialize func(context.Context) (shutdownApplication, error)) int {
	finished := make(chan struct{})
	defer close(finished)
	var phase atomic.Value
	phase.Store("startup")
	budget := make(chan context.Context, 1)
	var requestOnce sync.Once
	requestShutdown := func() {
		requestOnce.Do(func() {
			ctx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
			budget <- ctx
			logger.Info("shutdown requested", "timeout", cfg.ShutdownTimeout)
			go func() {
				defer cancel()
				select {
				case <-ctx.Done():
					logger.Error("shutdown timeout", "phase", phase.Load())
					os.Exit(1)
				case <-finished:
				}
			}()
		})
	}
	go func() {
		select {
		case <-signalContext.Done():
			requestShutdown()
		case <-finished:
		}
	}()
	application, err := initialize(signalContext)
	if err != nil {
		if signalContext.Err() != nil && errors.Is(err, context.Canceled) {
			return 0
		}
		logger.Error("initialize application", "error", err)
		return 1
	}
	var servers []*http.Server
	code := 0
	if signalContext.Err() == nil {
		// Bind the optional preview listener before serving the main listener
		// so readiness on HTTPAddress implies the isolated preview origin is
		// already bound and any port conflict fails fast.
		var previewListener = preboundPreviewListener
		if previewListener == nil && cfg.DocumentPreviewHTTPAddress != "" {
			var bindErr error
			previewListener, bindErr = net.Listen("tcp", cfg.DocumentPreviewHTTPAddress)
			if bindErr != nil {
				logger.Error("listen document preview HTTP server", "address", cfg.DocumentPreviewHTTPAddress, "error", bindErr)
				code = 1
			}
		}
		if code == 0 {
			server := &http.Server{Addr: cfg.HTTPAddress, Handler: application.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
			servers = append(servers, server)
			serverErrors := make(chan error, 2)
			if previewListener != nil {
				previewServer := &http.Server{Addr: previewListener.Addr().String(), Handler: application.DocumentPreviewHandler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second}
				servers = append(servers, previewServer)
				go func() {
					logger.Info("TeamHub document preview listening", "address", previewListener.Addr().String())
					serverErrors <- previewServer.Serve(previewListener)
				}()
			}
			go func() {
				if listener != nil {
					logger.Info("TeamHub listening", "address", listener.Addr().String())
					serverErrors <- server.Serve(listener)
					return
				}
				logger.Info("TeamHub listening", "address", cfg.HTTPAddress)
				serverErrors <- server.ListenAndServe()
			}()
			phase.Store("serving")
			select {
			case <-signalContext.Done():
			case err := <-serverErrors:
				if !errors.Is(err, http.ErrServerClosed) {
					logger.Error("HTTP server stopped", "error", err)
					code = 1
				}
			}
		}
	}
	requestShutdown()
	cleanupContext := <-budget
	application.BeginDrain()
	phase.Store("http")
	application.StopStreams()
	if len(servers) > 0 {
		httpContext, cancelHTTP := context.WithTimeout(cleanupContext, cfg.ShutdownHTTPTimeout)
		var drainFailed atomic.Bool
		var wg sync.WaitGroup
		for _, srv := range servers {
			wg.Add(1)
			go func(s *http.Server) {
				defer wg.Done()
				if err := s.Shutdown(httpContext); err != nil {
					logger.Error("HTTP drain failed", "address", s.Addr, "error", err)
					drainFailed.Store(true)
					_ = s.Close()
				}
			}(srv)
		}
		wg.Wait()
		cancelHTTP()
		if drainFailed.Load() {
			code = 1
		}
	}
	phase.Store("resources")
	if err := application.CloseContext(cleanupContext); err != nil {
		logger.Error("application cleanup failed", "error", err)
		code = 1
	}
	logger.Info("shutdown complete", "exit_code", code)
	return code
}
