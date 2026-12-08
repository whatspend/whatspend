package main

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
)

// Finding is one resource that costs money and could be removed or changed.
type Finding struct {
	Check      string  `json:"check"`
	Region     string  `json:"region"`
	Resource   string  `json:"resource"`
	Detail     string  `json:"detail"`
	MonthlyUSD float64 `json:"monthly_usd"`
	// UpperBound marks figures that are a ceiling, not an expected saving.
	UpperBound bool `json:"upper_bound"`
}

type ec2API interface {
	ec2.DescribeVolumesAPIClient
	ec2.DescribeInstancesAPIClient
	ec2.DescribeNatGatewaysAPIClient
	DescribeAddresses(context.Context, *ec2.DescribeAddressesInput, ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error)
}

type cwAPI interface {
	GetMetricStatistics(context.Context, *cloudwatch.GetMetricStatisticsInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error)
}

type elbAPI interface {
	elb.DescribeLoadBalancersAPIClient
	DescribeTargetGroups(context.Context, *elb.DescribeTargetGroupsInput, ...func(*elb.Options)) (*elb.DescribeTargetGroupsOutput, error)
	DescribeTargetHealth(context.Context, *elb.DescribeTargetHealthInput, ...func(*elb.Options)) (*elb.DescribeTargetHealthOutput, error)
	DescribeListeners(context.Context, *elb.DescribeListenersInput, ...func(*elb.Options)) (*elb.DescribeListenersOutput, error)
}

type logsAPI interface {
	cloudwatchlogs.DescribeLogGroupsAPIClient
}

type clients struct {
	ec2     ec2API
	cw      cwAPI
	elb     elbAPI
	logs    logsAPI
	profile string // named in error messages
}

type check struct {
	name string
	run  func(ctx context.Context, c clients, now time.Time) ([]Finding, error)
}

var checks = []check{
	{"disks and stopped servers", checkDisks},
	{"unused IP addresses", checkAddresses},
	{"NAT gateways", checkNATGateways},
	{"load balancers", checkLoadBalancers},
	{"log retention", checkLogGroups},
}

// How long something must sit unused before it is reported.
const (
	stoppedMinAge = 30 * 24 * time.Hour
	natIdleWindow = 14 * 24 * time.Hour
)

// partial is the error of a check that ran but could not look at some
// resources; what it found is still reported.
type partial struct {
	missed int
	first  error
}

func (p *partial) add(err error) {
	p.missed++
	if p.first == nil {
		p.first = err
	}
}

func (p *partial) err() error {
	if p.missed == 0 {
		return nil
	}
	return p
}

func (p *partial) Error() string {
	return fmt.Sprintf("%d resources could not be checked: %v", p.missed, p.first)
}

// scanRegion runs every check. A check that fails (usually a missing
// permission) becomes a warning so the rest of the report still appears.
// ran counts the checks that ran, in full or in part.
func scanRegion(ctx context.Context, c clients, region string, now time.Time) (findings []Finding, warnings []string, ran int) {
	for _, ch := range checks {
		fs, err := ch.run(ctx, c, now)
		var p *partial
		switch {
		case err == nil:
		case errors.As(err, &p):
			warnings = append(warnings, fmt.Sprintf("%s: %s: %d resources could not be checked: %v", region, ch.name, p.missed, explainAWS(p.first, c.profile)))
		default:
			warnings = append(warnings, fmt.Sprintf("%s: skipped %s: %v", region, ch.name, explainAWS(err, c.profile)))
			continue
		}
		ran++
		for i := range fs {
			fs[i].Region = region
		}
		findings = append(findings, fs...)
	}
	return findings, warnings, ran
}

var stoppedAt = regexp.MustCompile(`\((\d{4}-\d{2}-\d{2}) `)

