package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/aws/aws-sdk-go-v2/aws"
)

func init() {
	// Keep retry pauses short in tests.
	retryBase = time.Millisecond
}

func day(s string) time.Time {
	t, err := time.Parse(isoDate, s)
	if err != nil {
		panic(err)
	}
	return t
}

// A window running to 11 December 2026, long enough to need two
// 31-day requests.
var testWindow = window{from: day("2026-10-12"), prevStart: day("2026-10-12"), curStart: day("2026-11-11"), end: billDay}

func TestSplitAndSpans(t *testing.T) {
	s := testWindow.split([]charge{
		{"2026-11-11", "a", "x", 1},
		{"2026-12-10", "a", "x", 2},
		{"2026-11-10", "a", "x", 4},
		{"2026-10-12", "b", "y", 8},
	})
	if s.cur[itemKey{"a", "x"}] != 3 || s.prev[itemKey{"a", "x"}] != 4 || s.prev[itemKey{"b", "y"}] != 8 {
		t.Errorf("split = %+v", s)
	}
	if s.daily["a"]["2026-11-10"] != 4 || len(s.daily["a"]) != 3 {
		t.Errorf("daily = %+v", s.daily)
	}

	got := spans(testWindow.from, testWindow.end, 31)
	if len(got) != 2 || !got[0][1].Equal(day("2026-11-12")) || !got[1][0].Equal(day("2026-11-12")) || !got[1][1].Equal(billDay) {
		t.Errorf("spans = %v", got)
	}
}

// recorder keeps the requests a fake server received.
type recorder struct {
	mu   sync.Mutex
	reqs []*http.Request
}

func (r *recorder) add(req *http.Request) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reqs = append(r.reqs, req)
	return len(r.reqs)
}

func TestAnthropicSource(t *testing.T) {
	// The key must never follow ANTHROPIC_BASE_URL or pick up extra
	// headers from the environment.
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("request sent to ANTHROPIC_BASE_URL: %s", r.URL)
	}))
	defer trap.Close()
	t.Setenv("ANTHROPIC_BASE_URL", trap.URL)
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Leak: yes")

	var rec recorder
	expired := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		q := r.URL.Query()
		start := q.Get("starting_at")
		w.Header().Set("Content-Type", "application/json")
		if q.Get("page") == "" {
			// Amounts are cents: 1000.000000 is $10.
			fmt.Fprintf(w, `{"data":[{"starting_at":%q,"ending_at":%q,
				"group":{"product":"claude_code","model":"claude-opus-5-5","cost_type":"tokens","token_type":"output_tokens"},
				"cost":{"amount":"1000.000000","list_amount":"1200.000000","currency":"USD","requests":7}}],
				"has_more":true,"next_page":"p2","data_refreshed_at":"2026-12-10T02:00:00Z"}`, start, start)
			return
		}
		// The first cursor expires once, as when new data lands mid-read.
		if !expired {
			expired = true
			w.WriteHeader(http.StatusGone)
			fmt.Fprint(w, `{"type":"error","error":{"type":"cursor_expired","message":"cursor expired"}}`)
			return
		}
		fmt.Fprintf(w, `{"data":[{"starting_at":%q,"ending_at":%q,
			"group":{"product":"messages_api","model":null,"cost_type":"web_search","token_type":null},
			"cost":{"amount":"250.500000","list_amount":"250.500000","currency":"USD","requests":3}}],
			"has_more":false,"next_page":null,"data_refreshed_at":"2026-12-10T02:00:00Z"}`, start, start)
	}))
	defer srv.Close()

	s, err := newAnthropicSource("admin-key", srv.URL).Spend(context.Background(), testWindow)
	if err != nil {
		t.Fatal(err)
	}
	code := itemKey{"Claude Code", "claude-opus-5-5, output tokens"}
	search := itemKey{"Claude API", "web searches"}
	// The first 31-day request starts in the previous period, the second
	// in the current one; each has two pages, and the restarted read is
	// not counted twice.
	if !near(s.cur[code], 10) || !near(s.cur[search], 2.505) || !near(s.prev[code], 10) || !near(s.prev[search], 2.505) {
		t.Errorf("spend = %+v", s)
	}
	if !near(s.daily["Claude Code"]["2026-10-12"], 10) || !near(s.daily["Claude Code"]["2026-11-12"], 10) {
		t.Errorf("daily = %+v", s.daily)
	}
	if len(s.notes) != 1 || !strings.Contains(s.notes[0], "complete only up to 2026-12-10 02:00 UTC") {
		t.Errorf("notes = %q", s.notes)
	}
	if len(rec.reqs) != 6 {
		t.Fatalf("made %d requests, want 6", len(rec.reqs))
	}

	first := rec.reqs[0]
	if first.URL.Path != "/v1/organizations/analytics/cost" {
		t.Errorf("path = %s", first.URL.Path)
	}
	if !strings.Contains(first.Header.Get("anthropic-beta"), "analytics-usage-cost-2026-08-24") {
		t.Errorf("beta header = %q", first.Header.Get("anthropic-beta"))
	}
	if key := first.Header.Get("x-api-key") + first.Header.Get("authorization"); !strings.Contains(key, "admin-key") {
		t.Error("admin key not sent")
	}
	if first.Header.Get("X-Leak") != "" {
		t.Error("ANTHROPIC_CUSTOM_HEADERS was sent")
	}
	q := first.URL.Query()
	if got := strings.Join(q["group_by[]"], ","); got != "product,model,cost_type,token_type" {
		t.Errorf("group_by = %s", got)
	}
	if q.Get("starting_at") != "2026-10-12T00:00:00Z" || q.Get("ending_at") != "2026-11-12T00:00:00Z" || q.Get("time_bucket_width") != "1d" {
		t.Errorf("query = %s", first.URL.RawQuery)
	}
	if got := rec.reqs[4].URL.Query().Get("ending_at"); got != "2026-12-11T00:00:00Z" {
		t.Errorf("second span ends %s", got)
	}
}

