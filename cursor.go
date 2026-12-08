package main

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// cursorSource reads a Cursor team's usage charges from the Admin API's
// billing items. On non-Enterprise plans usage inside the plan is priced
// at zero there, so the total is what was charged on top of the seats;
// the seat fees themselves are not in that data.
type cursorSource struct{ key, base string }

func (cursorSource) Vendor() string { return "Cursor" }

// The API serves at most 31 days per request.
const cursorMaxDays = 31

var cursorProducts = map[string]string{
	"cursor":   "Cursor",
	"grok-bot": "Grok bot",
	"grok-api": "Grok API",
}

func (c cursorSource) Spend(ctx context.Context, w window) (spend, error) {
	// A big team has millions of billing items, so they are added up as
	// they arrive rather than kept.
	type key struct{ date, service, item string }
	sums := map[key]float64{}
	for _, span := range spans(w.from, w.end, cursorMaxDays) {
		q := url.Values{
			"startTime": {span[0].Format(time.RFC3339)},
			"endTime":   {span[1].Format(time.RFC3339)},
			// Leaves out credits and adjustments, as for the other vendors.
			"chargeCategory": {"usage"},
			"pageSize":       {"500"},
		}
		for {
			var page struct {
				Data []struct {
					EventTime time.Time `json:"eventTime"`
					Product   string    `json:"product"`
					Pricing   struct {
						Currency   string `json:"currency"`
						Contracted string `json:"contracted"`
					} `json:"pricing"`
					DisplayExtras struct {
						Model        string `json:"model"`
						DisplayLabel string `json:"displayLabel"`
					} `json:"displayExtras"`
				} `json:"data"`
				Pagination struct {
					HasMore    bool   `json:"hasMore"`
					NextCursor string `json:"nextCursor"`
				} `json:"pagination"`
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v2/teams/billing-items?"+q.Encode(), nil)
			if err != nil {
				return spend{}, err
			}
			req.SetBasicAuth(c.key, "")
			if err := getJSON(req, &page); err != nil {
				return spend{}, err
			}
			for _, it := range page.Data {
				// An item with no price adds nothing.
				if it.Pricing.Contracted == "" {
					continue
				}
				usd, err := strconv.ParseFloat(it.Pricing.Contracted, 64)
				if err != nil || math.IsNaN(usd) || math.IsInf(usd, 0) {
					return spend{}, fmt.Errorf("unreadable amount %q", it.Pricing.Contracted)
				}
				if usd == 0 {
					continue
				}
				if cur := it.Pricing.Currency; cur != "" && !strings.EqualFold(cur, "usd") {
					return spend{}, fmt.Errorf("billed in %s; only US dollars are supported", cur)
				}
				service, ok := cursorProducts[it.Product]
				switch {
				case ok:
				case it.Product == "":
					service = "Other usage"
				default:
					service = it.Product
				}
				item := it.DisplayExtras.Model
				if item == "" {
					item = it.DisplayExtras.DisplayLabel
				}
				if item == "" {
					item = "other usage"
				}
				sums[key{it.EventTime.UTC().Format(isoDate), service, item}] += usd
			}
			if !page.Pagination.HasMore || page.Pagination.NextCursor == "" {
				break
			}
			q.Set("cursor", page.Pagination.NextCursor)
		}
	}
	charges := make([]charge, 0, len(sums))
	for k, usd := range sums {
		charges = append(charges, charge{k.date, k.service, k.item, usd})
	}
	sort.Slice(charges, func(i, j int) bool {
		a, b := charges[i], charges[j]
		if a.date != b.date {
			return a.date < b.date
		}
		if a.service != b.service {
			return a.service < b.service
		}
		return a.item < b.item
	})
	return w.split(charges), nil
}
