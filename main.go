package main

import (
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"barks/internal/bark"
	"barks/internal/config"
	"barks/internal/store"
	"barks/sources"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
	log.Println("[barks] Starting...")

	// Load configuration
	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	// Initialize state store (SQLite)
	st, err := store.New(cfg.StateDir + "/barks.db")
	if err != nil {
		log.Fatalf("Failed to initialize state store: %v", err)
	}
	defer st.Close()

	// Initialize Bark client
	barkClient, err := bark.NewClient(cfg.Bark)
	if err != nil {
		log.Fatalf("Failed to initialize Bark client: %v", err)
	}

	// Initialize notification sources
	var srcList []sources.Source

	if cfg.Sources.V2EX.Enabled {
		v2exSrc := sources.NewV2EXSource(cfg.Sources.V2EX, st)
		srcList = append(srcList, v2exSrc)
		log.Printf("[barks] V2EX source enabled, default interval=%ds",
			cfg.Sources.V2EX.Interval)
	}

	if len(srcList) == 0 {
		log.Fatal("[barks] No sources enabled. Check your config.yaml.")
	}

	// Signal handling for graceful shutdown
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Start a goroutine per source
	stopCh := make(chan struct{})
	for _, src := range srcList {
		go runSource(src, barkClient, stopCh)
	}

	log.Println("[barks] All sources started. Waiting for signals...")

	// Wait for shutdown signal
	sig := <-sigCh
	log.Printf("[barks] Received signal %v, shutting down...", sig)
	close(stopCh)

	// Give goroutines time to finish current iteration
	time.Sleep(2 * time.Second)
	log.Println("[barks] Shutdown complete.")
}

// runSource runs a single notification source in a loop with dynamic interval.
func runSource(src sources.Source, barkCli *bark.Client, stopCh chan struct{}) {
	name := src.Name()
	log.Printf("[%s] Source started", name)

	// Fetch immediately on startup, then wait for interval
	for {
		notifications, err := src.Fetch()
		if err != nil {
			log.Printf("[%s] Fetch error: %v", name, err)
		} else if len(notifications) > 0 {
			log.Printf("[%s] Fetched %d new notification(s)", name, len(notifications))
			for _, n := range notifications {
				if err := barkCli.Push(bark.PushParams{
					Title:    n.Title,
					Subtitle: n.Subtitle,
					Body:     n.Body,
					URL:      n.URL,
					Icon:     n.Icon,
					Group:    n.Group,
				}); err != nil {
					log.Printf("[%s] Bark push error: %v", name, err)
					continue
				}
				log.Printf("[%s] Pushed: %s", name, n.Subtitle)
				// Small delay between pushes
				time.Sleep(200 * time.Millisecond)
			}
		}

		interval := src.Interval()

		select {
		case <-stopCh:
			log.Printf("[%s] Source stopped", name)
			return
		case <-time.After(interval):
			// proceed to next fetch
		}
	}
}
