package intel

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var eventIDPattern = regexp.MustCompile(`^v1:sha256:[0-9a-f]{64}$`)

// ComputeEventID returns the v1 article identity for the given inputs.
func ComputeEventID(asset, sourceKey, urlOrEmpty, publishedAtOrDay, titleNormalized string) string {
	payload := map[string]string{
		"asset":               asset,
		"published_at_or_day": publishedAtOrDay,
		"source_key":          sourceKey,
		"title_normalized":    titleNormalized,
		"url_or_empty":        urlOrEmpty,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		sum := sha256.Sum256(nil)
		return "v1:sha256:" + hex.EncodeToString(sum[:])
	}
	// Encoder adds a trailing newline; strip it for vector compatibility.
	canonical := bytes.TrimRight(buf.Bytes(), "\n")
	sum := sha256.Sum256(canonical)
	return "v1:sha256:" + hex.EncodeToString(sum[:])
}

// DeriveSourceKey implements DATA_CONTRACT §7.4 source_key rules.
func DeriveSourceKey(rawURL, source *string) string {
	if rawURL != nil && strings.TrimSpace(*rawURL) != "" {
		u, err := url.Parse(strings.TrimSpace(*rawURL))
		if err == nil && u.Host != "" {
			host := strings.ToLower(u.Host)
			host = strings.TrimPrefix(host, "www.")
			// strip port if present
			if i := strings.IndexByte(host, ':'); i >= 0 {
				host = host[:i]
			}
			return host
		}
	}
	if source != nil {
		s := strings.ToLower(strings.TrimSpace(*source))
		if s != "" {
			return collapseWS(s)
		}
	}
	return ""
}

// NormalizeTitle implements title_normalized for event_id.
func NormalizeTitle(title string) string {
	return collapseWS(strings.ToLower(strings.TrimSpace(title)))
}

// PublishedAtOrDay returns YYYY-MM-DD from a UTC Z timestamp, else empty.
func PublishedAtOrDay(publishedAt *string) string {
	if publishedAt == nil || strings.TrimSpace(*publishedAt) == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(*publishedAt))
	if err != nil {
		t, err = time.Parse(time.RFC3339, strings.TrimSpace(*publishedAt))
		if err != nil {
			return ""
		}
	}
	return t.UTC().Format("2006-01-02")
}

// VerifyEventID recomputes identity for an item against the report asset.
func VerifyEventID(asset string, item Item) error {
	if !eventIDPattern.MatchString(item.EventID) {
		return fmt.Errorf("invalid event_id syntax")
	}
	urlOrEmpty := ""
	if item.URL != nil {
		urlOrEmpty = *item.URL
	}
	expected := ComputeEventID(
		asset,
		DeriveSourceKey(item.URL, item.Source),
		urlOrEmpty,
		PublishedAtOrDay(item.PublishedAt),
		NormalizeTitle(item.Title),
	)
	if expected != item.EventID {
		return fmt.Errorf("event_id mismatch")
	}
	return nil
}

func collapseWS(s string) string {
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}
