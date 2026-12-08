package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// anthropicSource reads Claude spend from Anthropic's Usage and Cost
// Analytics API: usage charges for the API, Claude Code and Claude
// Enterprise. Seat fees are not in that data.
type anthropicSource struct{ client anthropic.Client }

const anthropicAPI = "https://api.anthropic.com"

// newAnthropicSource builds the client by hand, ignoring
// ANTHROPIC_BASE_URL, ANTHROPIC_CUSTOM_HEADERS and the like, so the admin
// key only ever goes to base.
func newAnthropicSource(key, base string) anthropicSource {
	return anthropicSource{anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithBaseURL(base),
		option.WithAPIKey(key),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(3),
	)}
}

func (anthropicSource) Vendor() string { return "Anthropic" }

const (
	// The API serves at most 31 days per request.
	anthropicMaxDays = 31
	// The SDK waits as long as the API asks after "too many requests";
	// this bounds the whole read.
	anthropicTimeout = 10 * time.Minute
)

func (a anthropicSource) Spend(ctx context.Context, w window) (spend, error) {
	ctx, cancel := context.WithTimeout(ctx, anthropicTimeout)
	defer cancel()
	var charges []charge
	var refreshed time.Time
	for _, span := range spans(w.from, w.end, anthropicMaxDays) {
		got, r, err := a.span(ctx, span)
		// A page cursor expires when new data lands during the read; the
		// span then has to be read again from the start.
		for try := 1; isGone(err) && try < 3; try++ {
			got, r, err = a.span(ctx, span)
		}
		if err != nil {
			return spend{}, err
		}
		charges = append(charges, got...)
		if !r.IsZero() && (refreshed.IsZero() || r.Before(refreshed)) {
			refreshed = r
		}
	}
	s := w.split(charges)
	switch {
	case refreshed.IsZero():
		s.notes = append(s.notes, "no cost data has been published for these dates yet")
	case refreshed.Before(w.end):
		s.notes = append(s.notes, fmt.Sprintf("figures are complete only up to %s UTC; later days may still rise",
			refreshed.UTC().Format("2006-01-02 15:04")))
	}
	return s, nil
}

// span reads one request's worth of days, page by page. refreshed is how
// far the data was complete, or zero if nothing has been published.
func (a anthropicSource) span(ctx context.Context, span [2]time.Time) (out []charge, refreshed time.Time, err error) {
	page, err := a.client.Beta.Organization.Analytics.Cost.List(ctx, anthropic.BetaOrganizationAnalyticsCostListParams{
		StartingAt:      span[0],
		EndingAt:        anthropic.Time(span[1]),
		TimeBucketWidth: anthropic.BetaAnalyticsTimeBucketWidthDay,
		GroupBy: []anthropic.BetaAnalyticsCostGroupBy{
			anthropic.BetaAnalyticsCostGroupByProduct,
			anthropic.BetaAnalyticsCostGroupByModel,
			anthropic.BetaAnalyticsCostGroupByCostType,
			anthropic.BetaAnalyticsCostGroupByTokenType,
		},
		Limit: anthropic.Int(1000),
	})
	for err == nil && page != nil {
		if page.JSON.DataRefreshedAt.Valid() && (refreshed.IsZero() || page.DataRefreshedAt.Before(refreshed)) {
			refreshed = page.DataRefreshedAt
		}
		for _, r := range page.Data {
			// Amounts are decimal strings in cents, after discounts and
			// before credits.
			cents, perr := strconv.ParseFloat(r.Cost.Amount, 64)
			if perr != nil || math.IsNaN(cents) || math.IsInf(cents, 0) {
				return nil, time.Time{}, fmt.Errorf("unreadable amount %q", r.Cost.Amount)
			}
			if c := r.Cost.Currency; c != "" && !strings.EqualFold(c, "usd") {
				return nil, time.Time{}, fmt.Errorf("billed in %s; only US dollars are supported", c)
			}
			out = append(out, charge{
				date:    r.StartingAt.UTC().Format(isoDate),
				service: claudeProduct(r.Group.Product),
				item:    claudeItem(r.Group),
				usd:     cents / 100,
			})
		}
		page, err = page.GetNextPage()
	}
	return out, refreshed, err
}

func isGone(err error) bool {
	var apiErr *anthropic.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusGone
}

var claudeProducts = map[string]string{
	"messages_api":          "Claude API",
	"message_batches_api":   "Claude API, batch jobs",
	"managed_agents_api":    "Managed Agents",
	"claude_code":           "Claude Code",
	"cc_security_autopatch": "Claude Code security fixes",
	"chat":                  "Claude chat",
	"chat_cowork_unified":   "Claude chat and Cowork",
	"cowork":                "Claude Cowork",
	"claude_console":        "Claude Console",
	"claude_design":         "Claude Design",
	"claude_in_chrome":      "Claude in Chrome",
	"claude_tag":            "Claude in Slack",
	"office_agent":          "Claude in Office apps",
}

func claudeProduct(p string) string {
	if name, ok := claudeProducts[p]; ok {
		return name
	}
	if p == "" || p == "other" {
		return "Other Claude usage"
	}
	return "Claude " + strings.ReplaceAll(p, "_", " ")
}

var claudeTokens = map[anthropic.BetaAnalyticsTokenType]string{
	anthropic.BetaAnalyticsTokenTypeUncachedInputTokens:                 "input tokens",
	anthropic.BetaAnalyticsTokenTypeOutputTokens:                        "output tokens",
	anthropic.BetaAnalyticsTokenTypeCacheReadInputTokens:                "cache reads",
	anthropic.BetaAnalyticsTokenTypeCacheCreationEphemeral5mInputTokens: "cache writes (5 minutes)",
	anthropic.BetaAnalyticsTokenTypeCacheCreationEphemeral1hInputTokens: "cache writes (1 hour)",
}

func claudeItem(g anthropic.BetaAnalyticsCostGroup) string {
	switch g.CostType {
	case anthropic.BetaAnalyticsGroupedCostTypeWebSearch:
		return "web searches"
	case anthropic.BetaAnalyticsGroupedCostTypeCodeExecution:
		return "code execution"
	case anthropic.BetaAnalyticsGroupedCostTypeSessionUsage:
		return "agent session runtime"
	case anthropic.BetaAnalyticsGroupedCostTypeTokens, "":
		what, ok := claudeTokens[g.TokenType]
		if !ok {
			what = "tokens"
			if g.TokenType != "" {
				what = strings.NewReplacer("_", " ", ".", " ").Replace(string(g.TokenType))
			}
		}
		if g.Model == "" {
			return what
		}
		return g.Model + ", " + what
	}
	return strings.ReplaceAll(string(g.CostType), "_", " ")
}
