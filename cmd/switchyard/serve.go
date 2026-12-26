package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/MohamedElGourany/switchyard/internal/admin"
	"github.com/MohamedElGourany/switchyard/internal/budget"
	"github.com/MohamedElGourany/switchyard/internal/config"
	"github.com/MohamedElGourany/switchyard/internal/gateway"
	"github.com/MohamedElGourany/switchyard/internal/history"
	"github.com/MohamedElGourany/switchyard/internal/journal"
)

const tokenVariable = "SWITCHYARD_ADMIN_TOKEN"

func serve(args []string, out, errs io.Writer) error {
	f := flags("serve", errs)
	path := f.String("config", "switchyard.json", "the configuration file")
	if err := parse(f, args); err != nil {
		return err
	}
	conf, err := config.Load(*path, os.Getenv)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(errs, nil))
	token := os.Getenv(tokenVariable)
	if token == "" {
		token = rand.Text()
		fmt.Fprintf(out, "%s is not set. The admin token for this run is %s\n", tokenVariable, token)
	} else if len(token) < 16 {
		return fmt.Errorf("%s is shorter than 16 characters", tokenVariable)
	}
	s, err := newServer(conf, token, log, func(old *config.Config) (*config.Config, error) {
		next, err := config.Load(*path, os.Getenv)
		if err == nil && (next.Listen != old.Listen || next.DataDir != old.DataDir || next.Timezone != old.Timezone || next.RetainDays != old.RetainDays) {
			err = errors.New("listen, data_dir, timezone and retain_days need a restart")
		}
		return next, err
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Switchyard listens on http://%s, and the dashboard is at http://%s/admin/\n", s.addr, s.addr)

	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGHUP, os.Interrupt, syscall.SIGTERM)
	for {
		select {
		case err := <-s.failed:
			return errors.Join(err, s.close(context.Background()))
		case sig := <-signals:
			if sig == syscall.SIGHUP {
				if err := s.reload(); err != nil {
					log.Error("the old configuration stays in use", "error", err)
				} else {
					log.Info("configuration loaded")
				}
				continue
			}
			grace := s.gateway.Config().ShutdownGrace.D()
			log.Info("shutting down", "running", len(s.gateway.Live()), "grace", grace)
			ctx, cancel := context.WithTimeout(context.Background(), grace)
			defer cancel()
			go func() { // The second signal is an order.
				<-signals
				cancel()
			}()
			return s.close(ctx)
		}
	}
}

// server is the whole program, for serve, demo and the tests.
type server struct {
	addr    string
	gateway *gateway.Gateway
	history *history.History
	ledger  *budget.Ledger
	reload  func() error
	failed  chan error

	http    *http.Server
	cancel  context.CancelFunc // ends all requests
	closing atomic.Bool
}

func newServer(conf *config.Config, token string, log *slog.Logger, load func(old *config.Config) (*config.Config, error)) (*server, error) {
	listener, err := net.Listen("tcp", conf.Listen)
	if err != nil {
		return nil, err
	}
	if host, _, _ := net.SplitHostPort(conf.Listen); host != "" && !isLoopback(listener.Addr()) {
		log.Warn("Switchyard is reachable from other machines without encryption. Put a proxy with TLS in front of it", "address", listener.Addr())
	}
	s := &server{addr: listener.Addr().String(), failed: make(chan error, 1)}
	s.ledger = budget.New(conf.Location, conf.Budgets)
	var rep history.Report
	s.history, rep, err = history.Open(conf.DataDir, journal.Options{MaxSegment: 64 << 20, SyncEvery: time.Second}, time.Duration(conf.RetainDays)*24*time.Hour, s.ledger)
	if err != nil {
		listener.Close()
		return nil, err
	}
	log.Info("journal read", "records", rep.Records, "cut_bytes", rep.Cut, "interrupted_requests", rep.Interrupted)
	s.gateway = gateway.New(conf, s.ledger, s.history, log)
	s.reload = func() error {
		next, err := load(s.gateway.Config())
		if err == nil {
			s.gateway.Configure(next)
		}
		return err
	}
	board := admin.New(token, s.gateway, s.history, s.ledger, s.reload)
	board.Closing = s.closing.Load
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go board.Maintain(ctx, func(err error) { log.Error("cannot delete old records", "error", err) })
	s.http = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/v1/") {
				s.gateway.ServeHTTP(w, r)
			} else {
				board.ServeHTTP(w, r)
			}
		}),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		if err := s.http.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			s.failed <- err
		}
	}()
	return s, nil
}

func isLoopback(a net.Addr) bool {
	tcp, ok := a.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// close lets running requests end. When ctx is done, it ends them. In both cases
// they are written down before the journal is closed.
func (s *server) close(ctx context.Context) error {
	s.closing.Store(true)
	err := s.http.Shutdown(ctx)
	if err != nil {
		s.cancel()
		late, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if s.http.Shutdown(late) != nil {
			s.http.Close()
		}
	}
	last, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waited := s.gateway.Wait(last)
	s.cancel()
	return errors.Join(waited, s.history.Close())
}
