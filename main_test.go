package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testNow is the fixed poll time used by pollOnce tests: noon Eastern on
// 2026-09-10, so the lookback window is September 7 through 10.
var testNow = time.Date(2026, time.September, 10, 16, 0, 0, 0, time.UTC)

// testIndexPath is the daily index path for testNow's Eastern date.
const testIndexPath = "/Archives/edgar/daily-index/2026/QTR3/form.20260910.idx"

func loadSECLocation(t *testing.T) *time.Location {
	t.Helper()
	location, err := time.LoadLocation(secTimeZone)
	if err != nil {
		t.Fatalf("loading %s: %v", secTimeZone, err)
	}
	return location
}

// fakePublisher is a minimal FilingPublisher for tests — this is the exact
// seam FilingPublisher was designed for (see publisher.go's comment): swap
// in a fake without touching pollOnce at all. failFor lets a specific
// filing's Publish call be made to fail on command with a transient error;
// rejectedFor makes it fail with ErrFilingRejected, as a 4xx would.
type fakePublisher struct {
	published   []FilingEnvelope
	failFor     map[string]bool // keyed by AccessionNumber
	rejectedFor map[string]bool // keyed by AccessionNumber
}

func (p *fakePublisher) Publish(ctx context.Context, envelope FilingEnvelope) error {
	if p.rejectedFor[envelope.AccessionNumber] {
		return fmt.Errorf("%w: simulated rejection for %s", ErrFilingRejected, envelope.AccessionNumber)
	}
	if p.failFor[envelope.AccessionNumber] {
		return fmt.Errorf("simulated publish failure for %s", envelope.AccessionNumber)
	}
	p.published = append(p.published, envelope)
	return nil
}

// dailyIndexFixture contains seven rows covering every branch pollOnce can
// take in one poll cycle. See the accompanying comment on each accession
// number below for what it's meant to exercise.
const dailyIndexFixture = `Form Type   Company Name                    CIK         Date Filed  File Name
4           Already Seen Co                 1000000     2026-09-10  edgar/data/1000000/0001000000-26-000000.txt
4           Resolve Fail Co                 1000002     2026-09-10  edgar/data/1000002/0001000002-26-000002.txt
4           Publish Fail Co                 1000003     2026-09-10  edgar/data/1000003/0001000003-26-000003.txt
4           Dup Fail Co                     1000004     2026-09-10  edgar/data/1000004/0001000004-26-000004.txt
4           Dup Success Co                  9000004     2026-09-10  edgar/data/9000004/0001000004-26-000004.txt
4           Clean Success Co                1000005     2026-09-10  edgar/data/1000005/0001000005-26-000005.txt
4           Rejected Co                     1000006     2026-09-10  edgar/data/1000006/0001000006-26-000006.txt`

const validIndexJSON = `{"directory":{"item":[{"name":"primary_doc.xml","type":"4","size":"512"}]}}`
const validDocXML = `<ownershipDocument><stub>test</stub></ownershipDocument>`

// secResponse is the canned response newFakeSECServer replies with for an
// exactly-matched request path.
type secResponse struct {
	status int
	body   string
}

// newFakeSECServer replies to each request path registered in paths. A
// daily-index path that isn't registered gets a 404, as SEC returns for a
// date with no index. Any other unregistered path fails the test.
func newFakeSECServer(t *testing.T, paths map[string]secResponse) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if resp, ok := paths[r.URL.Path]; ok {
			w.WriteHeader(resp.status)
			w.Write([]byte(resp.body))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/Archives/edgar/daily-index/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		t.Errorf("fake server got an unexpected request: %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
}

func TestPollOnce_DailyIndexFails(t *testing.T) {
	// Server 500s on everything, including every date's daily index.
	// pollOnce should return an error without ever reaching the per-filing
	// loop. (Not 404: pollOnce treats that as "no index for this date" and
	// returns no error.)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := newEdgarClient(EdgarClientConfig{
		UserAgent:         "edgar-fetcher-test/0.1",
		RequestsPerSecond: 1_000_000,
		BaseURL:           server.URL,
	})
	publisher := &fakePublisher{}
	seen := make(map[string]struct{})

	err := pollOnce(context.Background(), client, publisher, seen, testNow, loadSECLocation(t))

	if err == nil {
		t.Fatal("got nil error, want one propagated from fetchDailyIndex")
	}
	if len(seen) != 0 {
		t.Errorf("seen = %+v, want empty — nothing should be processed", seen)
	}
	if len(publisher.published) != 0 {
		t.Errorf("published = %+v, want none", publisher.published)
	}
}

