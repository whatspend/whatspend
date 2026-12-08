package main

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
)

type ceAPI interface {
	GetCostAndUsage(context.Context, *costexplorer.GetCostAndUsageInput, ...func(*costexplorer.Options)) (*costexplorer.GetCostAndUsageOutput, error)
}

// awsSource reads AWS spend from Cost Explorer. A bill usually takes four
// requests, which AWS charges $0.01 each; large accounts need more pages.
type awsSource struct {
	ce      ceAPI
	profile string // named in error messages
}

func (awsSource) Vendor() string { return "AWS" }

// Amortized cost spreads Reserved Instance and Savings Plans fees over the
// days they cover, as Cost Explorer's "Amortized costs" view does, so a
// monthly fee does not show up as a spike on the 1st.
const awsMetric = "AmortizedCost"

// Credits and refunds are one-off adjustments that hide what was used.
// Tax follows usage rather than explaining it, and it is settled once a
// month, so a window holding a closed month's tax against one holding an
// open month's would read as a change in spend.
var noCredits = &cetypes.Expression{Not: &cetypes.Expression{Dimensions: &cetypes.DimensionValues{
	Key:    cetypes.DimensionRecordType,
	Values: []string{"Credit", "Refund", "Tax"},
}}}

func (a awsSource) query(ctx context.Context, start, end time.Time, g cetypes.Granularity, groupBy ...string) ([]cetypes.ResultByTime, error) {
	in := &costexplorer.GetCostAndUsageInput{
		TimePeriod:  &cetypes.DateInterval{Start: aws.String(start.Format(isoDate)), End: aws.String(end.Format(isoDate))},
		Granularity: g,
		Metrics:     []string{awsMetric},
		Filter:      noCredits,
	}
	for _, dim := range groupBy {
		in.GroupBy = append(in.GroupBy, cetypes.GroupDefinition{Type: cetypes.GroupDefinitionTypeDimension, Key: aws.String(dim)})
	}
	var out []cetypes.ResultByTime
	for {
		resp, err := a.ce.GetCostAndUsage(ctx, in)
		if err != nil {
			return nil, err
		}
		out = append(out, resp.ResultsByTime...)
		if resp.NextPageToken == nil {
			return out, nil
		}
		in.NextPageToken = resp.NextPageToken
	}
}

func ceAmount(m map[string]cetypes.MetricValue) float64 {
	v, _ := strconv.ParseFloat(aws.ToString(m[awsMetric].Amount), 64)
	return v
}

func (a awsSource) Spend(ctx context.Context, w window) (spend, error) {
	s, err := a.read(ctx, w)
	return s, explainAWS(err, a.profile)
}

func (a awsSource) read(ctx context.Context, w window) (spend, error) {
	cur, err := a.costs(ctx, w.curStart, w.end)
	if err != nil {
		return spend{}, err
	}
	prev, err := a.costs(ctx, w.prevStart, w.curStart)
	if err != nil {
		return spend{}, err
	}
	daily, err := a.daily(ctx, w.from, w.end)
	if err != nil {
		return spend{}, err
	}
	scope, err := a.scope(ctx, w.curStart, w.end)
	return spend{cur: cur, prev: prev, daily: daily, scope: scope}, err
}

func (a awsSource) costs(ctx context.Context, start, end time.Time) (map[itemKey]float64, error) {
	results, err := a.query(ctx, start, end, cetypes.GranularityMonthly, "SERVICE", "USAGE_TYPE")
	if err != nil {
		return nil, err
	}
	out := map[itemKey]float64{}
	for _, r := range results {
		for _, g := range r.Groups {
			if len(g.Keys) == 2 {
				out[itemKey{friendlyService(g.Keys[0]), describeUsage(g.Keys[0], g.Keys[1])}] += ceAmount(g.Metrics)
			}
		}
	}
	return out, nil
}

func (a awsSource) daily(ctx context.Context, start, end time.Time) (map[string]map[string]float64, error) {
	results, err := a.query(ctx, start, end, cetypes.GranularityDaily, "SERVICE")
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]float64{}
	for _, r := range results {
		if r.TimePeriod == nil {
			continue
		}
		date := aws.ToString(r.TimePeriod.Start)
		for _, g := range r.Groups {
			if len(g.Keys) != 1 {
				continue
			}
			svc := friendlyService(g.Keys[0])
			if out[svc] == nil {
				out[svc] = map[string]float64{}
			}
			out[svc][date] += ceAmount(g.Metrics)
		}
	}
	return out, nil
}

// scope names the accounts behind the figures. The management account of
// an organization sees every account in it; any other account sees only
// itself.
func (a awsSource) scope(ctx context.Context, start, end time.Time) (string, error) {
	results, err := a.query(ctx, start, end, cetypes.GranularityMonthly, "LINKED_ACCOUNT")
	if err != nil {
		return "", err
	}
	accounts := map[string]bool{}
	for _, r := range results {
		for _, g := range r.Groups {
			if len(g.Keys) == 1 && ceAmount(g.Metrics) != 0 {
				accounts[g.Keys[0]] = true
			}
		}
	}
	if len(accounts) == 1 {
		for id := range accounts {
			return "account " + id, nil
		}
	}
	if len(accounts) > 1 {
		return fmt.Sprintf("%d accounts", len(accounts)), nil
	}
	return "", nil
}
