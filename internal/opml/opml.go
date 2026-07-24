package opml

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"barks/internal/store"
)

type document struct {
	XMLName xml.Name `xml:"opml"`
	Version string   `xml:"version,attr"`
	Head    head     `xml:"head"`
	Body    body     `xml:"body"`
}

type head struct {
	Title        string `xml:"title,omitempty"`
	DateCreated  string `xml:"dateCreated,omitempty"`
	DateModified string `xml:"dateModified,omitempty"`
}

type body struct {
	Outlines []outline `xml:"outline"`
}

type outline struct {
	Text     string    `xml:"text,attr,omitempty"`
	Title    string    `xml:"title,attr,omitempty"`
	Type     string    `xml:"type,attr,omitempty"`
	XMLURL   string    `xml:"xmlUrl,attr,omitempty"`
	HTMLURL  string    `xml:"htmlUrl,attr,omitempty"`
	Outlines []outline `xml:"outline,omitempty"`
}

func Parse(reader io.Reader) ([]store.RSSSubscription, error) {
	var doc document
	decoder := xml.NewDecoder(reader)
	if err := decoder.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse OPML: %w", err)
	}
	if doc.XMLName.Local != "opml" {
		return nil, fmt.Errorf("parse OPML: root element must be opml")
	}

	seen := make(map[string]struct{})
	var subscriptions []store.RSSSubscription
	if err := flatten(doc.Body.Outlines, nil, seen, &subscriptions); err != nil {
		return nil, err
	}
	if len(subscriptions) == 0 {
		return nil, fmt.Errorf("parse OPML: no RSS/Atom subscriptions found")
	}
	return subscriptions, nil
}

func flatten(outlines []outline, folderPath []string, seen map[string]struct{}, subscriptions *[]store.RSSSubscription) error {
	for _, item := range outlines {
		feedURL := strings.TrimSpace(item.XMLURL)
		name := firstNonEmpty(item.Title, item.Text)
		if feedURL == "" {
			nextPath := folderPath
			if name != "" {
				nextPath = append(append([]string(nil), folderPath...), name)
			}
			if err := flatten(item.Outlines, nextPath, seen, subscriptions); err != nil {
				return err
			}
			continue
		}

		parsedFeedURL, err := validateHTTPURL(feedURL)
		if err != nil {
			return fmt.Errorf("parse OPML subscription %q: %w", name, err)
		}
		feedURL = parsedFeedURL.String()
		if _, exists := seen[feedURL]; exists {
			continue
		}
		seen[feedURL] = struct{}{}

		siteURL := strings.TrimSpace(item.HTMLURL)
		if siteURL != "" {
			parsedSiteURL, err := validateHTTPURL(siteURL)
			if err != nil {
				return fmt.Errorf("parse OPML subscription %q htmlUrl: %w", name, err)
			}
			siteURL = parsedSiteURL.String()
		}
		*subscriptions = append(*subscriptions, store.RSSSubscription{
			Title:       name,
			TitleCustom: name != "",
			FeedURL:     feedURL,
			SiteURL:     siteURL,
			FolderPath:  append([]string(nil), folderPath...),
		})
	}
	return nil
}

func Write(writer io.Writer, subscriptions []store.RSSSubscription) error {
	now := time.Now().UTC().Format(time.RFC1123Z)
	doc := document{
		Version: "2.0",
		Head: head{
			Title:        "Barks RSS subscriptions",
			DateCreated:  now,
			DateModified: now,
		},
		Body: body{Outlines: buildOutlines(subscriptions)},
	}

	if _, err := io.WriteString(writer, xml.Header); err != nil {
		return fmt.Errorf("write OPML header: %w", err)
	}
	encoder := xml.NewEncoder(writer)
	encoder.Indent("", "  ")
	if err := encoder.Encode(doc); err != nil {
		return fmt.Errorf("write OPML: %w", err)
	}
	return nil
}

type folder struct {
	name     string
	children []*folder
	feeds    []store.RSSSubscription
}

func buildOutlines(subscriptions []store.RSSSubscription) []outline {
	root := &folder{}
	for _, subscription := range subscriptions {
		current := root
		for _, name := range subscription.FolderPath {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			var child *folder
			for _, candidate := range current.children {
				if candidate.name == name {
					child = candidate
					break
				}
			}
			if child == nil {
				child = &folder{name: name}
				current.children = append(current.children, child)
			}
			current = child
		}
		current.feeds = append(current.feeds, subscription)
	}
	return folderOutlines(root)
}

func folderOutlines(node *folder) []outline {
	result := make([]outline, 0, len(node.feeds)+len(node.children))
	for _, subscription := range node.feeds {
		result = append(result, outline{
			Text:    subscription.Title,
			Title:   subscription.Title,
			Type:    "rss",
			XMLURL:  subscription.FeedURL,
			HTMLURL: subscription.SiteURL,
		})
	}
	for _, child := range node.children {
		result = append(result, outline{
			Text:     child.name,
			Title:    child.name,
			Outlines: folderOutlines(child),
		})
	}
	return result
}

func validateHTTPURL(rawURL string) (*url.URL, error) {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	if (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("URL must be an absolute http or https URL")
	}
	return parsedURL, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}