func TestAnthropicNothingPublished(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[],"has_more":false,"next_page":null,"data_refreshed_at":null}`)
	}))
	defer srv.Close()
	s, err := newAnthropicSource("k", srv.URL).Spend(context.Background(), testWindow)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.notes) != 1 || !strings.Contains(s.notes[0], "no cost data") {
		t.Errorf("notes = %q", s.notes)
	}
}

func TestClaudeNames(t *testing.T) {
	for in, want := range map[string]string{
		"claude_in_chrome":    "Claude in Chrome",
		"chat_cowork_unified": "Claude chat and Cowork",
		"some_new_product":    "Claude some new product",
		"":                    "Other Claude usage",
	} {
		if got := claudeProduct(in); got != want {
			t.Errorf("claudeProduct(%q) = %q, want %q", in, got, want)
		}
	}
	g := anthropic.BetaAnalyticsCostGroup{Model: "claude-haiku-5-5", CostType: "tokens", TokenType: "cache_creation.ephemeral_1h_input_tokens"}
	if got := claudeItem(g); got != "claude-haiku-5-5, cache writes (1 hour)" {
		t.Errorf("item = %q", got)
	}
	if got := claudeItem(anthropic.BetaAnalyticsCostGroup{CostType: "session_usage"}); got != "agent session runtime" {
		t.Errorf("item = %q", got)
	}
	if got := claudeItem(anthropic.BetaAnalyticsCostGroup{Model: "m", CostType: "tokens", TokenType: "new_kind.of_tokens"}); got != "m, new kind of tokens" {
		t.Errorf("item = %q", got)
	}
}

func TestOpenAISource(t *testing.T) {
	var rec recorder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := rec.add(r)
		if r.Header.Get("Authorization") != "Bearer admin-key" {
			http.Error(w, `{"error":{"message":"Incorrect API key provided"}}`, http.StatusUnauthorized)
			return
		}
		// The first request meets a passing server error.
		if n == 1 {
			http.Error(w, "upstream hiccup", http.StatusBadGateway)
			return
		}
		if r.URL.Query().Get("page") == "" {
			fmt.Fprintf(w, `{"object":"page","data":[{"object":"bucket","start_time":%d,"end_time":%d,"results":[
				{"object":"organization.costs.result","amount":{"value":0.06,"currency":"usd"},"line_item":"gpt-6.2-astra, input_tokens","project_id":null}]}],
				"has_more":true,"next_page":"n2"}`, day("2026-11-20").Unix(), day("2026-11-21").Unix())
			return
		}
		fmt.Fprintf(w, `{"object":"page","data":[{"object":"bucket","start_time":%d,"end_time":%d,"results":[
			{"object":"organization.costs.result","amount":{"value":1.5,"currency":"usd"},"line_item":null,"project_id":null}]}],
			"has_more":false,"next_page":null}`, day("2026-10-20").Unix(), day("2026-10-21").Unix())
	}))
	defer srv.Close()

	s, err := openaiSource{"admin-key", srv.URL}.Spend(context.Background(), testWindow)
	if err != nil {
		t.Fatal(err)
	}
	if !near(s.cur[itemKey{"API usage", "gpt-6.2-astra, input tokens"}], 0.06) || !near(s.prev[itemKey{"API usage", "other charges"}], 1.5) {
		t.Errorf("spend = %+v", s)
	}
	if !near(s.daily["API usage"]["2026-11-20"], 0.06) {
		t.Errorf("daily = %+v", s.daily)
	}
	if len(rec.reqs) != 3 || rec.reqs[2].URL.Query().Get("page") != "n2" {
		t.Fatalf("made %d requests", len(rec.reqs))
	}
	q := rec.reqs[1].URL.Query()
	if rec.reqs[1].URL.Path != "/v1/organization/costs" || q.Get("group_by") != "line_item" || q.Get("bucket_width") != "1d" || q.Get("limit") != "31" ||
		q.Get("start_time") != fmt.Sprint(day("2026-10-12").Unix()) || q.Get("end_time") != fmt.Sprint(billDay.Unix()) {
		t.Errorf("request = %s?%s", rec.reqs[1].URL.Path, rec.reqs[1].URL.RawQuery)
	}

	_, err = openaiSource{"wrong", srv.URL}.Spend(context.Background(), testWindow)
	if err == nil || !strings.Contains(err.Error(), "401") || !strings.Contains(err.Error(), "Incorrect API key") {
		t.Errorf("bad key error = %v", err)
	}
}

func TestOtherCurrenciesAreRefused(t *testing.T) {
	openai := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"start_time":1792800000,"results":[{"amount":{"value":5,"currency":"eur"},"line_item":"x"}]}],"has_more":false}`)
	}))
	defer openai.Close()
	cursor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"eventTime":"2026-11-01T00:00:00Z","product":"cursor","pricing":{"currency":"EUR","contracted":"5"}}],"pagination":{"hasMore":false}}`)
	}))
	defer cursor.Close()
	anth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"starting_at":"2026-11-01T00:00:00Z","ending_at":"2026-11-02T00:00:00Z","group":{"product":"chat"},
			"cost":{"amount":"500.000000","currency":"EUR"}}],"has_more":false,"data_refreshed_at":"2026-12-11T00:00:00Z"}`)
	}))
	defer anth.Close()
	for _, src := range []Source{openaiSource{"k", openai.URL}, cursorSource{"k", cursor.URL}, newAnthropicSource("k", anth.URL)} {
		if _, err := src.Spend(context.Background(), testWindow); err == nil || !strings.Contains(err.Error(), "only US dollars") {
			t.Errorf("%s: err = %v", src.Vendor(), err)
		}
	}
}

