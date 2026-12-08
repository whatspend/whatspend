package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	cetypes "github.com/aws/aws-sdk-go-v2/service/costexplorer/types"
)

const (
	servers = "EC2 servers"
	extras  = "EC2 extras (disks, NAT, data transfer)"
	storage = "S3 storage"
	natUSE1 = "NAT gateway data processed, N. Virginia"
)

// billDay is the exclusive end of the fixture bill: it covers
// 2026-11-13 to 2026-12-10.
var billDay = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)

func awsKey(service, item string) usageKey { return usageKey{"AWS", service, item} }

func billFixture() Bill {
	cur := map[usageKey]float64{
		awsKey(servers, "on-demand servers (m5.large)"):          3000,
		awsKey(extras, natUSE1):                                  1500,
		awsKey(extras, "NAT gateway data processed, Frankfurt"):  100,
		awsKey(extras, "disk storage (gp3)"):                     400,
		awsKey(storage, "stored data"):                           200,
		awsKey("Some New Service", "Mystery-Usage"):              50,
		awsKey("Tiny Service", "Whatever"):                       0.001,
		awsKey("Lambda functions", "function compute time"):      15,
		awsKey("CloudWatch (logs and metrics)", "logs ingested"): 20,
	}
	prev := map[usageKey]float64{
		awsKey(servers, "on-demand servers (m5.large)"):          3000.4,
		awsKey(extras, natUSE1):                                  300,
		awsKey(extras, "NAT gateway data processed, Frankfurt"):  100,
		awsKey(extras, "disk storage (gp3)"):                     450,
		awsKey(storage, "stored data"):                           500,
		awsKey("Lambda functions", "function compute time"):      15,
		awsKey("CloudWatch (logs and metrics)", "logs ingested"): 20,
	}
	// Servers cost $100 a day in November and $200 in December. EC2
	// extras appear on 20 November at $50 a day and stay. The new
	// service is a single $50 charge on 25 November.
	sv, ex := svcKey{"AWS", servers}, svcKey{"AWS", extras}
	daily := dailySeries{sv: {}, ex: {}, svcKey{"AWS", "Some New Service"}: {"2026-11-25": 50}}
	for d := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC); d.Before(billDay); d = d.AddDate(0, 0, 1) {
		date := d.Format(isoDate)
		daily[sv][date] = 100
		if d.Month() == time.December {
			daily[sv][date] = 200
		}
		if date >= "2026-11-20" {
			daily[ex][date] = 50
		}
	}
	return buildBill(vendorSpend{vendors: []VendorLine{{Name: "AWS", Scope: "3 accounts"}}, cur: cur, prev: prev, daily: daily}, billDay)
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestBuildBill(t *testing.T) {
	b := billFixture()

	if b.From != "2026-11-13" || b.To != "2026-12-10" {
		t.Errorf("window = %s to %s", b.From, b.To)
	}
	if !near(b.Current, 5285.001) || !near(b.Previous, 4385.4) {
		t.Errorf("totals = %v / %v", b.Current, b.Previous)
	}
	if len(b.Vendors) != 1 || b.Vendors[0].Name != "AWS" || b.Vendors[0].Scope != "3 accounts" || !near(b.Vendors[0].USD, 5285.001) {
		t.Errorf("vendors = %+v", b.Vendors)
	}

	// December: 10 days of $200 servers and $50 extras, and 21 more days
	// at the recent $250. November: 30 days of $100 servers, 11 days of
	// extras and the one-off charge.
	if b.MonthDays != 10 || !near(b.MonthToDate, 2500) || b.Projected == nil || !near(*b.Projected, 7750) || !near(b.LastMonth, 3600) {
		t.Errorf("month = %d days, %v to date, %v projected, %v last month", b.MonthDays, b.MonthToDate, b.Projected, b.LastMonth)
	}
	if len(b.Daily) != days || b.Daily[0].Date != "2026-11-13" {
		t.Errorf("daily = %d days from %s", len(b.Daily), b.Daily[0].Date)
	}

	if b.Services[0].Name != servers || b.Services[1].Name != extras || !near(b.Services[1].USD, 2000) {
		t.Errorf("services out of order: %+v", b.Services[:2])
	}
	for _, s := range b.Services {
		if s.Name == "Tiny Service" {
			t.Error("sub-cent service should be hidden")
		}
	}

	var names []string
	for _, m := range b.Movers {
		names = append(names, m.Name)
	}
	// Servers moved by 40 cents and CloudWatch not at all: neither is news.
	if got := strings.Join(names, "|"); got != extras+"|"+storage+"|Some New Service" {
		t.Fatalf("movers = %s", got)
	}
	if w := []string{b.Movers[0].When, b.Movers[1].When, b.Movers[2].When}; w[0] != "since 2026-11-20" || w[1] != "" || w[2] != "mostly on 2026-11-25" {
		t.Errorf("timing = %q", w)
	}

	nat := b.Movers[0]
	if !near(nat.USD-nat.Previous, 1150) {
		t.Errorf("EC2 extras change = %v", nat.USD-nat.Previous)
	}
	// The disk saving moved the other way, so it does not explain a rise.
	if len(nat.Drivers) != 1 || nat.Drivers[0].What != natUSE1 || !near(nat.Drivers[0].Change, 1200) {
		t.Errorf("drivers = %+v", nat.Drivers)
	}
	if d := b.Movers[1].Drivers; len(d) != 1 || d[0].What != "stored data" || !near(d[0].Change, -300) {
		t.Errorf("S3 drivers = %+v", d)
	}
}