func checkDisks(ctx context.Context, c clients, now time.Time) ([]Finding, error) {
	vols := map[string]ec2types.Volume{}
	vp := ec2.NewDescribeVolumesPaginator(c.ec2, &ec2.DescribeVolumesInput{})
	for vp.HasMorePages() {
		page, err := vp.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range page.Volumes {
			vols[aws.ToString(v.VolumeId)] = v
		}
	}

	var out []Finding
	var missed partial
	// Volumes already counted under a stopped server, so the gp2 check
	// below does not count the same money twice.
	counted := map[string]bool{}
	type stoppedServer struct {
		inst  ec2types.Instance
		since string
	}
	var stopped []stoppedServer
	reported := map[string]bool{}

	ip := ec2.NewDescribeInstancesPaginator(c.ec2, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-state-name"), Values: []string{"stopped"}}},
	})
	for ip.HasMorePages() {
		page, err := ip.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range page.Reservations {
			for _, inst := range r.Instances {
				if inst.State == nil || inst.State.Name != ec2types.InstanceStateNameStopped {
					continue
				}
				since, err := stoppedSince(ctx, c.cw, inst, now)
				if err != nil {
					missed.add(err)
					continue
				}
				if since == "" {
					continue
				}
				stopped = append(stopped, stoppedServer{inst, since})
				reported[aws.ToString(inst.InstanceId)] = true
			}
		}
	}

	// A disk shared by several servers (Multi-Attach) counts once, and
	// not at all while a server that is not reported here still uses it.
	onlyReported := func(v ec2types.Volume) bool {
		for _, a := range v.Attachments {
			if !reported[aws.ToString(a.InstanceId)] {
				return false
			}
		}
		return true
	}
	for _, s := range stopped {
		var cost float64
		var gb int32
		exact := true
		for _, bd := range s.inst.BlockDeviceMappings {
			if bd.Ebs == nil {
				continue
			}
			id := aws.ToString(bd.Ebs.VolumeId)
			v, ok := vols[id]
			if !ok || counted[id] || !onlyReported(v) {
				continue
			}
			usd, ceiling := volumeMonthly(v)
			cost += usd
			exact = exact && ceiling == ""
			gb += aws.ToInt32(v.Size)
			counted[id] = true
		}
		detail := fmt.Sprintf("stopped %s, still paying for %d GB of disk", s.since, gb)
		if group := autoScalingGroup(s.inst); group != "" {
			detail += fmt.Sprintf("; it belongs to Auto Scaling group %s, so change the group instead of terminating it, or it will be replaced", group)
		}
		out = append(out, Finding{
			Check:      "stopped-instance",
			Resource:   aws.ToString(s.inst.InstanceId),
			Detail:     detail,
			MonthlyUSD: cost,
			UpperBound: !exact,
		})
	}

	for id, v := range vols {
		switch {
		case v.State == ec2types.VolumeStateAvailable:
			usd, ceiling := volumeMonthly(v)
			detail := fmt.Sprintf("%d GB %s disk not attached to any server", aws.ToInt32(v.Size), v.VolumeType)
			if ceiling != "" {
				detail += "; " + ceiling + ", so the figure is a ceiling"
			}
			out = append(out, Finding{
				Check:      "unattached-volume",
				Resource:   id,
				Detail:     detail,
				MonthlyUSD: usd,
				UpperBound: ceiling != "",
			})
		case v.VolumeType == ec2types.VolumeTypeGp2 && !counted[id]:
			// Under about 6 GB, and from 171 to 249 GB, gp3 at the same
			// speed costs as much or more: nothing to save.
			if saving := gp3Saving(float64(aws.ToInt32(v.Size))); saving > 0 {
				out = append(out, Finding{
					Check:      "gp2-volume",
					Resource:   id,
					Detail:     fmt.Sprintf("%d GB disk on the older gp2 type", aws.ToInt32(v.Size)),
					MonthlyUSD: saving,
				})
			}
		}
	}
	return out, missed.err()
}

// autoScalingGroup names the Auto Scaling group a server belongs to, if
// any. The group starts a replacement for a server that is terminated.
func autoScalingGroup(inst ec2types.Instance) string {
	for _, t := range inst.Tags {
		if aws.ToString(t.Key) == "aws:autoscaling:groupName" {
			return clean(aws.ToString(t.Value))
		}
	}
	return ""
}