func TestCursorSource(t *testing.T) {
	var rec recorder
	limited, failed := false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limited {
			// The first call is told to wait and come back.
			limited = true
			w.Header().Set("Retry-After", "0")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		q := r.URL.Query()
		if q.Get("cursor") == "c2" && !failed {
			// A query that ran too long on the vendor's side.
			failed = true
			http.Error(w, "query timeout", http.StatusInternalServerError)
			return
		}
		rec.add(r)
		switch {
		case q.Get("startTime") == "2026-10-12T00:00:00Z" && q.Get("cursor") == "":
			fmt.Fprint(w, `{"data":[
				{"eventTime":"2026-10-15T09:30:00.123Z","product":"cursor","chargeCategory":"usage","usageType":"on_demand",
				 "pricing":{"currency":"USD","contracted":"1.2500000000"},"displayExtras":{"model":"claude-opus-5-5"}},
				{"eventTime":"2026-10-15T10:00:00.000Z","product":"cursor","chargeCategory":"usage","usageType":"included",
				 "pricing":{"currency":"USD","contracted":"0.0000000000"},"displayExtras":{"model":"claude-opus-5-5"}},
				{"eventTime":"2026-10-15T11:00:00.000Z","product":"cursor","chargeCategory":"usage","usageType":"credits",
				 "pricing":{"currency":"USD","contracted":null},"displayExtras":{"model":"claude-opus-5-5"}}],
				"pagination":{"hasMore":true,"nextCursor":"c2"}}`)
		case q.Get("cursor") == "c2":
			fmt.Fprint(w, `{"data":[
				{"eventTime":"2026-10-16T00:00:01.000Z","product":"grok-bot","chargeCategory":"usage","usageType":"on_demand",
				 "pricing":{"currency":"USD","contracted":"0.7500000000"},"displayExtras":{"displayLabel":"PR review"}},
				{"eventTime":"2026-10-16T00:00:02.000Z","chargeCategory":"usage","usageType":"on_demand",
				 "pricing":{"currency":"USD","contracted":"0.5000000000"}}],
				"pagination":{"hasMore":false,"nextCursor":null}}`)
		default:
			fmt.Fprint(w, `{"data":[
				{"eventTime":"2026-12-01T12:00:00.000Z","product":"cursor","chargeCategory":"usage","usageType":"on_demand",
				 "pricing":{"currency":"USD","contracted":"3.0000000000"},"displayExtras":{"model":"claude-opus-5-5"}},
				{"eventTime":"2026-12-01T13:00:00.000Z","product":"cursor","chargeCategory":"usage","usageType":"on_demand",
				 "pricing":{"currency":"USD","contracted":"-1.0000000000"},"displayExtras":{"model":"claude-opus-5-5"}}],
				"pagination":{"hasMore":false,"nextCursor":null}}`)
		}
	}))
	defer srv.Close()

	s, err := cursorSource{"team-key", srv.URL}.Spend(context.Background(), testWindow)
	if err != nil {
		t.Fatal(err)
	}
	opus := itemKey{"Cursor", "claude-opus-5-5"}
	// Usage inside the plan, priced at zero or not at all, adds nothing;
	// a negative correction is netted.
	if !near(s.prev[opus], 1.25) || !near(s.prev[itemKey{"Grok bot", "PR review"}], 0.75) || !near(s.prev[itemKey{"Other usage", "other usage"}], 0.5) ||
		!near(s.cur[opus], 2) || len(s.prev) != 3 {
		t.Errorf("spend = %+v", s)
	}
	if !near(s.daily["Cursor"]["2026-10-15"], 1.25) {
		t.Errorf("daily = %+v", s.daily)
	}
	if len(rec.reqs) != 3 {
		t.Fatalf("made %d requests after the retries, want 3", len(rec.reqs))
	}
	first := rec.reqs[0]
	if user, pass, ok := first.BasicAuth(); !ok || user != "team-key" || pass != "" {
		t.Error("team key not sent as the basic-auth user name")
	}
	q := first.URL.Query()
	if first.URL.Path != "/v2/teams/billing-items" || q.Get("endTime") != "2026-11-12T00:00:00Z" || q.Get("chargeCategory") != "usage" {
		t.Errorf("request = %s?%s", first.URL.Path, first.URL.RawQuery)
	}
	if got := rec.reqs[2].URL.Query().Get("endTime"); got != "2026-12-11T00:00:00Z" {
		t.Errorf("last request ends %s", got)
	}
}