func TestFirstOfMonthHasNoProjection(t *testing.T) {
	b := buildBill(vendorSpend{daily: dailySeries{svcKey{"x", "x"}: {"2026-11-30": 100}}}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if b.Month != "2026-12" || b.MonthDays != 0 || b.Projected != nil || b.LastMonth != 100 {
		t.Errorf("got %+v", b)
	}
	if got := b.monthLine(); got != "November came to $100." {
		t.Errorf("month line = %q", got)
	}
}

// Run on the 1st, the bill ends on the 29th of the month before, so the
// month figures are about that month and say so.
func TestRunOnFirstOfMonth(t *testing.T) {
	src := dailySource{fakeSource{vendor: "AWS", cur: map[itemKey]float64{{"Support", "x"}: 10}}, 10}
	b, err := fetchBill(context.Background(), []Source{src}, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if b.To != "2026-11-29" || b.Month != "2026-11" || b.MonthDays != 29 {
		t.Errorf("to %s, month %s, %d days", b.To, b.Month, b.MonthDays)
	}
	if got := b.monthLine(); got != "November so far: $290 over 29 days. At the recent daily rate it ends near $300; October came to $310." {
		t.Errorf("month line = %q", got)
	}
}

// dailySource adds a flat daily series to a fake source.
type dailySource struct {
	fakeSource
	perDay float64
}

func (d dailySource) Spend(ctx context.Context, w window) (spend, error) {
	s, err := d.fakeSource.Spend(ctx, w)
	s.daily = map[string]map[string]float64{"Support": {}}
	for t := w.from; t.Before(w.end); t = t.AddDate(0, 0, 1) {
		s.daily["Support"][t.Format(isoDate)] = d.perDay
	}
	return s, err
}

// Lines that dropped to nothing are hidden, and must not use up the room
// for the lines that are shown.
func TestTopServicesSkipsHiddenLines(t *testing.T) {
	cur := map[usageKey]float64{awsKey("A", "x"): 500, awsKey("Refunds", "y"): -40}
	prev := map[usageKey]float64{}
	for i := range 10 {
		prev[awsKey(fmt.Sprintf("Gone %d", i), "z")] = 5
	}
	b := buildBill(vendorSpend{cur: cur, prev: prev}, billDay)
	if len(b.Services) != 2 || b.Services[1].Name != "Refunds" || b.OtherCount != 0 {
		t.Errorf("services = %+v, %d other", b.Services, b.OtherCount)
	}
}

// A charge on the 1st, such as a monthly support fee, counts once in the
// projection instead of once for every day left.
func TestProjectionCountsOneOffsOnce(t *testing.T) {
	sk := svcKey{"AWS", "Support"}
	daily := dailySeries{sk: {}}
	for d := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC); d.Before(billDay); d = d.AddDate(0, 0, 1) {
		daily[sk][d.Format(isoDate)] = 100
	}
	daily[sk]["2026-12-01"] = 3100
	b := buildBill(vendorSpend{daily: daily}, time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC))
	if b.MonthDays != 2 || !near(b.MonthToDate, 3200) || b.Projected == nil || !near(*b.Projected, 3200+29*100) {
		t.Errorf("month = %d days, %v to date, projected %v", b.MonthDays, b.MonthToDate, b.Projected)
	}
}