// stoppedSince says how long a stopped server has been stopped, as
// "since DATE" or "for over 30 days", or "" if it stopped recently.
func stoppedSince(ctx context.Context, cw cwAPI, inst ec2types.Instance, now time.Time) (string, error) {
	if m := stoppedAt.FindStringSubmatch(aws.ToString(inst.StateTransitionReason)); m != nil {
		if t, err := time.Parse(isoDate, m[1]); err == nil {
			if now.Sub(t) < stoppedMinAge {
				return "", nil
			}
			return "since " + m[1], nil
		}
	}
	// AWS does not always say when a server stopped. One started within
	// the month stopped recently; otherwise any CPU reading in the month
	// means it was running.
	if inst.LaunchTime != nil && now.Sub(*inst.LaunchTime) < stoppedMinAge {
		return "", nil
	}
	stats, err := cw.GetMetricStatistics(ctx, &cloudwatch.GetMetricStatisticsInput{
		Namespace:  aws.String("AWS/EC2"),
		MetricName: aws.String("CPUUtilization"),
		Dimensions: []cwtypes.Dimension{{Name: aws.String("InstanceId"), Value: inst.InstanceId}},
		StartTime:  aws.Time(now.Add(-stoppedMinAge)),
		EndTime:    aws.Time(now),
		Period:     aws.Int32(86400),
		Statistics: []cwtypes.Statistic{cwtypes.StatisticSampleCount},
	})
	if err != nil {
		return "", err
	}
	if len(stats.Datapoints) > 0 {
		return "", nil
	}
	return "for over 30 days", nil
}

func checkAddresses(ctx context.Context, c clients, _ time.Time) ([]Finding, error) {
	resp, err := c.ec2.DescribeAddresses(ctx, &ec2.DescribeAddressesInput{})
	if err != nil {
		return nil, err
	}
	var out []Finding
	for _, a := range resp.Addresses {
		// Only Amazon-owned public addresses pay the hourly fee. Addresses
		// brought by the customer are free, carrier and on-premises ones
		// have no public IP, and service-managed ones are released by the
		// service that holds them.
		pool := aws.ToString(a.PublicIpv4Pool)
		if a.AssociationId != nil || a.PublicIp == nil || a.ServiceManaged != "" || (pool != "" && pool != "amazon") {
			continue
		}
		out = append(out, Finding{
			Check:      "unused-address",
			Resource:   aws.ToString(a.PublicIp),
			Detail:     "reserved public IP address not attached to anything",
			MonthlyUSD: publicIPv4Hourly * hoursPerMonth,
		})
	}
	return out, nil
}

// natTraffic adds up what a NAT gateway sent in the idle window; seen
// reports whether CloudWatch had any figures. A regional gateway reports
// its traffic once for each Availability Zone it serves.
func natTraffic(ctx context.Context, cw cwAPI, gw ec2types.NatGateway, now time.Time) (sent float64, seen bool, err error) {
	id := cwtypes.Dimension{Name: aws.String("NatGatewayId"), Value: gw.NatGatewayId}
	queries := [][]cwtypes.Dimension{{id}}
	if gw.AvailabilityMode == ec2types.AvailabilityModeRegional {
		queries = nil
		zones := map[string]bool{}
		for _, a := range gw.NatGatewayAddresses {
			if z := aws.ToString(a.AvailabilityZone); z != "" && !zones[z] {
				zones[z] = true
				queries = append(queries, []cwtypes.Dimension{id, {Name: aws.String("AvailabilityZone"), Value: aws.String(z)}})
			}
		}
		if len(queries) == 0 {
			return 0, false, fmt.Errorf("%s: regional NAT gateway lists no zones", aws.ToString(gw.NatGatewayId))
		}
	}
	for _, dims := range queries {
		stats, err := cw.GetMetricStatistics(ctx, &cloudwatch.GetMetricStatisticsInput{
			Namespace:  aws.String("AWS/NATGateway"),
			MetricName: aws.String("BytesOutToDestination"),
			Dimensions: dims,
			StartTime:  aws.Time(now.Add(-natIdleWindow)),
			EndTime:    aws.Time(now),
			Period:     aws.Int32(86400),
			Statistics: []cwtypes.Statistic{cwtypes.StatisticSum},
		})
		if err != nil {
			return 0, false, err
		}
		for _, dp := range stats.Datapoints {
			sent += aws.ToFloat64(dp.Sum)
			seen = true
		}
	}
	return sent, seen, nil
}