func TestRetries(t *testing.T) {
	for h, want := range map[string]time.Duration{"7": 7 * time.Second, "0": 0} {
		if got, ok := retryAfter(h); !ok || got != want {
			t.Errorf("retryAfter(%q) = %v, %v", h, got, ok)
		}
	}
	if got, ok := retryAfter(time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)); !ok || got < 80*time.Second || got > 91*time.Second {
		t.Errorf("date form = %v, %v", got, ok)
	}
	if _, ok := retryAfter("soon"); ok {
		t.Error("junk Retry-After accepted")
	}

	// A vendor that asks for a long pause, or keeps failing, gives up.
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path == "/long" {
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	var out any
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/long", nil)
	if err := getJSON(req, &out); err == nil || calls != 1 || !strings.Contains(err.Error(), "asked to wait 1h0m0s") {
		t.Errorf("long wait: %d calls, err %v", calls, err)
	}
	calls = 0
	req, _ = http.NewRequest(http.MethodGet, srv.URL+"/down", nil)
	if err := getJSON(req, &out); err == nil || calls != maxAttempts || !strings.Contains(err.Error(), "503") {
		t.Errorf("down: %d calls, err %v", calls, err)
	}
}

// isolateAWS hides the machine's own AWS setup from a test.
func isolateAWS(t *testing.T) string {
	dir := t.TempDir()
	for k, v := range map[string]string{
		"AWS_CONFIG_FILE":                        filepath.Join(dir, "config"),
		"AWS_SHARED_CREDENTIALS_FILE":            filepath.Join(dir, "credentials"),
		"AWS_EC2_METADATA_DISABLED":              "true",
		"AWS_PROFILE":                            "",
		"AWS_DEFAULT_PROFILE":                    "",
		"AWS_ACCESS_KEY_ID":                      "",
		"AWS_SECRET_ACCESS_KEY":                  "",
		"AWS_SESSION_TOKEN":                      "",
		"AWS_WEB_IDENTITY_TOKEN_FILE":            "",
		"AWS_ROLE_ARN":                           "",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI":     "",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "",
		"AWS_REGION":                             "",
		"AWS_DEFAULT_REGION":                     "",
		"ANTHROPIC_ADMIN_KEY":                    "",
		"OPENAI_ADMIN_KEY":                       "",
		"CURSOR_API_KEY":                         "",
	} {
		t.Setenv(k, v)
	}
	return dir
}