// A big service that wobbles by a dollar or two is not news.
func TestSmallChangeOnBigServiceIsNotNews(t *testing.T) {
	b := buildBill(vendorSpend{
		cur:  map[usageKey]float64{awsKey(servers, "x"): 50001.5, awsKey(storage, "y"): 30},
		prev: map[usageKey]float64{awsKey(servers, "x"): 50000, awsKey(storage, "y"): 10},
	}, billDay)
	if len(b.Movers) != 1 || b.Movers[0].Name != storage {
		t.Errorf("movers = %+v", b.Movers)
	}
	if !strings.Contains(b.headline(), "About the same") {
		t.Errorf("headline = %q", b.headline())
	}
}

func TestBillOutput(t *testing.T) {
	b := billFixture()
	var buf bytes.Buffer
	if err := b.write(&buf, "text"); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"Last 4 weeks (2026-11-13 to 2026-12-10): $5,285. That is $900 more than the 4 weeks before (+21%).",
		"Covers: AWS (3 accounts).",
		"December so far: $2,500 over 10 days. At the recent daily rate it ends near $7,750; November came to $3,600.",
		"lowest $100, highest $250 on 2026-12-01.",
		"EC2 extras (disks, NAT, data transfer): up $1,150 (+135%), since 2026-11-20",
		"Some New Service: up $50 (new), mostly on 2026-11-25",
		natUSE1 + ": up $1,200",
		"S3 storage: down $300 (-60%)",
		"day before yesterday",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("text output missing %q:\n%s", want, out)
		}
	}
	// One vendor needs no vendor section or prefixes.
	if strings.Contains(out, "BY VENDOR") || strings.Contains(out, "AWS /") || strings.Contains(out, "seat") {
		t.Errorf("single-vendor output mentions vendors:\n%s", out)
	}
	for _, format := range []string{"md", "json"} {
		buf.Reset()
		if err := b.write(&buf, format); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), "Some New Service") {
			t.Errorf("%s output incomplete", format)
		}
	}
}

