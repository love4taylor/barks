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

type cliUsageError struct {
	err error
}

func (err *cliUsageError) Error() string { return err.err.Error() }

func (err *cliUsageError) Unwrap() error { return err.err }

func usageErrorf(format string, args ...any) error {
	return &cliUsageError{err: fmt.Errorf(format, args...)}
}

func parseRootArgs(args []string) (string, []string, bool, error) {
	if err := rejectSingleDashOptions(args); err != nil {
		return "", nil, false, err
	}
	flags := flag.NewFlagSet("barks", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "config.yaml", "path to config file")
	help := flags.Bool("help", false, "show help")
	if err := flags.Parse(args); err != nil {
		return "", nil, false, usageErrorf("%v", err)
	}
	return *configPath, flags.Args(), *help, nil
}

func rejectSingleDashOptions(args []string) error {
	for _, argument := range args {
		if argument == "--" {
			break
		}
		if len(argument) < 2 || argument[0] != '-' || argument[1] == '-' || argument == "-" {
			continue
		}
		if (argument[1] >= 'a' && argument[1] <= 'z') || (argument[1] >= 'A' && argument[1] <= 'Z') {
			suggestion := "-" + argument
			if argument == "-h" {
				suggestion = "--help"
			}
			return usageErrorf("single-dash option %q is not supported; use %q", argument, suggestion)
		}
	}
	return nil
}

func writeRootHelp(output io.Writer) error {
	_, err := fmt.Fprint(output, `Usage:
  barks [--config <path>]
  barks [--config <path>] rss <command> [options]

Options:
  --config <path>  Configuration file (default: config.yaml)
  --help           Show this help

Commands:
  rss              Manage RSS/Atom subscriptions

Run "barks rss --help" for RSS command help.
`)
	return err
}

func runRSSCommand(configPath string, args []string, output io.Writer) error {
	handled, err := preflightRSSCommand(args, output)
	if handled || err != nil {
		return err
	}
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
	handled, err := preflightRSSCommand(args, output)
	if handled || err != nil {
		return err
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
	}
	return nil
}

func preflightRSSCommand(args []string, output io.Writer) (bool, error) {
	if err := rejectSingleDashOptions(args); err != nil {
		return true, err
	}
	if len(args) == 0 {
		return true, writeRSSHelp(output)
	}
	if args[0] == "--help" {
		if len(args) != 1 {
			return true, usageErrorf("usage: barks [--config <path>] rss --help")
		}
		return true, writeRSSHelp(output)
	}

	validCommand := false
	for _, command := range []string{"list", "add", "del", "import", "export"} {
		if args[0] == command {
			validCommand = true
			break
		}
	}
	if !validCommand {
		return true, usageErrorf("unknown rss command %q; run \"barks rss --help\"", args[0])
	}
	for _, argument := range args[1:] {
		if argument == "--" {
			break
		}
		if argument == "--help" {
			return true, writeRSSCommandHelp(output, args[0])
		}
	}
	return false, nil
}

func writeRSSHelp(output io.Writer) error {
	_, err := fmt.Fprint(output, `Usage:
  barks [--config <path>] rss <command> [options]

Commands:
  list     List subscriptions
  add      Add a subscription
  del      Delete a subscription by ID
  import   Import subscriptions from OPML
  export   Export subscriptions to OPML

Run "barks rss <command> --help" for command-specific help.
`)
	return err
}

func writeRSSCommandHelp(output io.Writer, command string) error {
	var help string
	switch command {
	case "list":
		help = "Usage:\n  barks [--config <path>] rss list\n"
	case "add":
		help = `Usage:
  barks [--config <path>] rss add [options] <feed-url>

Options:
  --title <title>      Subscription title; detected automatically when omitted
  --site-url <url>     Website URL
  --folder <path>      Slash-separated OPML folder path
  --help               Show this help
`
	case "del":
		help = "Usage:\n  barks [--config <path>] rss del <id>\n"
	case "import":
		help = "Usage:\n  barks [--config <path>] rss import <file.opml>\n"
	case "export":
		help = "Usage:\n  barks [--config <path>] rss export <file.opml|->\n"
	default:
		return usageErrorf("unknown rss command %q", command)
	}
	_, err := io.WriteString(output, help)
	return err
}

func parseCommandArgs(name string, args []string, configure func(*flag.FlagSet)) ([]string, error) {
	if err := rejectSingleDashOptions(args); err != nil {
		return nil, err
	}
	flags := flag.NewFlagSet(name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if configure != nil {
		configure(flags)
	}
	if err := flags.Parse(args); err != nil {
		return nil, usageErrorf("%v", err)
	}
	return flags.Args(), nil
}

func rssListCommand(stateStore *store.Store, args []string, output io.Writer) error {
	positional, err := parseCommandArgs("rss list", args, nil)
	if err != nil {
		return err
	}
	if len(positional) != 0 {
		return usageErrorf("usage: barks [--config <path>] rss list")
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
	var title, siteURL, folder string
	positional, err := parseCommandArgs("rss add", args, func(flags *flag.FlagSet) {
		flags.StringVar(&title, "title", "", "subscription title")
		flags.StringVar(&siteURL, "site-url", "", "website URL")
		flags.StringVar(&folder, "folder", "", "slash-separated OPML folder path")
	})
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return usageErrorf("usage: barks [--config <path>] rss add [--title <title>] [--site-url <url>] [--folder <path>] <feed-url>")
	}

	feedURL, err := normalizeHTTPURL(positional[0])
	if err != nil {
		return fmt.Errorf("invalid feed URL: %w", err)
	}
	normalizedSiteURL := ""
	if strings.TrimSpace(siteURL) != "" {
		normalizedSiteURL, err = normalizeHTTPURL(siteURL)
		if err != nil {
			return fmt.Errorf("invalid site URL: %w", err)
		}
	}
	subscriptionTitle := strings.TrimSpace(title)

	added, err := stateStore.AddRSSSubscription(store.RSSSubscription{
		Title:       subscriptionTitle,
		TitleCustom: subscriptionTitle != "",
		FeedURL:     feedURL,
		SiteURL:     normalizedSiteURL,
		FolderPath:  splitFolderPath(folder),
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
	positional, err := parseCommandArgs("rss del", args, nil)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return usageErrorf("usage: barks [--config <path>] rss del <id>")
	}
	id, err := strconv.ParseInt(positional[0], 10, 64)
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
	positional, err := parseCommandArgs("rss import", args, nil)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return usageErrorf("usage: barks [--config <path>] rss import <file.opml>")
	}
	file, err := os.Open(positional[0])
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
	positional, err := parseCommandArgs("rss export", args, nil)
	if err != nil {
		return err
	}
	if len(positional) != 1 {
		return usageErrorf("usage: barks [--config <path>] rss export <file.opml|->")
	}
	subscriptions, err := stateStore.ListRSSSubscriptions()
	if err != nil {
		return err
	}
	if positional[0] == "-" {
		return opml.Write(output, subscriptions)
	}
	if err := writeOPMLFile(positional[0], subscriptions); err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "Exported %d RSS subscriptions to %s\n", len(subscriptions), positional[0])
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
