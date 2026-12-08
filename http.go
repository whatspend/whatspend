package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

var httpClient = &http.Client{Timeout: time.Minute}

const (
	maxAttempts = 5
	// A vendor asking for a longer pause than this is treated as down.
	maxRetryWait = 2 * time.Minute
	maxBody      = 64 << 20
)

// retryBase is the first pause between attempts; it doubles each time.
var retryBase = time.Second

// getJSON sends a GET request and decodes a 200 response into out. These
// requests change nothing, so rate limits, server errors and dropped
// connections are retried a few times, waiting as long as the vendor
// asks. Any other status is an error carrying the start of the response.
func getJSON(req *http.Request, out any) error {
	for attempt := 1; ; attempt++ {
		wait, retry, err := fetchJSON(req, out)
		if err == nil {
			return nil
		}
		if !retry || attempt == maxAttempts {
			return err
		}
		if wait == 0 {
			wait = retryBase << (attempt - 1)
			wait += time.Duration(rand.Int64N(int64(wait)/4 + 1))
		}
		if wait >= 5*time.Second {
			fmt.Fprintf(os.Stderr, "whatspend: %s: %s; trying again in %s\n", req.URL.Host, clean(err.Error()), wait.Round(time.Second))
		}
		select {
		case <-time.After(wait):
		case <-req.Context().Done():
			return req.Context().Err()
		}
	}
}

// fetchJSON makes one attempt. wait is how long the vendor asked to
// pause before the next one, if it said.
func fetchJSON(req *http.Request, out any) (wait time.Duration, retry bool, err error) {
	resp, err := httpClient.Do(req.Clone(req.Context()))
	if err != nil {
		return 0, req.Context().Err() == nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return 0, true, err
	}
	status := fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(body[:min(len(body), 300)])))
	switch {
	case resp.StatusCode == http.StatusOK:
		if err := json.Unmarshal(body, out); err != nil {
			return 0, false, fmt.Errorf("unreadable response: %w", err)
		}
		return 0, false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		wait, ok := retryAfter(resp.Header.Get("Retry-After"))
		if ok && wait > maxRetryWait {
			return 0, false, fmt.Errorf("%w (asked to wait %s)", status, wait.Round(time.Second))
		}
		return wait, true, status
	}
	return 0, false, status
}

// retryAfter reads a Retry-After header, given in seconds or as a date.
func retryAfter(h string) (time.Duration, bool) {
	if h == "" {
		return 0, false
	}
	if s, err := strconv.Atoi(h); err == nil && s >= 0 {
		return time.Duration(s) * time.Second, true
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(0, time.Until(t)), true
	}
	return 0, false
}