// Every JSON field is always there, so scripts need no special cases.
func TestBillJSONShape(t *testing.T) {
	var buf bytes.Buffer
	b := buildBill(vendorSpend{vendors: []VendorLine{{Name: "AWS"}}}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	if err := b.write(&buf, "json"); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"daily", "vendors", "services", "movers", "notes", "warnings"} {
		if _, ok := got[k].([]any); !ok {
			t.Errorf("%s = %#v, want a list", k, got[k])
		}
	}
	if p, ok := got["projected_month_usd"]; !ok || p != nil {
		t.Errorf("projected_month_usd = %#v, want null", p)
	}
	if got["month"] != "2026-12" {
		t.Errorf("month = %#v", got["month"])
	}

	buf.Reset()
	if err := billFixture().write(&buf, "json"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"drivers": [`) || !strings.Contains(buf.String(), `"when": ""`) {
		t.Errorf("mover fields missing:\n%s", buf.String())
	}
}

// Names come from vendors, so they must not be able to break the output.
func TestHostileNames(t *testing.T) {
	src := fakeSource{vendor: "AWS", cur: map[itemKey]float64{
		{"Evil | Service\n# injected", "item\x1b[31m"}:                               100,
		{"Refunds", "returned"}:                                                      -40,
		{"![](https://example.invalid/p.png)", "[log in](https://example.invalid/)"}: 50,
	}}
	b, err := fetchBill(context.Background(), []Source{src}, billDay)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := b.write(&buf, "text"); err != nil {
		t.Fatal(err)
	}
	text := buf.String()
	if strings.ContainsAny(text, "\x1b") || strings.Contains(text, "\n# injected") {
		t.Errorf("control characters reached the text output:\n%q", text)
	}
	if !strings.Contains(text, "-$40") || strings.Contains(text, "$-") {
		t.Errorf("refund not shown as -$40:\n%s", text)
	}
	buf.Reset()
	if err := b.write(&buf, "md"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `Evil \| Service`) {
		t.Errorf("pipe not escaped in markdown:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), `\!\[\](https://example.invalid/p.png)`) || !strings.Contains(buf.String(), `\[log in\](https://example.invalid/)`) {
		t.Errorf("image or link syntax not escaped in markdown:\n%s", buf.String())
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestWriteErrorsAreReported(t *testing.T) {
	r := buildReport(nil, nil, 1)
	for _, format := range []string{"text", "md", "json"} {
		if err := billFixture().write(failingWriter{}, format); err == nil {
			t.Errorf("bill %s: write error ignored", format)
		}
		if err := r.write(failingWriter{}, format); err == nil {
			t.Errorf("waste %s: write error ignored", format)
		}
	}
}

func TestDescribeUsage(t *testing.T) {
	const (
		ec2 = "Amazon Elastic Compute Cloud - Compute"
		cf  = "Amazon CloudFront"
		rds = "Amazon Relational Database Service"
	)
	for _, c := range []struct{ service, in, want string }{
		{"EC2 - Other", "USE1-NatGateway-Bytes", natUSE1},
		{"EC2 - Other", "NatGateway-Hours", "NAT gateway running hours"},
		{ec2, "BoxUsage:m5.large", "on-demand servers (m5.large)"},
		{ec2, "EUC1-BoxUsage:t3.micro", "on-demand servers (t3.micro), Frankfurt"},
		{ec2, "APN3-BoxUsage:m5.large", "on-demand servers (m5.large), Osaka"},
		{ec2, "BoxUsage", "on-demand servers"},
		// A region AWS adds later keeps its code rather than merging with
		// us-east-1.
		{ec2, "APX1-BoxUsage:m5.large", "on-demand servers (m5.large), APX1"},
		{"EC2 - Other", "EBS:VolumeUsage.gp3", "disk storage (gp3)"},
		{"EC2 - Other", "APS1-EBS:SnapshotUsage", "disk snapshots, Singapore"},
		{"EC2 - Other", "EU-DataTransfer-Out-Bytes", "data sent out to the internet, Ireland"},
		{"EC2 - Other", "USE1-USW2-AWS-Out-Bytes", "data sent to another region, N. Virginia"},
		{rds, "InstanceUsage:db.t3.medium", "database servers (db.t3.medium)"},
		{rds, "Multi-AZUsage:db.r6g.large", "multi-AZ database servers (db.r6g.large)"},
		{rds, "RDS:GP3-Storage", "database storage"},
		{rds, "RDS:GP3-PIOPS", "provisioned database IOPS"},
		{rds, "USE2-RDS:GP3-Throughput", "provisioned database throughput, Ohio"},
		{rds, "RDS:ProxyUsage", "RDS:ProxyUsage"},
		// CloudFront prefixes are edge areas, and its request tiers are
		// not S3's.
		{cf, "EU-DataTransfer-Out-Bytes", "data sent to viewers, Europe and Israel"},
		{cf, "US-Requests-Tier1", "HTTP requests, United States"},
		{cf, "EU-Requests-Tier2-HTTPS", "HTTPS requests, Europe and Israel"},
		{"Amazon Simple Storage Service", "Requests-Tier1", "write and list requests"},
		{"Amazon Elastic Load Balancing", "USE2-DataProcessing-Bytes", "load balancer data processed, Ohio"},
		{"AmazonCloudWatch", "DataProcessing-Bytes", "logs ingested"},
		{"AWS Lambda", "USE1-VpcPeering-In-Bytes", "data received over VPC peering, N. Virginia"},
		{"Tax", "NoUsageType", "no further detail from AWS"},
		{"AWS Support (Business)", "Dollar", "support fee"},
		{"Some Marketplace Product", "MP:Overage-Units", "Marketplace usage: Overage"},
		{"Tax", "USE1-MP:USE1_output_tokens-Units", "Marketplace usage: output tokens, N. Virginia"},
		{"Some Service", "Dollar", "Dollar"},
		{"Some Service", "Something-Nobody-Has-Mapped", "Something-Nobody-Has-Mapped"},
		{"Some Service", "XYZ9-Something-Else", "XYZ9-Something-Else"},
	} {
		if got := describeUsage(c.service, c.in); got != c.want {
			t.Errorf("describeUsage(%q, %q) = %q, want %q", c.service, c.in, got, c.want)
		}
	}
}

// fakeCE serves grouped results in two pages and the daily and account
// queries in one, using AWS's own billing names. The previous period
// costs more than the current one, so swapping them would show.
type fakeCE struct {
	calls []*costexplorer.GetCostAndUsageInput
}

func money(v float64) map[string]cetypes.MetricValue {
	return map[string]cetypes.MetricValue{"AmortizedCost": {Amount: aws.String(fmt.Sprint(v))}}
}

func (f *fakeCE) GetCostAndUsage(_ context.Context, in *costexplorer.GetCostAndUsageInput, _ ...func(*costexplorer.Options)) (*costexplorer.GetCostAndUsageOutput, error) {
	const s3 = "Amazon Simple Storage Service"
	cp := *in
	f.calls = append(f.calls, &cp)
	switch aws.ToString(in.GroupBy[0].Key) {
	case "LINKED_ACCOUNT":
		g := func(id string, v float64) cetypes.Group { return cetypes.Group{Keys: []string{id}, Metrics: money(v)} }
		return &costexplorer.GetCostAndUsageOutput{ResultsByTime: []cetypes.ResultByTime{{Groups: []cetypes.Group{g("111111111111", 10), g("222222222222", 5), g("333333333333", 0)}}}}, nil
	case "SERVICE":
		if len(in.GroupBy) == 1 {
			day := func(date string, v float64) cetypes.ResultByTime {
				return cetypes.ResultByTime{
					TimePeriod: &cetypes.DateInterval{Start: aws.String(date)},
					Groups:     []cetypes.Group{{Keys: []string{s3}, Metrics: money(v)}},
				}
			}
			return &costexplorer.GetCostAndUsageOutput{ResultsByTime: []cetypes.ResultByTime{day("2026-12-08", 7), day("2026-12-09", 9)}}, nil
		}
	}
	v := 10.0
	if aws.ToString(in.TimePeriod.Start) != "2026-11-12" {
		v = 20
	}
	group := cetypes.ResultByTime{Groups: []cetypes.Group{{Keys: []string{s3, "TimedStorage-ByteHrs"}, Metrics: money(v)}}}
	if in.NextPageToken == nil {
		return &costexplorer.GetCostAndUsageOutput{ResultsByTime: []cetypes.ResultByTime{group}, NextPageToken: aws.String("more")}, nil
	}
	return &costexplorer.GetCostAndUsageOutput{ResultsByTime: []cetypes.ResultByTime{group}}, nil
}

func TestAWSSource(t *testing.T) {
	ce := &fakeCE{}
	// Run during 11 December: the bill ends with 9 December.
	b, err := fetchBill(context.Background(), []Source{awsSource{ce: ce}}, billDay.Add(13*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// Both pages of each grouped query are summed.
	if !near(b.Current, 20) || !near(b.Previous, 40) || !near(b.MonthToDate, 16) {
		t.Errorf("got current %v, previous %v, month to date %v", b.Current, b.Previous, b.MonthToDate)
	}
	if b.To != "2026-12-09" {
		t.Errorf("bill ends %s", b.To)
	}
	// AWS billing names arrive translated, and accounts with spend counted.
	if s := b.Services[0]; s.Vendor != "AWS" || s.Name != storage {
		t.Errorf("service = %+v", s)
	}
	if v := b.Vendors[0]; v.Scope != "2 accounts" {
		t.Errorf("scope = %q", v.Scope)
	}
	if len(ce.calls) != 6 {
		t.Fatalf("made %d requests, want 6 (two paged grouped queries, daily and accounts)", len(ce.calls))
	}
	first := ce.calls[0]
	if s, e := aws.ToString(first.TimePeriod.Start), aws.ToString(first.TimePeriod.End); s != "2026-11-12" || e != "2026-12-10" {
		t.Errorf("current window = %s to %s", s, e)
	}
	if s := aws.ToString(ce.calls[2].TimePeriod.Start); s != "2026-10-15" {
		t.Errorf("previous window starts %s", s)
	}
	if s := aws.ToString(ce.calls[4].TimePeriod.Start); s != "2026-10-15" {
		t.Errorf("daily series starts %s", s)
	}
	for _, c := range ce.calls {
		if c.Filter == nil || c.Filter.Not == nil || c.Filter.Not.Dimensions.Key != cetypes.DimensionRecordType {
			t.Error("request does not exclude credits and refunds")
		}
		if len(c.Metrics) != 1 || c.Metrics[0] != "AmortizedCost" {
			t.Errorf("metrics = %v", c.Metrics)
		}
	}
}

type fakeSource struct {
	vendor    string
	cur, prev map[itemKey]float64
	notes     []string
	err       error
}

func (f fakeSource) Vendor() string { return f.vendor }
func (f fakeSource) Spend(context.Context, window) (spend, error) {
	return spend{cur: f.cur, prev: f.prev, notes: f.notes}, f.err
}

func TestSeveralVendors(t *testing.T) {
	opus := itemKey{"Claude API", "claude-opus-5-5 output tokens"}
	haiku := itemKey{"Claude API", "claude-haiku-5-5 input tokens"}
	sources := []Source{
		fakeSource{vendor: "AWS",
			cur:  map[itemKey]float64{{servers, "on-demand servers"}: 1000},
			prev: map[itemKey]float64{{servers, "on-demand servers"}: 1000}},
		fakeSource{vendor: "Anthropic",
			cur:   map[itemKey]float64{opus: 600, haiku: 50},
			prev:  map[itemKey]float64{opus: 100, haiku: 50},
			notes: []string{"figures are complete only up to 2026-12-09 14:00 UTC"}},
		// Read, but nothing was spent: still covered.
		fakeSource{vendor: "OpenAI"},
		fakeSource{vendor: "Cursor", err: errors.New("401 unauthorized")},
	}
	b, err := fetchBill(context.Background(), sources, billDay)
	if err != nil {
		t.Fatal(err)
	}
	if !near(b.Current, 1650) || !near(b.Previous, 1150) {
		t.Errorf("totals = %v / %v", b.Current, b.Previous)
	}
	if len(b.Vendors) != 3 || b.Vendors[0].Name != "AWS" || b.Vendors[1].Name != "Anthropic" || !near(b.Vendors[1].USD, 650) || b.Vendors[2].Name != "OpenAI" {
		t.Errorf("vendors = %+v", b.Vendors)
	}

	var buf bytes.Buffer
	b.write(&buf, "text")
	out := buf.String()
	for _, want := range []string{
		"Covers: AWS, Anthropic, OpenAI.",
		"BY VENDOR",
		"AWS / EC2 servers",
		"seat and subscription fees are not in these totals",
		"Anthropic / Claude API: up $500 (+333%)",
		"claude-opus-5-5 output tokens: up $500",
		"Anthropic: figures are complete only up to 2026-12-09 14:00 UTC",
		// A vendor that cannot be read is named, never silently dropped.
		"warning: Cursor: left out: 401 unauthorized",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}

	if _, err := fetchBill(context.Background(), sources[3:], billDay); err == nil || !strings.Contains(err.Error(), "Cursor") {
		t.Errorf("all vendors failing should be an error, got %v", err)
	}
	if _, err := fetchBill(context.Background(), nil, billDay); err == nil {
		t.Error("no vendors should be an error")
	}
}

func TestTiming(t *testing.T) {
	start := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	// series builds cost for the period before start and the period
	// itself; day 0 is start.
	series := func(f func(day int) float64) map[string]float64 {
		out := map[string]float64{}
		for i := -days; i < days; i++ {
			out[start.AddDate(0, 0, i).Format(isoDate)] = f(i)
		}
		return out
	}
	// start is a Friday, so day d falls on a weekend when d mod 7 is 1 or 2.
	weekend := func(d int) bool { r := ((d % 7) + 7) % 7; return r == 1 || r == 2 }
	weekly := func(d int) float64 {
		if weekend(d) {
			return 50
		}
		return 120
	}
	for name, c := range map[string]struct {
		cost   func(day int) float64
		change float64
		want   string
	}{
		"drop that stays": {func(d int) float64 {
			if d >= 12 {
				return 20
			}
			return 100
		}, -1280, "since 2026-11-25"},
		// A rise three days old, after a raised day the week before, has
		// no clear start; its newest day is not a one-day event either.
		"recent rise after a raised day": {func(d int) float64 {
			switch {
			case d < 0 && d%2 == 0:
				return 95
			case d < 0:
				return 105
			case d == 20:
				return 106
			case d >= 25:
				return []float64{122, 126, 132}[d-25]
			}
			return 99
		}, 62, ""},
		"shift on the first day": {func(d int) float64 {
			if d >= 0 {
				return 200
			}
			return 100
		}, 2800, "since 2026-11-13"},
		"shifted before the period": {func(d int) float64 {
			if d >= -5 {
				return 200
			}
			return 100
		}, 2300, ""},
		"gradual rise": {func(d int) float64 { return 100 + float64(d) }, 784, ""},
		"one-day spike": {func(d int) float64 {
			if d == 4 {
				return 1100
			}
			return 100
		}, 1000, "mostly on 2026-11-17"},
		// The newest day is still being billed and looks low.
		"shift with a half-billed last day": {func(d int) float64 {
			switch {
			case d == days-1:
				return 120
			case d >= 20:
				return 200
			}
			return 100
		}, 720, "since 2026-12-03"},
		// A new cost two days old is not a one-day event.
		"new cost two days old": {func(d int) float64 {
			if d >= days-2 {
				return 600
			}
			return 100
		}, 1000, ""},
		// A steady weekday and weekend pattern has no date.
		"weekly pattern": {weekly, -2, ""},
		// Day-to-day noise around a flat level has no date either.
		"noise":   {func(d int) float64 { return 1000 + 15*float64(((d*7919)%5+5)%5-2) }, 3, ""},
		"no data": {func(int) float64 { return 0 }, -300, ""},
		// A cost that runs on weekdays only, from Wednesday 2 December.
		// The quiet weekend ends the run on Monday 7 December, which would
		// be a wrong date: no date is given instead.
		"weekday-only cost": {func(d int) float64 {
			if d >= 19 && !weekend(d) {
				return 100
			}
			return 0
		}, 700, ""},
		"weekly pattern with a step": {func(d int) float64 {
			if d >= 19 {
				return weekly(d) + 60
			}
			return weekly(d)
		}, 540, ""},
		"busy weekdays, empty weekends, with a step": {func(d int) float64 {
			v := 200.0
			if weekend(d) {
				v = 0
			}
			if d >= 19 {
				v += 60
			}
			return v
		}, 540, ""},
		// Begun on the Tuesday before the period: no date in the period.
		"weekday cost begun before the period": {func(d int) float64 {
			if d >= -3 && !weekend(d) {
				return 100
			}
			return 0
		}, 1700, ""},
	} {
		if got := timing(series(c.cost), start, c.change); got != c.want {
			t.Errorf("%s: timing = %q, want %q", name, got, c.want)
		}
	}

	// A period that opens on a Monday, for a weekday cost begun on the
	// Wednesday before: the weekend between must not hide the earlier
	// days and date the cost to the Monday.
	monday := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	perDay := map[string]float64{}
	for i := -days; i < days; i++ {
		d := monday.AddDate(0, 0, i)
		if !d.Before(time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)) && d.Weekday() != time.Saturday && d.Weekday() != time.Sunday {
			perDay[d.Format(isoDate)] = 100
		}
	}
	if got := timing(perDay, monday, 2000); got != "" {
		t.Errorf("cost begun before a Monday period: timing = %q, want none", got)
	}

	// A steady climb with ordinary day-to-day noise has no start date.
	for seed := range uint64(40) {
		r := rand.New(rand.NewPCG(seed, 1))
		climb := series(func(d int) float64 { return 100 * (1 + 0.01*float64(d+days)) * (1 + 0.1*r.NormFloat64()) })
		var change float64
		for i := -days; i < days; i++ {
			v := climb[start.AddDate(0, 0, i).Format(isoDate)]
			if i < 0 {
				v = -v
			}
			change += v
		}
		if got := timing(climb, start, change); got != "" {
			t.Errorf("noisy climb, seed %d: timing = %q, want none", seed, got)
		}
	}
}
