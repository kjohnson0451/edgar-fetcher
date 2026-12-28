package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
	_ "time/tzdata" // embeds time zone data, which minimal images often lack
)

// secTimeZone is the zone SEC's daily index dates follow. See ADR-0009.
const secTimeZone = "America/New_York"

// main wires environment-variable configuration into the client,
// publisher, and seen set, then polls forever until the process is
// killed. There's no shutdown path, graceful or otherwise.
func main() {
	// JSON output so a log aggregator sitting in front of the cluster
	// (or just `kubectl logs` piped through jq) can filter/query on fields
	// like accession number or CIK instead of grepping formatted strings.
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	// EDGAR_USER_AGENT must identify you per SEC's documented requirement,
	// e.g. "EdgarPipeline/0.1 (your-email@example.com)". There's no sane
	// default for this — it's not optional, so we fail fast rather than
	// silently sending a generic User-Agent that risks getting blocked.
	userAgent := requireEnv("EDGAR_USER_AGENT")
	parserURL := getEnv("PARSER_URL", "http://edgar-parser-svc:8000/api/v1/filings")
	pollInterval := getEnvDuration("POLL_INTERVAL", 15*time.Minute)
	baseURL := getEnv("EDGAR_BASE_URL", "https://www.sec.gov")

	secLocation, err := time.LoadLocation(secTimeZone)
	if err != nil {
		slog.Error("loading time zone failed", "time_zone", secTimeZone, "error", err)
		os.Exit(1)
	}

	client := newEdgarClient(EdgarClientConfig{
		UserAgent:         userAgent,
		RequestsPerSecond: 4.0, // comfortably under SEC's 10 req/sec ceiling
		BaseURL:           baseURL,
	})
	publisher := NewHTTPPublisher(parserURL)

	// In-memory only — resets on pod restart. That's a known gap, not an
	// oversight: durable dedupe state needs a StatefulSet/database, which
	// doesn't exist yet. Until then, a restart may re-publish every filing
	// in the lookback window once; edgar-parser should treat re-parses as
	// idempotent rather than assume fetcher guarantees exactly-once delivery.
	seen := make(map[string]struct{})

	ctx := context.Background()

	slog.Info("edgar-fetcher starting",
		"parser_url", parserURL,
		"base_url", baseURL,
		"poll_interval", pollInterval.String(),
	)

	for {
		if err := pollOnce(ctx, client, publisher, seen, time.Now(), secLocation); err != nil {
			slog.Error("poll cycle failed", "error", err)
		}
		time.Sleep(pollInterval)
	}
}

// pollOnce runs one poll cycle: for each date in the lookback window ending
// at now, fetch the Form 4 daily index and publish its not-yet-seen filings.
//
// No date can stop the others from being checked. A missing index is logged
// and skipped. Any other index failure is collected, and the returned error
// joins all of them. Per-filing failures are never returned; see
// publishNewFilings.
func pollOnce(ctx context.Context, client *edgarClient, publisher FilingPublisher, seen map[string]struct{}, now time.Time, location *time.Location) error {
	var indexErrors []error

	for _, date := range lookbackDates(now, location) {
		dateText := date.Format("2006-01-02")

		refs, err := fetchDailyIndex(ctx, client, date, "4")
		if errors.Is(err, errDailyIndexNotFound) {
			slog.Info("no daily index for date", "date", dateText)
			continue
		}
		if err != nil {
			indexErrors = append(indexErrors, fmt.Errorf("date %s: %w", dateText, err))
			continue
		}

		slog.Info("daily index fetched",
			"filing_count", len(refs),
			"date", dateText,
		)
		publishNewFilings(ctx, client, publisher, seen, refs)
	}

	return errors.Join(indexErrors...)
}

// publishNewFilings resolves and publishes each filing in refs that isn't in
// seen. A failure (resolveFilingXML or Publish erroring) is logged and
// skipped, so a bad filing can't block the rest of the batch.
//
// A filing is added to seen after resolve and publish both succeed, or when
// the parser rejects it outright (ErrFilingRejected, a 4xx). Any other
// failure leaves it eligible for retry on later cycles, for as long as its
// date stays in the lookback window. See main_test.go for the exact behavior
// this locks in, including what happens to duplicate accession numbers.
func publishNewFilings(ctx context.Context, client *edgarClient, publisher FilingPublisher, seen map[string]struct{}, refs []FilingRef) {
	for _, ref := range refs {
		acc := ref.AccessionNumber()
		if _, alreadySeen := seen[acc]; alreadySeen {
			continue
		}

		rawXML, err := resolveFilingXML(ctx, client, ref)
		if err != nil {
			// Log and continue rather than aborting the whole cycle — one bad
			// filing shouldn't block the rest of the batch.
			slog.Warn("skipping filing",
				"accession_number", acc,
				"company", ref.CompanyName,
				"error", err,
			)
			continue
		}

		envelope := FilingEnvelope{
			CIK:             ref.CIK,
			AccessionNumber: acc,
			FormType:        ref.FormType,
			FiledAt:         ref.DateFiled,
			RawXML:          rawXML,
			FetchedAt:       time.Now().UTC(),
		}

		err = publisher.Publish(ctx, envelope)
		switch {
		case errors.Is(err, ErrFilingRejected):
			// Permanent: resending won't change the answer, so mark it
			// seen and move on instead of retrying every cycle.
			seen[acc] = struct{}{}
			slog.Error("parser rejected filing, not retrying",
				"accession_number", acc,
				"company", ref.CompanyName,
				"error", err,
			)
			continue
		case err != nil:
			slog.Error("publish failed",
				"accession_number", acc,
				"company", ref.CompanyName,
				"error", err,
			)
			continue // don't mark seen — worth retrying next cycle
		}

		seen[acc] = struct{}{}
		slog.Info("published filing",
			"accession_number", acc,
			"company", ref.CompanyName,
		)
	}
}

// requireEnv reads key and exits the process if it's unset or empty — for
// config with no sane default (see EDGAR_USER_AGENT's usage in main).
func requireEnv(key string) string {
	v := os.Getenv(key)
	if v == "" {
		// slog has no Fatal — it only writes the record, it never exits the
		// process. So an Error log + explicit os.Exit(1) is the idiomatic
		// stand-in for what log.Fatalf did in one call.
		slog.Error("required environment variable is not set", "key", key)
		os.Exit(1)
	}
	return v
}

// getEnv reads key, or returns fallback if it's unset OR set to an empty
// string — os.Getenv itself doesn't distinguish those two cases, so
// neither does this function. There's no way to explicitly configure "" as
// an intentional value through this helper.
func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// getEnvDuration reads key as a time.ParseDuration string (e.g. "15m",
// "30s") and returns fallback if it's unset or fails to parse — a parse
// failure logs a warning, an unset key doesn't (that's the expected case,
// not a problem worth flagging).
func getEnvDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		// Warn, not Error: we're recovering with a sane fallback, not
		// failing the request. Reserve Error for things that actually
		// degraded an outcome (a skipped filing, a failed publish).
		slog.Warn("invalid duration, using default",
			"key", key,
			"value", v,
			"default", fallback.String(),
			"error", err,
		)
		return fallback
	}
	return d
}
