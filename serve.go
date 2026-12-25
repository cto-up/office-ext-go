package officeext

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// shutdownLimit is what the calls, events and commands at work have to end.
const shutdownLimit = 20 * time.Second

// cutLimit is what one cut short then has, to give back its delivery or say
// how its command went.
const cutLimit = 5 * time.Second

// Serve answers Office until ctx ends, then lets what is at work finish, for
// 20 seconds. It refuses to start when the manifest asks for a method ext
// does not have.
func Serve(ctx context.Context, cfg Config, ext Extension) error {
	if cfg.tablesOnly {
		return nil
	}
	if err := serve(ctx, cfg, ext); err != nil {
		return fmt.Errorf("officeext: %w", err)
	}
	return nil
}

func serve(ctx context.Context, cfg Config, ext Extension) error {
	work, stopWork := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWork()
	s, err := newService(work, cfg, ext)
	if err != nil {
		return err
	}
	if cfg.SetupCode != "" {
		if err := s.acceptCode(ctx, cfg.SetupCode); err != nil {
			return err
		}
	}
	ln, err := cfg.listen()
	if err != nil {
		return err
	}
	if at, ok := ln.Addr().(*net.TCPAddr); ok && s.signIns != nil {
		s.signIns.port(at.Port)
	}
	srv := &http.Server{
		Handler:           s,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      40 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
	}
	s.log.Info("listening", "address", ln.Addr().String(), "extension", s.manifest.ID, "development", cfg.Development)

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if s.signIns != nil {
		s.running.Go(func() { s.signIns.sweep(ctx) })
	}
	failed := make(chan error, 2)
	go func() { failed <- srv.Serve(ln) }()
	s.running.Go(func() {
		w, ok := ext.(Worker)
		if !ok {
			return
		}
		if err := s.guard(func() error { return w.Work(ctx, &Installations{s}) }); err != nil && ctx.Err() == nil {
			failed <- fmt.Errorf("work: %w", err)
		}
	})
	select {
	case <-ctx.Done():
	case err = <-failed:
	}
	stop()
	return errors.Join(err, s.finish(srv, stopWork))
}

// finish lets the calls, events and commands at work end, then cuts them short.
func (s *service) finish(srv *http.Server, stopWork func()) error {
	grace, cancel := context.WithTimeout(context.Background(), shutdownLimit)
	defer cancel()
	err := srv.Shutdown(grace)
	if err != nil {
		_ = srv.Close()
	}
	ended := make(chan struct{})
	go func() { s.running.Wait(); close(ended) }()
	select {
	case <-ended:
		return err
	case <-grace.Done():
	}
	stopWork()
	select {
	case <-ended:
	case <-time.After(cutLimit):
	}
	return errors.Join(err, errors.New("what was at work was cut short"))
}
