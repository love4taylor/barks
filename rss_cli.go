package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"

	"barks/internal/config"
	"barks/internal/opml"
	"barks/internal/store"
)

const maxOPMLBytes = 8 << 20

func parseRootArgs(args []string) (string, []string, error) {
	flags := flag.NewFlagSet("barks", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "config.yaml", "path to config file")
	if err := flags.Parse(args); err != nil {
		return "", nil, err
	}
	return *configPath, flags.Args(), nil
}

func runRSSCommand(configPath string, args []string, output io.Writer) error {
	stateDir, err := config.LoadStateDir(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	stateStore, err := store.New(filepath.Join(stateDir, "barks.db"))
	if err != nil {
		return fmt.Errorf("open state store: %w", err)
	}
	defer stateStore.Close()

	return executeRSSCommand(stateStore, args, output)
}

func executeRSSCommand(stateStore *store.Store, args []string, output io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: barks [-config path] rss <list|add|del|import|export>")
	}

	switch args[0] {
	case "list":
		return rssListCommand(stateStore, args[1:], output)
	case "add":
		return rssAddCommand(stateStore, args[1:], output)
	case "del":
		return rssDeleteCommand(stateStore, args[1:], output)
	case "import":
		return rssImportCommand(stateStore, args[1:], output)
	case "export":
		return rssExportCommand(stateStore, args[1:], output)
	default:
		return fmt.Errorf("unknown rss command %q", args[0])
	}
}

func rssListCommand(stateStore *store.Store, args []string, output io.Writer) error {
	if len(args) != 0 {
		return fmt.Errorf("usage: barks rss list")
	}
	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		return err
	}
	writer := tabwriter.NewWriter(output, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "ID\tTITLE\tFEED URL"); err != nil {
		return err
	}
	for _, subscription := range subscriptions {
		title := subscription.Title
		if title == "" {
			title = "(auto)"
		}
		if len(subscription.FolderPath) > 0 {
			title = strings.Join(subscription.FolderPath, "/") + "/" + title
		}
		if _, err := fmt.Fprintf(writer, "%d\t%s\t%s\n", subscription.ID, title, subscription.FeedURL); err != nil {
			return err
		}
	}
	return writer.Flush()
}

func rssAddCommand(stateStore *store.Store, args []string, output io.Writer) error {
	flags := flag.NewFlagSet("rss add", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	title := flags.String("title", "", "subscription title")
	siteURL := flags.String("site-url", "", "website URL")
	folder := flags.String("folder", "", "slash-separated OPML folder path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("usage: barks rss add [--title title] [--site-url url] [--folder path] <feed-url>")
	}

	feedURL, err := normalizeHTTPURL(flags.Arg(0))
	if err != nil {
		return fmt.Errorf("invalid feed URL: %w", err)
	}
	normalizedSiteURL := ""
	if strings.TrimSpace(*siteURL) != "" {
		normalizedSiteURL, err = normalizeHTTPURL(*siteURL)
		if err != nil {
			return fmt.Errorf("invalid site URL: %w", err)
		}
	}
	subscriptionTitle := strings.TrimSpace(*title)

	added, err := stateStore.AddRSSSubscription(store.RSSSubscription{
		Title:       subscriptionTitle,
		TitleCustom: subscriptionTitle != "",
		FeedURL:     feedURL,
		SiteURL:     normalizedSiteURL,
		FolderPath:  splitFolderPath(*folder),
	})
	if errors.Is(err, store.ErrRSSSubscriptionExists) {
		return fmt.Errorf("subscription already exists")
	}
	if err != nil {
		return err
	}
	displayTitle := added.Title
	if displayTitle == "" {
		displayTitle = "(auto)"
	}
	_, err = fmt.Fprintf(output, "Added RSS subscription %d: %s\n", added.ID, displayTitle)
	return err
}

func rssDeleteCommand(stateStore *store.Store, args []string, output io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: barks rss del <id>")
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || id <= 0 {
		return fmt.Errorf("subscription ID must be a positive integer")
	}
	deleted, err := stateStore.DeleteRSSSubscription(id)
	if err != nil {
		return err
	}
	if !deleted {
		return fmt.Errorf("RSS subscription %d not found", id)
	}
	_, err = fmt.Fprintf(output, "Deleted RSS subscription %d\n", id)
	return err
}

func rssImportCommand(stateStore *store.Store, args []string, output io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: barks rss import <file.opml>")
	}
	file, err := os.Open(args[0])
	if err != nil {
		return fmt.Errorf("read OPML: %w", err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxOPMLBytes+1))
	if err != nil {
		return fmt.Errorf("read OPML: %w", err)
	}
	if len(data) > maxOPMLBytes {
		return fmt.Errorf("OPML exceeds %d-byte limit", maxOPMLBytes)
	}
	subscriptions, err := opml.Parse(bytes.NewReader(data))
	if err != nil {
		return err
	}
	result, err := stateStore.ImportRSSSubscriptions(subscriptions)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "Imported RSS subscriptions: %d added, %d updated, %d unchanged\n", result.Added, result.Updated, result.Skipped)
	return err
}

func rssExportCommand(stateStore *store.Store, args []string, output io.Writer) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: barks rss export <file.opml|->")
	}
	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		return err
	}
	if args[0] == "-" {
		return opml.Write(output, subscriptions)
	}
	if err := writeOPMLFile(args[0], subscriptions); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "Exported %d RSS subscriptions to %s\n", len(subscriptions), args[0])
	return err
}

func writeOPMLFile(path string, subscriptions []store.RSSSubscription) error {
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".barks-opml-*")
	if err != nil {
		return fmt.Errorf("create OPML export: %w", err)
	}
	temporaryPath := temporary.Name()
	committed := false
	defer func() {
		temporary.Close()
		if !committed {
			_ = os.Remove(temporaryPath)
		}
	}()

	if err := temporary.Chmod(0600); err != nil {
		return fmt.Errorf("set OPML permissions: %w", err)
	}
	if err := opml.Write(temporary, subscriptions); err != nil {
		return err
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("sync OPML export: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("close OPML export: %w", err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return fmt.Errorf("replace OPML export: %w", err)
	}
	committed = true
	return nil
}

func normalizeHTTPURL(rawURL string) (string, error) {
	parsedURL, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	if (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return "", fmt.Errorf("URL must be an absolute http or https URL")
	}
	return parsedURL.String(), nil
}

func splitFolderPath(value string) []string {
	parts := strings.Split(value, "/")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}
