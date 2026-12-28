package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// lookbackDays is how many calendar days each poll checks, including today.
// See ADR-0009.
const lookbackDays = 4

// errDailyIndexNotFound means SEC has no index file for the requested date:
// a weekend, a holiday, or a file that isn't published yet. It's expected
// during normal polling. Callers check for it with errors.Is.
var errDailyIndexNotFound = errors.New("daily index not found")

// lookbackDates returns the calendar days to check, oldest first, so filings
// about to leave the window are tried before newer ones. "Today" is the date
// in location at the instant now.
//
// It steps back with AddDate because a day isn't always 24 hours: subtracting
// 24-hour blocks can land on the wrong date around a clock change.
func lookbackDates(now time.Time, location *time.Location) []time.Time {
	today := now.In(location)
	dates := make([]time.Time, 0, lookbackDays)
	for daysBack := lookbackDays - 1; daysBack >= 0; daysBack-- {
		dates = append(dates, today.AddDate(0, 0, -daysBack))
	}
	return dates
}

// dailyIndexURL builds the URL for a given day's form-sorted index file,
// under whatever host baseURL points at. EDGAR groups these by calendar
// quarter, e.g.:
//
//	{baseURL}/Archives/edgar/daily-index/2026/QTR3/form.20260728.idx
func dailyIndexURL(baseURL string, date time.Time) string {
	quarter := (int(date.Month())-1)/3 + 1
	return fmt.Sprintf(
		"%s/Archives/edgar/daily-index/%d/QTR%d/form.%s.idx",
		baseURL, date.Year(), quarter, date.Format("20060102"),
	)
}

// fetchDailyIndex downloads and parses one day's form.idx, returning only
// rows matching formType (we only care about "4" for now, but keeping this
// parameterized means 10-Q ingestion later reuses this exact function).
//
// The .idx format is fixed-width plain text, not CSV/JSON — EDGAR has kept
// this format for backward compatibility since the 1990s. We locate column
// boundaries from the header row itself rather than hardcoding character
// offsets, since EDGAR has shifted exact widths across format eras before.
//
// A 404 returns an error wrapping errDailyIndexNotFound, so callers can tell
// a missing index apart from one that has no matching filings.
func fetchDailyIndex(ctx context.Context, client *edgarClient, date time.Time, formType string) ([]FilingRef, error) {
	url := dailyIndexURL(client.baseURL, date)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building request for %s: %w", url, err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching daily index %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", errDailyIndexNotFound, url)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("daily index %s returned status %d", url, resp.StatusCode)
	}

	return parseFormIndex(resp.Body, formType)
}

// columnOffsets records where each column starts, discovered from the
// header line of the .idx file rather than hardcoded.
type columnOffsets struct {
	formType, companyName, cik, dateFiled, fileName int
}

// parseFormIndex scans a daily form.idx body and returns one FilingRef per
// row whose Form Type matches formType. Column positions are read from the
// header line at runtime rather than hardcoded, but header detection
// requires the line to literally start with "Form Type" — if it doesn't,
// every row is silently skipped with no error. Column offsets are also
// trusted positionally with no ordering check, so a reordered or shifted
// header can panic or silently drop matching rows (see dailyindex_test.go).
//
// Duplicate accession numbers across rows are intentional (issuer +
// reporting owner) and are not deduped here — that's main.go's job.
func parseFormIndex(body io.Reader, formType string) ([]FilingRef, error) {
	scanner := bufio.NewScanner(body)
	// .idx files can have long lines (long company names); grow the buffer
	// past bufio's default 64KB scan limit just in case.
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var cols *columnOffsets
	var refs []FilingRef

	for scanner.Scan() {
		line := scanner.Text()

		// The header row is our anchor for column positions. It looks like:
		// "Form Type   Company Name                    CIK         Date Filed  File Name"
		if cols == nil && strings.HasPrefix(line, "Form Type") {
			cols = &columnOffsets{
				formType:    strings.Index(line, "Form Type"),
				companyName: strings.Index(line, "Company Name"),
				cik:         strings.Index(line, "CIK"),
				dateFiled:   strings.Index(line, "Date Filed"),
				fileName:    strings.Index(line, "File Name"),
			}
			continue
		}

		// Skip everything before we've found the header, and skip the
		// "----" separator line that follows it.
		if cols == nil || strings.HasPrefix(line, "---") {
			continue
		}
		if len(line) < cols.fileName {
			continue // malformed/short line — skip rather than panic on a slice out of range
		}

		row := FilingRef{
			FormType:    strings.TrimSpace(line[cols.formType:cols.companyName]),
			CompanyName: strings.TrimSpace(line[cols.companyName:cols.cik]),
			CIK:         strings.TrimSpace(line[cols.cik:cols.dateFiled]),
			DateFiled:   strings.TrimSpace(line[cols.dateFiled:cols.fileName]),
			FileName:    strings.TrimSpace(line[cols.fileName:]),
		}

		if row.FormType == formType {
			refs = append(refs, row)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scanning form index: %w", err)
	}
	return refs, nil
}