func vendorNames(sources []Source) string {
	var names []string
	for _, s := range sources {
		names = append(names, s.Vendor())
	}
	return strings.Join(names, ",")
}

func TestBillSources(t *testing.T) {
	ctx := context.Background()
	text, none := "text", ""
	c := common{profile: &none, format: &text}

	t.Run("names", func(t *testing.T) {
		isolateAWS(t)
		if _, err := billSources(ctx, c, "gcp"); err == nil || !strings.Contains(err.Error(), "unknown vendor") {
			t.Errorf("unknown vendor: %v", err)
		}
		// A vendor asked for by name must have its key.
		if _, err := billSources(ctx, c, "openai"); err == nil || !strings.Contains(err.Error(), "OPENAI_ADMIN_KEY") {
			t.Errorf("missing key: %v", err)
		}
		if _, err := billSources(ctx, c, ""); err == nil || !strings.Contains(err.Error(), "no vendor credentials") {
			t.Errorf("nothing set up: %v", err)
		}
		t.Setenv("ANTHROPIC_ADMIN_KEY", "a")
		t.Setenv("OPENAI_ADMIN_KEY", "b")
		t.Setenv("CURSOR_API_KEY", "c")
		sources, err := billSources(ctx, c, "Anthropic, openai,cursor")
		if err != nil || vendorNames(sources) != "Anthropic,OpenAI,Cursor" {
			t.Errorf("sources = %s, %v", vendorNames(sources), err)
		}
		// With no AWS set up at all, auto mode leaves it out quietly.
		if sources, _ := billSources(ctx, c, ""); vendorNames(sources) != "Anthropic,OpenAI,Cursor" {
			t.Errorf("auto = %s", vendorNames(sources))
		}
	})

	t.Run("broken AWS profile", func(t *testing.T) {
		isolateAWS(t)
		t.Setenv("AWS_PROFILE", "missing")
		t.Setenv("OPENAI_ADMIN_KEY", "b")
		// AWS is set up but broken: it is named in the bill, not dropped.
		sources, err := billSources(ctx, c, "")
		if err != nil || vendorNames(sources) != "AWS,OpenAI" {
			t.Fatalf("sources = %s, %v", vendorNames(sources), err)
		}
		if _, err := sources[0].Spend(ctx, testWindow); err == nil || !strings.Contains(err.Error(), "missing") {
			t.Errorf("AWS error = %v", err)
		}
		// And it does not stop a bill that does not ask for AWS.
		if sources, err := billSources(ctx, c, "openai"); err != nil || vendorNames(sources) != "OpenAI" {
			t.Errorf("openai only = %s, %v", vendorNames(sources), err)
		}
	})

	// Settings that show AWS was meant to be used keep it in the bill,
	// with its error, even when they are incomplete.
	t.Run("AWS set up only in part", func(t *testing.T) {
		dir := isolateAWS(t)
		t.Setenv("OPENAI_ADMIN_KEY", "b")
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
		sources, err := billSources(ctx, c, "")
		if err != nil || vendorNames(sources) != "AWS,OpenAI" {
			t.Fatalf("key without secret = %s, %v", vendorNames(sources), err)
		}
		if _, err := sources[0].Spend(ctx, testWindow); err == nil || !strings.Contains(err.Error(), "AWS_ACCESS_KEY_ID is set") {
			t.Errorf("AWS error = %v", err)
		}
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		os.WriteFile(filepath.Join(dir, "config"), []byte("[profile work]\nregion = eu-west-1\n"), 0o600)
		t.Setenv("AWS_PROFILE", "work")
		if sources, err := billSources(ctx, c, ""); err != nil || vendorNames(sources) != "AWS,OpenAI" {
			t.Errorf("profile with no credentials = %s, %v", vendorNames(sources), err)
		}
	})

	t.Run("AWS from the environment or a profile", func(t *testing.T) {
		dir := isolateAWS(t)
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		if sources, err := billSources(ctx, c, ""); err != nil || vendorNames(sources) != "AWS" {
			t.Errorf("env keys = %s, %v", vendorNames(sources), err)
		}

		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		os.WriteFile(filepath.Join(dir, "credentials"), []byte("[dev]\naws_access_key_id = AKIDEXAMPLE\naws_secret_access_key = secret\n"), 0o600)
		profile := "dev"
		if sources, err := billSources(ctx, common{profile: &profile, format: &text}, ""); err != nil || vendorNames(sources) != "AWS" {
			t.Errorf("profile = %s, %v", vendorNames(sources), err)
		}
	})
}