func TestPollOnce_MixedBatch(t *testing.T) {
	server := newFakeSECServer(t, map[string]secResponse{
		testIndexPath: {status: http.StatusOK, body: dailyIndexFixture},

		// RESOLVE_FAIL: index.json 404s, so resolveFilingXML fails.
		"/Archives/edgar/data/1000002/000100000226000002/index.json": {status: http.StatusNotFound},

		// PUBLISH_FAIL: resolves fine; fakePublisher is configured below
		// to fail this one specifically.
		"/Archives/edgar/data/1000003/000100000326000003/index.json":       {status: http.StatusOK, body: validIndexJSON},
		"/Archives/edgar/data/1000003/000100000326000003/primary_doc.xml": {status: http.StatusOK, body: validDocXML},

		// DUP_FAIL / DUP_SUCCESS: same accession number, different CIKs —
		// first occurrence fails at the index.json hop, second succeeds.
		"/Archives/edgar/data/1000004/000100000426000004/index.json":       {status: http.StatusNotFound},
		"/Archives/edgar/data/9000004/000100000426000004/index.json":       {status: http.StatusOK, body: validIndexJSON},
		"/Archives/edgar/data/9000004/000100000426000004/primary_doc.xml": {status: http.StatusOK, body: validDocXML},

		// CLEAN_SUCCESS: resolves and publishes with no issues.
		"/Archives/edgar/data/1000005/000100000526000005/index.json":       {status: http.StatusOK, body: validIndexJSON},
		"/Archives/edgar/data/1000005/000100000526000005/primary_doc.xml": {status: http.StatusOK, body: validDocXML},

		// REJECTED: resolves fine; fakePublisher is configured below to
		// reject this one, as the parser would with a 422.
		"/Archives/edgar/data/1000006/000100000626000006/index.json":       {status: http.StatusOK, body: validIndexJSON},
		"/Archives/edgar/data/1000006/000100000626000006/primary_doc.xml": {status: http.StatusOK, body: validDocXML},

		// Deliberately NOT registering any path for ALREADY_SEEN
		// (1000000/000100000026000000) — if pollOnce's dedup check is
		// broken and it tries to resolve this filing anyway, the fake
		// server's default branch will fail the test via t.Errorf.
	})
	defer server.Close()

	client := newEdgarClient(EdgarClientConfig{
		UserAgent:         "edgar-fetcher-test/0.1",
		RequestsPerSecond: 1_000_000,
		BaseURL:           server.URL,
	})
	publisher := &fakePublisher{
		failFor:     map[string]bool{"0001000003-26-000003": true}, // PUBLISH_FAIL
		rejectedFor: map[string]bool{"0001000006-26-000006": true}, // REJECTED
	}
	seen := map[string]struct{}{
		"0001000000-26-000000": {}, // pre-seed ALREADY_SEEN as already processed
	}

	err := pollOnce(context.Background(), client, publisher, seen, testNow, loadSECLocation(t))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantSeen := map[string]struct{}{
		"0001000000-26-000000": {}, // pre-existing, untouched
		"0001000004-26-000004": {}, // DUP_SUCCESS — the second duplicate, which won
		"0001000005-26-000005": {}, // CLEAN_SUCCESS
		"0001000006-26-000006": {}, // REJECTED — seen so it isn't retried, though never published
	}
	if len(seen) != len(wantSeen) {
		t.Errorf("seen has %d entries, want %d\n  got:  %+v\n  want: %+v", len(seen), len(wantSeen), seen, wantSeen)
	}
	for acc := range wantSeen {
		if _, ok := seen[acc]; !ok {
			t.Errorf("seen is missing accession %q", acc)
		}
	}

	if len(publisher.published) != 2 {
		t.Fatalf("got %d published envelopes, want 2: %+v", len(publisher.published), publisher.published)
	}
	publishedAccessions := map[string]bool{}
	for _, env := range publisher.published {
		publishedAccessions[env.AccessionNumber] = true
	}
	for _, want := range []string{"0001000004-26-000004", "0001000005-26-000005"} {
		if !publishedAccessions[want] {
			t.Errorf("expected %q to have been published, but it wasn't: %+v", want, publisher.published)
		}
	}
	if publishedAccessions["0001000003-26-000003"] {
		t.Error("PUBLISH_FAIL's accession appears in published — it should have failed, not succeeded")
	}
	if publishedAccessions["0001000006-26-000006"] {
		t.Error("REJECTED's accession appears in published — it should have been rejected, not succeeded")
	}
}

