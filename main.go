package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"barks/internal/bark"
	"barks/internal/config"
	"barks/internal/store"
	"barks/sources"
)

type barkPusher interface {
	PushContext(context.Context, bark.PushParams) error
}

func main() {
	log.SetFlags(0)
	configPath, commandArgs, err := parseRootArgs(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	if len(commandArgs) > 0 {
		if commandArgs[0] != "rss" {
			log.Fatalf("unknown command %q", commandArgs[0])
		}
		if err := runRSSCommand(configPath, commandArgs[1:], os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}

	runDaemon(configPath)
}

func runDaemon(configPath string) {

	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
	log.Println("[barks] Starting...")

	cfg, err := config.Load(configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	st, err := store.New(filepath.Join(cfg.StateDir, "barks.db"))
	if err != nil {
		log.Fatalf("Failed to initialize state store: %v", err)
	}
	defer st.Close()

	barkClient, err := bark.NewClient(cfg.Bark)
	if err != nil {
		log.Fatalf("Failed to initialize Bark client: %v", err)
	}

	var srcList []sources.Source

	if cfg.Sources.V2EX.Enabled {
		v2exSrc := sources.NewV2EXSource(cfg.Sources.V2EX, st)
		srcList = append(srcList, v2exSrc)
		log.Printf("[barks] V2EX source enabled, default interval=%ds",
			cfg.Sources.V2EX.Interval)
	}
	if cfg.Sources.RSS.Enabled {
		rssSrc := sources.NewRSSSource(cfg.Sources.RSS, st)
		srcList = append(srcList, rssSrc)
		log.Printf("[barks] RSS source enabled, interval=%ds", cfg.Sources.RSS.Interval)
	}

	if len(srcList) == 0 {
		log.Fatal("[barks] No sources enabled. Check your config.yaml.")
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

	log.Println("[barks] All sources started. Waiting for signals...")

	sig := <-sigCh
	log.Printf("[barks] Received signal %v, shutting down...", sig)
	cancel()
	wg.Wait()
	log.Println("[barks] Shutdown complete.")
}

func runSource(ctx context.Context, src sources.Source, barkCli barkPusher, wg *sync.WaitGroup) {
	defer wg.Done()
	name := src.Name()
	defer log.Printf("[%s] Source stopped", name)
	log.Printf("[%s] Source started", name)

	for {
		if ctx.Err() != nil {
			return
		}

		notifications, err := src.Fetch(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				return
			}
			log.Printf("[%s] Fetch error: %v", name, err)
		} else if len(notifications) > 0 {
			log.Printf("[%s] Fetched %d new notification(s)", name, len(notifications))
			for _, n := range notifications {
				if err := pushWithRetry(ctx, barkCli, n); err != nil {
					if errors.Is(err, context.Canceled) || ctx.Err() != nil {
						return
					}
					log.Printf("[%s] Bark push failed after retries: %v", name, err)
					break
				}
				if acknowledger, ok := src.(sources.DeliveryAcknowledger); ok {
					if err := acknowledger.Acknowledge(n); err != nil {
						log.Printf("[%s] Failed to acknowledge delivered notification: %v", name, err)
						break
					}
				}
				log.Printf("[%s] Pushed: %s", name, n.Subtitle)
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