func TestFlags(t *testing.T) {
	for _, args := range [][]string{{"-format", "xml"}, {"us-east-1", "-min", "5"}, {"-nope"}} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		c := commonFlags(fs)
		fs.Float64("min", 1, "")
		if err := c.parse(fs, args); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	// A mistyped flag must not exit 2, which means a partial report.
	if err := run([]string{"bill", "-nope"}); !errors.Is(err, errUsage) {
		t.Errorf("bad flag: %v", err)
	}
	if err := run([]string{"waste", "-h"}); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("help: %v", err)
	}
	if _, err := resolveRegions(context.Background(), aws.Config{}, " , "); err == nil {
		t.Error("an empty region list was accepted")
	}
	got, _ := resolveRegions(context.Background(), aws.Config{}, "us-east-1, eu-west-1,US-EAST-1")
	if strings.Join(got, ",") != "us-east-1,eu-west-1" {
		t.Errorf("regions = %v", got)
	}
}

// strconv.ParseFloat accepts NaN and Inf, which would break every total.
func TestNonFiniteAmountsAreRefused(t *testing.T) {
	cursor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"eventTime":"2026-11-01T00:00:00Z","product":"cursor","pricing":{"currency":"USD","contracted":"NaN"}}],"pagination":{"hasMore":false}}`)
	}))
	defer cursor.Close()
	anth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"data":[{"starting_at":"2026-11-01T00:00:00Z","ending_at":"2026-11-02T00:00:00Z","group":{"product":"chat"},
			"cost":{"amount":"Infinity","currency":"USD"}}],"has_more":false,"data_refreshed_at":"2026-12-11T00:00:00Z"}`)
	}))
	defer anth.Close()
	for _, src := range []Source{cursorSource{"k", cursor.URL}, newAnthropicSource("k", anth.URL)} {
		if _, err := src.Spend(context.Background(), testWindow); err == nil || !strings.Contains(err.Error(), "unreadable amount") {
			t.Errorf("%s: err = %v", src.Vendor(), err)
		}
	}
}