// singleFilingIndex is a daily index with one Form 4 filing, resolvable
// through singleFilingPaths.
const singleFilingIndex = `Form Type   Company Name                    CIK         Date Filed  File Name
4           Clean Success Co                1000005     2026-09-10  edgar/data/1000005/0001000005-26-000005.txt`

const singleFilingAccession = "0001000005-26-000005"

// singleFilingPaths returns the responses that resolve singleFilingIndex's
// filing, plus the given daily-index responses.
func singleFilingPaths(indexes map[string]secResponse) map[string]secResponse {
	paths := map[string]secResponse{
		"/Archives/edgar/data/1000005/000100000526000005/index.json":      {status: http.StatusOK, body: validIndexJSON},
		"/Archives/edgar/data/1000005/000100000526000005/primary_doc.xml": {status: http.StatusOK, body: validDocXML},
	}
	for path, response := range indexes {
		paths[path] = response
	}
	return paths
}

// failOncePublisher fails its first Publish call with a transient error and
// accepts every later one.
type failOncePublisher struct {
	attempts  int
	published []FilingEnvelope
}

func (p *failOncePublisher) Publish(ctx context.Context, envelope FilingEnvelope) error {
	p.attempts++
	if p.attempts == 1 {
		return fmt.Errorf("simulated transient failure")
	}
	p.published = append(p.published, envelope)
	return nil
}

func TestPollOnce_Lookback(t *testing.T) {
	const (
		september8Index = "/Archives/edgar/daily-index/2026/QTR3/form.20260908.idx"
		september9Index = "/Archives/edgar/daily-index/2026/QTR3/form.20260909.idx"
	)
	filingIndex := secResponse{status: http.StatusOK, body: singleFilingIndex}

	// Dates without an entry in indexes return a 404.
	tests := []struct {
		name            string
		indexes         map[string]secResponse
		wantErrContains string // empty means "expect no error"
	}{
		{
			name:    "missing indexes do not stop a later date or return an error",
			indexes: map[string]secResponse{testIndexPath: filingIndex},
		},
		{
			name: "a failed index does not stop a later date but is returned",
			indexes: map[string]secResponse{
				september8Index: {status: http.StatusInternalServerError},
				testIndexPath:   filingIndex,
			},
			wantErrContains: "2026-09-08",
		},
		{
			name: "a filing listed on two dates is published once",
			indexes: map[string]secResponse{
				september9Index: filingIndex,
				testIndexPath:   filingIndex,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := newFakeSECServer(t, singleFilingPaths(tt.indexes))
			defer server.Close()
			client := newEdgarClient(EdgarClientConfig{
				UserAgent:         "edgar-fetcher-test/0.1",
				RequestsPerSecond: 1_000_000,
				BaseURL:           server.URL,
			})
			publisher := &fakePublisher{}

			err := pollOnce(context.Background(), client, publisher, make(map[string]struct{}), testNow, loadSECLocation(t))

			if tt.wantErrContains == "" && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if tt.wantErrContains != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErrContains)) {
				t.Errorf("got error %v, want one containing %q", err, tt.wantErrContains)
			}
			if len(publisher.published) != 1 || publisher.published[0].AccessionNumber != singleFilingAccession {
				t.Errorf("published = %+v, want only %s", publisher.published, singleFilingAccession)
			}
		})
	}
}

// A filing whose publish fails stays out of seen, so a filing from an earlier
// date is retried on the next cycle.
func TestPollOnce_RetriesFilingFromEarlierDate(t *testing.T) {
	server := newFakeSECServer(t, singleFilingPaths(map[string]secResponse{
		"/Archives/edgar/daily-index/2026/QTR3/form.20260909.idx": {status: http.StatusOK, body: singleFilingIndex},
	}))
	defer server.Close()
	client := newEdgarClient(EdgarClientConfig{
		UserAgent:         "edgar-fetcher-test/0.1",
		RequestsPerSecond: 1_000_000,
		BaseURL:           server.URL,
	})
	publisher := &failOncePublisher{}
	seen := make(map[string]struct{})

	for cycle := 1; cycle <= 3; cycle++ {
		if err := pollOnce(context.Background(), client, publisher, seen, testNow, loadSECLocation(t)); err != nil {
			t.Fatalf("cycle %d: unexpected error: %v", cycle, err)
		}
	}

	if publisher.attempts != 2 || len(publisher.published) != 1 {
		t.Errorf("got %d attempts and %d published, want 2 and 1", publisher.attempts, len(publisher.published))
	}
}
