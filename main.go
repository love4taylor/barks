package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"barks/internal/bark"
	"barks/internal/config"
	"barks/internal/logging"
	"barks/internal/store"
	"barks/sources"
)

type barkPusher interface {
	PushContext(context.Context, bark.PushParams) error
}

func main() {
	logging.Configure(os.Stderr)
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	configPath, commandArgs, help, err := parseRootArgs(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n\n", err)
		_ = writeRootHelp(stderr)
		return 2
	}
	if help {
		if err := writeRootHelp(stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "error: write help: %v\n", err)
			return 1
		}
		return 0
	}
	if len(commandArgs) > 0 {
		if commandArgs[0] != "rss" {
			_, _ = fmt.Fprintf(stderr, "error: unknown command %q\n\n", commandArgs[0])
			_ = writeRootHelp(stderr)
			return 2
		}
		if err := runRSSCommand(configPath, commandArgs[1:], stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
			var usageErr *cliUsageError
			if errors.As(err, &usageErr) {
				return 2
			}
			return 1
		}
		return 0
	}

	if err := runDaemon(configPath); err != nil {
		logging.Error("barks", "daemon stopped", "error", err)
		return 1
	}
	return 0
}

func runDaemon(configPath string) error {
	logging.Info("barks", "daemon starting", "config", configPath)

	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	st, err := store.New(filepath.Join(cfg.StateDir, "barks.db"))
	if err != nil {
		return fmt.Errorf("initialize state store: %w", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			logging.Warn("barks", "failed to close state store", "error", err)
		}
	}()

	barkClient, err := bark.NewClient(cfg.Bark)
	if err != nil {
		return fmt.Errorf("initialize Bark client: %w", err)
	}

	var srcList []sources.Source

	if cfg.Sources.V2EX.Enabled {
		v2exSrc := sources.NewV2EXSource(cfg.Sources.V2EX, st)
		srcList = append(srcList, v2exSrc)
		logging.Info("barks", "source enabled", "name", "v2ex", "interval", time.Duration(cfg.Sources.V2EX.Interval)*time.Second)
	}
	if cfg.Sources.RSS.Enabled {
		rssSrc := sources.NewRSSSource(cfg.Sources.RSS, st)
		srcList = append(srcList, rssSrc)
		logging.Info("barks", "source enabled",
			"name", "rss",
			"minimum_interval", time.Duration(cfg.Sources.RSS.Interval)*time.Second,
			"maximum_interval", time.Duration(cfg.Sources.RSS.MaxInterval)*time.Second)
	}

	if len(srcList) == 0 {
		return fmt.Errorf("no sources enabled")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup

	for _, src := range srcList {
		wg.Add(1)
		go runSource(ctx, src, barkClient, &wg)
	}

	logging.Info("barks", "all sources started", "count", len(srcList))

	sig := <-sigCh
	logging.Info("barks", "shutdown requested", "signal", sig)
	cancel()
	wg.Wait()
	logging.Info("barks", "shutdown complete")
	return nil
}

func runSource(ctx context.Context, src sources.Source, barkCli barkPusher, wg *sync.WaitGroup) {
	defer wg.Done()
	name := src.Name()
	defer logging.Info(name, "source stopped")
	logging.Info(name, "source started")

	for {
		if ctx.Err() != nil {
			return
		}

		notifications, err := src.Fetch(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return
			}
			logging.Error(name, "fetch failed", "error", err)
		} else if len(notifications) > 0 {
			logging.Info(name, "notifications fetched", "count", len(notifications))
			for _, n := range notifications {
				if err := pushWithRetry(ctx, barkCli, n); err != nil {
					if errors.Is(err, context.Canceled) || ctx.Err() != nil {
						return
					}
					logging.Error(name, "Bark push failed", "attempts", 3, "error", err)
					break
				}
				if acknowledger, ok := src.(sources.DeliveryAcknowledger); ok {
					if err := acknowledger.Acknowledge(n); err != nil {
						logging.Error(name, "delivery acknowledgement failed", "error", err)
						break
					}
				}
				logging.Info(name, "notification pushed", "subtitle", n.Subtitle)
				if err := waitContext(ctx, 200*time.Millisecond); err != nil {
					return
				}
			}
		}

		if err := waitForSource(ctx, src); err != nil {
			return
		}
	}
}

func waitForSource(ctx context.Context, src sources.Source) error {
	if waiter, ok := src.(sources.IntervalWaiter); ok {
		return waiter.WaitForNextFetch(ctx, src.Interval())
	}
	return waitContext(ctx, src.Interval())
}

func pushWithRetry(ctx context.Context, barkCli barkPusher, n sources.Notification) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if attempt > 0 {
			if err := waitContext(ctx, time.Duration(attempt)*time.Second); err != nil {
				return err
			}
		}
		err := barkCli.PushContext(ctx, bark.PushParams{
			Title:    n.Title,
			Subtitle: n.Subtitle,
			Body:     n.Body,
			URL:      n.URL,
			Icon:     n.Icon,
			Group:    n.Group,
		})
		if err == nil {
			return nil
		}
		lastErr = err
	}
	return lastErr
}

func waitContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
