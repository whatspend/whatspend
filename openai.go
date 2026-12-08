package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// openaiSource reads OpenAI API spend from the organization costs
// endpoint. Seat fees for ChatGPT plans are not in that data.
type openaiSource struct{ key, base string }

func (openaiSource) Vendor() string { return "OpenAI" }

func (o openaiSource) Spend(ctx context.Context, w window) (spend, error) {
	q := url.Values{
		"start_time":   {strconv.FormatInt(w.from.Unix(), 10)},
		"end_time":     {strconv.FormatInt(w.end.Unix(), 10)},
		"bucket_width": {"1d"},
		"group_by":     {"line_item"},
		// Days per page. 31 is within every limit OpenAI documents for
		// daily buckets; the rest comes in later pages.
		"limit": {"31"},
	}
	var charges []charge
	for {
		var page struct {
			Data []struct {
				StartTime int64 `json:"start_time"`
				Results   []struct {
					Amount struct {
						Value    float64 `json:"value"`
						Currency string  `json:"currency"`
					} `json:"amount"`
					LineItem string `json:"line_item"`
				} `json:"results"`
			} `json:"data"`
			HasMore  bool   `json:"has_more"`
			NextPage string `json:"next_page"`
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.base+"/v1/organization/costs?"+q.Encode(), nil)
		if err != nil {
			return spend{}, err
		}
		req.Header.Set("Authorization", "Bearer "+o.key)
		if err := getJSON(req, &page); err != nil {
			return spend{}, err
		}
		for _, bucket := range page.Data {
			date := time.Unix(bucket.StartTime, 0).UTC().Format(isoDate)
			for _, r := range bucket.Results {
				if c := r.Amount.Currency; c != "" && !strings.EqualFold(c, "usd") {
					return spend{}, fmt.Errorf("billed in %s; only US dollars are supported", c)
				}
				// Line items look like "gpt-6.2-astra, input_tokens".
				item := strings.ReplaceAll(r.LineItem, "_", " ")
				if item == "" {
					item = "other charges"
				}
				charges = append(charges, charge{date, "API usage", item, r.Amount.Value})
			}
		}
		if !page.HasMore || page.NextPage == "" {
			return w.split(charges), nil
		}
		q.Set("page", page.NextPage)
	}
}