func checkNATGateways(ctx context.Context, c clients, now time.Time) ([]Finding, error) {
	var out []Finding
	var missed partial
	p := ec2.NewDescribeNatGatewaysPaginator(c.ec2, &ec2.DescribeNatGatewaysInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, gw := range page.NatGateways {
			if gw.State != ec2types.NatGatewayStateAvailable {
				continue
			}
			if gw.CreateTime != nil && now.Sub(*gw.CreateTime) < natIdleWindow {
				continue
			}
			sent, seen, err := natTraffic(ctx, c.cw, gw, now)
			if err != nil {
				missed.add(err)
				continue
			}
			if sent > 0 {
				continue
			}
			if !seen && gw.AvailabilityMode == ec2types.AvailabilityModeRegional {
				// No figures at all may mean the zones did not match what
				// CloudWatch uses; better to say so than call it idle.
				missed.add(fmt.Errorf("%s: no traffic figures found for this regional NAT gateway", aws.ToString(gw.NatGatewayId)))
				continue
			}
			out = append(out, Finding{
				Check:      "idle-nat-gateway",
				Resource:   aws.ToString(gw.NatGatewayId),
				Detail:     "NAT gateway has sent no traffic in the last 14 days",
				MonthlyUSD: natGatewayHourly * hoursPerMonth,
			})
		}
	}
	return out, missed.err()
}

// checkLoadBalancers covers Application and Network Load Balancers.
// Gateway Load Balancers are priced per availability zone and serve
// appliances rather than servers, so they are left out.
func checkLoadBalancers(ctx context.Context, c clients, _ time.Time) ([]Finding, error) {
	var out []Finding
	var missed partial
	p := elb.NewDescribeLoadBalancersPaginator(c.elb, &elb.DescribeLoadBalancersInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, lb := range page.LoadBalancers {
			if lb.Type == elbtypes.LoadBalancerTypeEnumGateway {
				continue
			}
			detail, err := emptyLoadBalancer(ctx, c.elb, lb)
			if err != nil {
				missed.add(err)
				continue
			}
			if detail == "" {
				continue
			}
			out = append(out, Finding{
				Check:      "empty-load-balancer",
				Resource:   aws.ToString(lb.LoadBalancerName),
				Detail:     detail,
				MonthlyUSD: loadBalancerHourly * hoursPerMonth,
			})
		}
	}
	return out, missed.err()
}

// emptyLoadBalancer describes a load balancer with no servers behind it,
// or returns "" if it has some.
func emptyLoadBalancer(ctx context.Context, api elbAPI, lb elbtypes.LoadBalancer) (string, error) {
	tgs, err := api.DescribeTargetGroups(ctx, &elb.DescribeTargetGroupsInput{LoadBalancerArn: lb.LoadBalancerArn})
	if err != nil {
		return "", err
	}
	for _, tg := range tgs.TargetGroups {
		h, err := api.DescribeTargetHealth(ctx, &elb.DescribeTargetHealthInput{TargetGroupArn: tg.TargetGroupArn})
		if err != nil {
			return "", err
		}
		if len(h.TargetHealthDescriptions) > 0 {
			return "", nil
		}
	}
	if len(tgs.TargetGroups) > 0 {
		return "load balancer has no servers behind it", nil
	}
	// With no target groups a listener can only redirect or answer with
	// a fixed response, which may still be serving a domain.
	ls, err := api.DescribeListeners(ctx, &elb.DescribeListenersInput{LoadBalancerArn: lb.LoadBalancerArn})
	if err != nil {
		return "", err
	}
	if len(ls.Listeners) > 0 {
		return "no servers behind it, but it still answers with redirects or fixed responses; it may be serving a domain", nil
	}
	return "load balancer has no servers behind it and no listeners", nil
}

func checkLogGroups(ctx context.Context, c clients, _ time.Time) ([]Finding, error) {
	var out []Finding
	p := cloudwatchlogs.NewDescribeLogGroupsPaginator(c.logs, &cloudwatchlogs.DescribeLogGroupsInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, g := range page.LogGroups {
			if g.RetentionInDays != nil {
				continue
			}
			gb := float64(aws.ToInt64(g.StoredBytes)) / (1 << 30)
			out = append(out, Finding{
				Check:      "logs-kept-forever",
				Resource:   aws.ToString(g.LogGroupName),
				Detail:     fmt.Sprintf("%.0f GB of logs with no expiry date", gb),
				MonthlyUSD: gb * logStorageGBMonth,
				UpperBound: true,
			})
		}
	}
	return out, nil
}
