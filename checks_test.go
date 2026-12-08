package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	logstypes "github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
	elbtypes "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2/types"
)

// half splits a list into two pages, so every paginated call is followed
// to its second page.
func half[T any](all []T, token *string) ([]T, *string) {
	mid := (len(all) + 1) / 2
	if token == nil && len(all) > 1 {
		return all[:mid], aws.String("2")
	}
	if token == nil {
		return all, nil
	}
	return all[mid:], nil
}

type fakeEC2 struct {
	vols    []ec2types.Volume
	insts   []ec2types.Instance
	nats    []ec2types.NatGateway
	addrs   []ec2types.Address
	addrErr error
}

func (f fakeEC2) DescribeVolumes(_ context.Context, in *ec2.DescribeVolumesInput, _ ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	page, next := half(f.vols, in.NextToken)
	return &ec2.DescribeVolumesOutput{Volumes: page, NextToken: next}, nil
}
func (f fakeEC2) DescribeInstances(_ context.Context, in *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	page, next := half(f.insts, in.NextToken)
	return &ec2.DescribeInstancesOutput{Reservations: []ec2types.Reservation{{Instances: page}}, NextToken: next}, nil
}
func (f fakeEC2) DescribeNatGateways(_ context.Context, in *ec2.DescribeNatGatewaysInput, _ ...func(*ec2.Options)) (*ec2.DescribeNatGatewaysOutput, error) {
	page, next := half(f.nats, in.NextToken)
	return &ec2.DescribeNatGatewaysOutput{NatGateways: page, NextToken: next}, nil
}
func (f fakeEC2) DescribeAddresses(context.Context, *ec2.DescribeAddressesInput, ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
	return &ec2.DescribeAddressesOutput{Addresses: f.addrs}, f.addrErr
}

// fakeCW answers only the two queries the checks should make: NAT
// gateway traffic over 14 days, and server CPU readings over 30. Any
// other query is an error, so a typo in a query fails the tests instead
// of reading as "no traffic".
type fakeCW struct {
	natBytes map[string]float64
	cpuSeen  map[string]bool
	fail     map[string]bool
}

func (f fakeCW) GetMetricStatistics(_ context.Context, in *cloudwatch.GetMetricStatisticsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	id := aws.ToString(in.Dimensions[0].Value)
	if f.fail[id] {
		return nil, errors.New("Throttling")
	}
	// A regional NAT gateway is asked about once per zone.
	key := id
	switch {
	case len(in.Dimensions) == 2 && aws.ToString(in.Dimensions[1].Name) == "AvailabilityZone":
		key += "/" + aws.ToString(in.Dimensions[1].Value)
	case len(in.Dimensions) != 1:
		return nil, errors.New("unexpected CloudWatch dimensions")
	}
	span := in.EndTime.Sub(*in.StartTime)
	out := &cloudwatch.GetMetricStatisticsOutput{}
	switch {
	case aws.ToString(in.Namespace) == "AWS/NATGateway" && aws.ToString(in.MetricName) == "BytesOutToDestination" &&
		aws.ToString(in.Dimensions[0].Name) == "NatGatewayId" && span == natIdleWindow && aws.ToInt32(in.Period) == 86400 &&
		in.Statistics[0] == cwtypes.StatisticSum:
		if v, ok := f.natBytes[key]; ok {
			out.Datapoints = []cwtypes.Datapoint{{Sum: aws.Float64(v)}}
		}
	case aws.ToString(in.Namespace) == "AWS/EC2" && aws.ToString(in.MetricName) == "CPUUtilization" &&
		aws.ToString(in.Dimensions[0].Name) == "InstanceId" && span == stoppedMinAge:
		if f.cpuSeen[id] {
			out.Datapoints = []cwtypes.Datapoint{{SampleCount: aws.Float64(12)}}
		}
	default:
		return nil, errors.New("unexpected CloudWatch query")
	}
	return out, nil
}

// fakeLB is one load balancer: its target groups (each with a number
// of registered targets) and how many listeners it has.
type fakeLB struct {
	targets   []int
	listeners int
}

type fakeELB map[string]fakeLB

func (f fakeELB) DescribeLoadBalancers(_ context.Context, in *elb.DescribeLoadBalancersInput, _ ...func(*elb.Options)) (*elb.DescribeLoadBalancersOutput, error) {
	var all []elbtypes.LoadBalancer
	for _, name := range sortedKeys(f) {
		all = append(all, elbtypes.LoadBalancer{
			LoadBalancerName: aws.String(name), LoadBalancerArn: aws.String(name),
			Type: elbtypes.LoadBalancerTypeEnumApplication,
		})
	}
	all = append(all, elbtypes.LoadBalancer{LoadBalancerName: aws.String("gwlb"), LoadBalancerArn: aws.String("gwlb"), Type: elbtypes.LoadBalancerTypeEnumGateway})
	page, next := half(all, in.Marker)
	return &elb.DescribeLoadBalancersOutput{LoadBalancers: page, NextMarker: next}, nil
}
func (f fakeELB) DescribeTargetGroups(_ context.Context, in *elb.DescribeTargetGroupsInput, _ ...func(*elb.Options)) (*elb.DescribeTargetGroupsOutput, error) {
	lb := aws.ToString(in.LoadBalancerArn)
	out := &elb.DescribeTargetGroupsOutput{}
	for i := range f[lb].targets {
		out.TargetGroups = append(out.TargetGroups, elbtypes.TargetGroup{TargetGroupArn: aws.String(lb + "/" + string(rune('a'+i)))})
	}
	return out, nil
}
func (f fakeELB) DescribeTargetHealth(_ context.Context, in *elb.DescribeTargetHealthInput, _ ...func(*elb.Options)) (*elb.DescribeTargetHealthOutput, error) {
	arn := aws.ToString(in.TargetGroupArn)
	lb, i := arn[:len(arn)-2], int(arn[len(arn)-1]-'a')
	return &elb.DescribeTargetHealthOutput{TargetHealthDescriptions: make([]elbtypes.TargetHealthDescription, f[lb].targets[i])}, nil
}
func (f fakeELB) DescribeListeners(_ context.Context, in *elb.DescribeListenersInput, _ ...func(*elb.Options)) (*elb.DescribeListenersOutput, error) {
	return &elb.DescribeListenersOutput{Listeners: make([]elbtypes.Listener, f[aws.ToString(in.LoadBalancerArn)].listeners)}, nil
}

type fakeLogs []logstypes.LogGroup

func (f fakeLogs) DescribeLogGroups(_ context.Context, in *cloudwatchlogs.DescribeLogGroupsInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogGroupsOutput, error) {
	page, next := half([]logstypes.LogGroup(f), in.NextToken)
	return &cloudwatchlogs.DescribeLogGroupsOutput{LogGroups: page, NextToken: next}, nil
}

var now = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func vol(id string, gb int32, typ ec2types.VolumeType, state ec2types.VolumeState) ec2types.Volume {
	return ec2types.Volume{VolumeId: aws.String(id), Size: aws.Int32(gb), VolumeType: typ, State: state}
}

func stopped(id, reason string, launched time.Time, volIDs ...string) ec2types.Instance {
	inst := ec2types.Instance{
		InstanceId:            aws.String(id),
		State:                 &ec2types.InstanceState{Name: ec2types.InstanceStateNameStopped},
		StateTransitionReason: aws.String(reason),
		LaunchTime:            &launched,
	}
	for _, v := range volIDs {
		inst.BlockDeviceMappings = append(inst.BlockDeviceMappings, ec2types.InstanceBlockDeviceMapping{
			Ebs: &ec2types.EbsInstanceBlockDevice{VolumeId: aws.String(v)},
		})
	}
	return inst
}

func fixture() clients {
	old := now.Add(-60 * 24 * time.Hour)
	recent := now.Add(-2 * 24 * time.Hour)
	fast := vol("vol-fast", 100, ec2types.VolumeTypeGp3, ec2types.VolumeStateAvailable)
	fast.Iops, fast.Throughput = aws.Int32(4000), aws.Int32(200)
	io2 := vol("vol-io2", 1000, ec2types.VolumeTypeIo2, ec2types.VolumeStateAvailable)
	io2.Iops = aws.Int32(40000)
	adaptive := vol("vol-adaptive", 100, ec2types.VolumeTypeGp3a, ec2types.VolumeStateAvailable)
	adaptive.Iops, adaptive.Throughput = aws.Int32(3000), aws.Int32(125)
	mystery := vol("vol-mystery", 100, ec2types.VolumeType("io9"), ec2types.VolumeStateAvailable)
	mystery.Iops = aws.Int32(1000)
	return clients{
		ec2: fakeEC2{
			vols: []ec2types.Volume{
				vol("vol-loose", 100, ec2types.VolumeTypeGp3, ec2types.VolumeStateAvailable),
				vol("vol-gp2", 500, ec2types.VolumeTypeGp2, ec2types.VolumeStateInUse),
				vol("vol-gp3", 500, ec2types.VolumeTypeGp3, ec2types.VolumeStateInUse),
				vol("vol-stopped", 200, ec2types.VolumeTypeGp2, ec2types.VolumeStateInUse),
				vol("vol-recent", 50, ec2types.VolumeTypeGp3, ec2types.VolumeStateInUse),
				vol("vol-loose-gp2", 100, ec2types.VolumeTypeGp2, ec2types.VolumeStateAvailable),
				fast, io2, adaptive, mystery,
			},
			insts: []ec2types.Instance{
				stopped("i-old", "User initiated (2026-06-01 10:00:00 GMT)", old, "vol-stopped"),
				stopped("i-recent", "User initiated (2026-11-25 10:00:00 GMT)", old, "vol-recent"),
				// No stop date: judged by launch time and CPU readings.
				stopped("i-quiet", "", old),
				stopped("i-busy", "", old),
				stopped("i-young", "", recent),
			},
			nats: []ec2types.NatGateway{
				{NatGatewayId: aws.String("nat-idle"), State: ec2types.NatGatewayStateAvailable, CreateTime: &old},
				{NatGatewayId: aws.String("nat-busy"), State: ec2types.NatGatewayStateAvailable, CreateTime: &old},
				{NatGatewayId: aws.String("nat-new"), State: ec2types.NatGatewayStateAvailable, CreateTime: &recent},
				{NatGatewayId: aws.String("nat-gone"), State: ec2types.NatGatewayStateDeleted, CreateTime: &old},
			},
			addrs: []ec2types.Address{
				{PublicIp: aws.String("203.0.113.1")},
				{PublicIp: aws.String("203.0.113.2"), AssociationId: aws.String("eipassoc-1")},
				// Brought by the customer, held by a service, or not public:
				// none pays the hourly fee or can be released by hand.
				{PublicIp: aws.String("198.51.100.1"), PublicIpv4Pool: aws.String("ipv4pool-ec2-0123")},
				{PublicIp: aws.String("203.0.113.3"), ServiceManaged: ec2types.ServiceManagedAlb},
				{CarrierIp: aws.String("192.0.2.1")},
			},
		},
		cw: fakeCW{
			natBytes: map[string]float64{"nat-busy": 1e9, "nat-idle": 0},
			cpuSeen:  map[string]bool{"i-busy": true},
		},
		elb: fakeELB{
			"lb-empty":    {targets: []int{0}, listeners: 1},
			"lb-used":     {targets: []int{0, 3}, listeners: 1},
			"lb-redirect": {listeners: 2},
			"lb-bare":     {},
		},
		logs: fakeLogs{
			{LogGroupName: aws.String("/app/forever"), StoredBytes: aws.Int64(100 << 30)},
			{LogGroupName: aws.String("/app/expiring"), StoredBytes: aws.Int64(100 << 30), RetentionInDays: aws.Int32(30)},
			{LogGroupName: aws.String("/app/tiny"), StoredBytes: aws.Int64(1 << 20)},
		},
	}
}

func TestScanRegion(t *testing.T) {
	findings, warnings, ran := scanRegion(context.Background(), fixture(), "us-east-1", now)
	if len(warnings) != 0 || ran != len(checks) {
		t.Fatalf("ran %d checks, warnings: %v", ran, warnings)
	}

	got := map[string]Finding{}
	for _, f := range findings {
		if f.Region != "us-east-1" {
			t.Errorf("%s: region = %q", f.Resource, f.Region)
		}
		got[f.Check+" "+f.Resource] = f
	}
	lb := loadBalancerHourly * hoursPerMonth
	want := map[string]float64{
		"unattached-volume vol-loose":     8,                                // 100 GB gp3
		"unattached-volume vol-loose-gp2": 10,                               // 100 GB gp2, not also a gp2 finding
		"unattached-volume vol-fast":      8 + 1000*0.005 + 75*0.04,         // extra IOPS and throughput
		"unattached-volume vol-io2":       125 + 32000*0.065 + 8000*0.046,   // tiered IOPS
		"unattached-volume vol-adaptive":  100*0.08 + 3000*0.005 + 125*0.04, // gp3a includes no IOPS or throughput
		"unattached-volume vol-mystery":   100*0.125 + 1000*0.065,           // no price known: the dearest rates
		"gp2-volume vol-gp2":              50 - 40 - 125*0.04,               // gp3 plus throughput to match
		"stopped-instance i-old":          20,                               // 200 GB gp2, not also counted as gp2
		"stopped-instance i-quiet":        0,                                // no CPU readings in a month
		"idle-nat-gateway nat-idle":       32.85,                            // 730 h
		"unused-address 203.0.113.1":      3.65,
		"empty-load-balancer lb-empty":    lb,
		"empty-load-balancer lb-redirect": lb,
		"empty-load-balancer lb-bare":     lb,
		"logs-kept-forever /app/forever":  3,
		"logs-kept-forever /app/tiny":     0.03 / 1024,
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Errorf("missing finding %q", k)
		} else if math.Abs(g.MonthlyUSD-w) > 1e-6 {
			t.Errorf("%q = %v, want %v", k, g.MonthlyUSD, w)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected finding %q", k)
		}
	}
	if f := got["unattached-volume vol-adaptive"]; !f.UpperBound || !strings.Contains(f.Detail, "data stored") {
		t.Errorf("gp3a disk = %+v", f)
	}
	if f := got["unattached-volume vol-mystery"]; !f.UpperBound || !strings.Contains(f.Detail, "no price") {
		t.Errorf("unpriced disk = %+v", f)
	}
	if f := got["stopped-instance i-quiet"]; f.Detail != "stopped for over 30 days, still paying for 0 GB of disk" {
		t.Errorf("undated stop = %q", f.Detail)
	}
	if f := got["empty-load-balancer lb-redirect"]; !strings.Contains(f.Detail, "redirects") {
		t.Errorf("redirecting load balancer = %q", f.Detail)
	}
}

func TestFailedCheckBecomesWarning(t *testing.T) {
	c := fixture()
	e := c.ec2.(fakeEC2)
	e.addrErr = errors.New("AccessDenied")
	c.ec2 = e

	findings, warnings, ran := scanRegion(context.Background(), c, "eu-west-1", now)
	if len(warnings) != 1 || !strings.Contains(warnings[0], "skipped unused IP addresses: AccessDenied") || ran != len(checks)-1 {
		t.Fatalf("ran %d, warnings = %v", ran, warnings)
	}
	for _, f := range findings {
		if f.Check == "unused-address" {
			t.Errorf("address finding reported despite error")
		}
	}
	if len(findings) == 0 {
		t.Error("other checks should still report")
	}
}

// One resource that cannot be read does not throw away the rest.
func TestPartlyFailedCheck(t *testing.T) {
	c := fixture()
	cw := c.cw.(fakeCW)
	cw.fail = map[string]bool{"nat-busy": true}
	c.cw = cw

	findings, warnings, ran := scanRegion(context.Background(), c, "us-east-1", now)
	if ran != len(checks) || len(warnings) != 1 || !strings.Contains(warnings[0], "NAT gateways: 1 resources could not be checked: Throttling") {
		t.Fatalf("ran %d, warnings = %v", ran, warnings)
	}
	found := false
	for _, f := range findings {
		found = found || f.Resource == "nat-idle"
	}
	if !found {
		t.Error("the readable NAT gateway was dropped")
	}
}

// broken fails every call, as with credentials that have no permissions.
type broken struct{}

var errDenied = errors.New("AccessDenied")

func (broken) DescribeVolumes(context.Context, *ec2.DescribeVolumesInput, ...func(*ec2.Options)) (*ec2.DescribeVolumesOutput, error) {
	return nil, errDenied
}
func (broken) DescribeInstances(context.Context, *ec2.DescribeInstancesInput, ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	return nil, errDenied
}
func (broken) DescribeNatGateways(context.Context, *ec2.DescribeNatGatewaysInput, ...func(*ec2.Options)) (*ec2.DescribeNatGatewaysOutput, error) {
	return nil, errDenied
}
func (broken) DescribeAddresses(context.Context, *ec2.DescribeAddressesInput, ...func(*ec2.Options)) (*ec2.DescribeAddressesOutput, error) {
	return nil, errDenied
}
func (broken) DescribeLoadBalancers(context.Context, *elb.DescribeLoadBalancersInput, ...func(*elb.Options)) (*elb.DescribeLoadBalancersOutput, error) {
	return nil, errDenied
}
func (broken) DescribeTargetGroups(context.Context, *elb.DescribeTargetGroupsInput, ...func(*elb.Options)) (*elb.DescribeTargetGroupsOutput, error) {
	return nil, errDenied
}
func (broken) DescribeTargetHealth(context.Context, *elb.DescribeTargetHealthInput, ...func(*elb.Options)) (*elb.DescribeTargetHealthOutput, error) {
	return nil, errDenied
}
func (broken) DescribeListeners(context.Context, *elb.DescribeListenersInput, ...func(*elb.Options)) (*elb.DescribeListenersOutput, error) {
	return nil, errDenied
}
func (broken) DescribeLogGroups(context.Context, *cloudwatchlogs.DescribeLogGroupsInput, ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.DescribeLogGroupsOutput, error) {
	return nil, errDenied
}

func TestNothingCouldRun(t *testing.T) {
	findings, warnings, ran := scanRegion(context.Background(), clients{ec2: broken{}, cw: fakeCW{}, elb: broken{}, logs: broken{}}, "us-east-1", now)
	if ran != 0 || len(findings) != 0 || len(warnings) != len(checks) {
		t.Fatalf("ran %d, %d findings, warnings %v", ran, len(findings), warnings)
	}
	if h := buildReport(nil, warnings, 1).headline(); h != "No savings found by the checks that ran." {
		t.Errorf("headline = %q", h)
	}
}

func TestReport(t *testing.T) {
	findings, _, _ := scanRegion(context.Background(), fixture(), "us-east-1", now)
	r := buildReport(findings, nil, 1)

	// The tiny log group and the stopped server with no disks fall under
	// the -min of $1.
	// The stopped server with no disks is worth nothing, so it is not
	// counted as a hidden saving either.
	if len(r.Findings) != 14 || r.HiddenItems != 1 {
		t.Fatalf("got %d findings and %d hidden, want 14 and 1", len(r.Findings), r.HiddenItems)
	}
	if r.Findings[0].Resource != "vol-io2" {
		t.Errorf("largest saving should come first, got %s", r.Findings[0].Resource)
	}
	if math.Abs(r.UpperBoundUSD-(28+77.5+3)) > 1e-6 {
		t.Errorf("upper bound = %v", r.UpperBoundUSD)
	}

	for _, format := range []string{"text", "md", "json"} {
		var b bytes.Buffer
		if err := r.write(&b, format); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{"nat-idle", "vol-loose", "/app/forever"} {
			if !strings.Contains(b.String(), s) {
				t.Errorf("%s output missing %s", format, s)
			}
		}
	}

	var b bytes.Buffer
	r.write(&b, "text")
	for _, s := range []string{"up to $3.00", "up to $28 ", "up to $78 ", "(6, up to $", "1 smaller item worth less than a cent a month in all left out by -min", "NAT gateways carrying no traffic (1, $33 a month, medium risk)"} {
		if !strings.Contains(b.String(), s) {
			t.Errorf("text output missing %q:\n%s", s, b.String())
		}
	}
}

func TestGP3Saving(t *testing.T) {
	for gb, want := range map[float64]float64{
		100:  10 - 8 - 3*0.04,                           // a little throughput to match 128 MiB/s
		1000: 100 - 80 - 125*0.04,                       // 3,000 IOPS are included
		5000: 500 - 400 - 12000*0.005 - 125*0.04,        // 15,000 IOPS to match gp2
		9000: 900 - 720 - (16000-3000)*0.005 - 125*0.04, // gp2 tops out at 16,000 IOPS
	} {
		if got := gp3Saving(gb); math.Abs(got-want) > 1e-9 || got <= 0 {
			t.Errorf("gp3Saving(%v) = %v, want %v", gb, got, want)
		}
	}
}

func TestUSD(t *testing.T) {
	for v, want := range map[float64]string{3.65: "$3.65", 16.4: "$16", 999.6: "$1,000", 1234567: "$1,234,567", -40: "-$40", -1234.5: "-$1,234"} {
		if got := usd(v); got != want {
			t.Errorf("usd(%v) = %s, want %s", v, got, want)
		}
	}
}

func TestMinHidesEverything(t *testing.T) {
	findings, _, _ := scanRegion(context.Background(), fixture(), "us-east-1", now)
	h := buildReport(findings, nil, 100000).headline()
	if !strings.HasPrefix(h, "Nothing worth $100,000 a month or more found by these checks. 15 smaller items worth up to $") {
		t.Errorf("headline = %q", h)
	}
	// A hidden total just under -min must not print as -min, and -min
	// prints as given.
	for _, c := range []struct {
		min, item float64
		want      string
	}{
		{1, 0.9975, "Nothing worth $1.00 a month or more found by these checks. 1 smaller item worth $0.99 a month in all left out by -min."},
		{12.5, 12.4, "Nothing worth $12.5 a month or more found by these checks. 1 smaller item worth $12 a month in all left out by -min."},
		{100, 99.6, "Nothing worth $100 a month or more found by these checks. 1 smaller item worth $99 a month in all left out by -min."},
	} {
		r := buildReport([]Finding{{Check: "unused-address", Resource: "eipalloc-1", MonthlyUSD: c.item}}, nil, c.min)
		if h := r.headline(); h != c.want {
			t.Errorf("-min %v, item %v: headline = %q", c.min, c.item, h)
		}
	}
	// With checks skipped, the headline must not read as a clean account.
	h = buildReport(findings, []string{"us-east-1: skipped NAT gateways: AccessDenied"}, 100000).headline()
	if !strings.HasPrefix(h, "Nothing worth $100,000 a month or more found by the checks that ran.") {
		t.Errorf("headline with warnings = %q", h)
	}
}

// A gp2 disk that would cost as much or more on gp3 is not a saving. At
// 6 and 250 GB the two cost the same.
func TestGP2WithNothingToSave(t *testing.T) {
	var vols []ec2types.Volume
	for _, gb := range []int32{6, 200, 250} {
		vols = append(vols, vol(fmt.Sprintf("vol-%d", gb), gb, ec2types.VolumeTypeGp2, ec2types.VolumeStateInUse))
	}
	c := clients{ec2: fakeEC2{vols: vols}, cw: fakeCW{}}
	found, err := checkDisks(context.Background(), c, now)
	if err != nil || len(found) != 0 {
		t.Errorf("findings = %+v, err %v", found, err)
	}
	if r := buildReport(found, nil, 1); r.HiddenItems != 0 || r.headline() != "No savings found by these checks." {
		t.Errorf("report = %+v", r)
	}
}

// A regional NAT gateway reports its traffic per zone; a query by its ID
// alone finds nothing and must not make it look idle.
func TestRegionalNATGateways(t *testing.T) {
	old := now.Add(-60 * 24 * time.Hour)
	regional := func(id string, zones ...string) ec2types.NatGateway {
		gw := ec2types.NatGateway{
			NatGatewayId: aws.String(id), State: ec2types.NatGatewayStateAvailable, CreateTime: &old,
			AvailabilityMode: ec2types.AvailabilityModeRegional,
		}
		for _, z := range zones {
			gw.NatGatewayAddresses = append(gw.NatGatewayAddresses, ec2types.NatGatewayAddress{AvailabilityZone: aws.String(z)})
		}
		return gw
	}
	c := clients{
		ec2: fakeEC2{nats: []ec2types.NatGateway{
			regional("nat-busy", "us-east-1a", "us-east-1b", "us-east-1b"),
			regional("nat-idle", "us-east-1a"),
			regional("nat-unknown", "us-east-1c"),
			regional("nat-nozones"),
		}},
		cw: fakeCW{natBytes: map[string]float64{
			"nat-busy/us-east-1a": 0, "nat-busy/us-east-1b": 5e8,
			"nat-idle/us-east-1a": 0,
		}},
	}
	found, err := checkNATGateways(context.Background(), c, now)
	if len(found) != 1 || found[0].Resource != "nat-idle" {
		t.Errorf("findings = %+v", found)
	}
	var p *partial
	if !errors.As(err, &p) || p.missed != 2 {
		t.Errorf("err = %v", err)
	}
}

// A Multi-Attach disk shared by two stopped servers counts once, and one
// that a running server still uses does not count. A server in an Auto
// Scaling group gets advice that fits.
func TestSharedDisks(t *testing.T) {
	old := now.Add(-60 * 24 * time.Hour)
	const reason = "User initiated (2026-06-01 10:00:00 GMT)"
	shared := vol("vol-shared", 100, ec2types.VolumeTypeIo2, ec2types.VolumeStateInUse)
	shared.Iops = aws.Int32(1000)
	shared.Attachments = []ec2types.VolumeAttachment{{InstanceId: aws.String("i-a")}, {InstanceId: aws.String("i-b")}}
	mixed := vol("vol-mixed", 50, ec2types.VolumeTypeIo2, ec2types.VolumeStateInUse)
	mixed.Iops = aws.Int32(1000)
	mixed.Attachments = []ec2types.VolumeAttachment{{InstanceId: aws.String("i-a")}, {InstanceId: aws.String("i-running")}}
	b := stopped("i-b", reason, old, "vol-shared")
	b.Tags = []ec2types.Tag{{Key: aws.String("aws:autoscaling:groupName"), Value: aws.String("web")}}
	running := ec2types.Instance{InstanceId: aws.String("i-running"), State: &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning}}
	c := clients{
		ec2: fakeEC2{
			vols:  []ec2types.Volume{shared, mixed},
			insts: []ec2types.Instance{stopped("i-a", reason, old, "vol-shared", "vol-mixed"), b, running},
		},
		cw: fakeCW{},
	}
	found, err := checkDisks(context.Background(), c, now)
	if err != nil || len(found) != 2 {
		t.Fatalf("findings = %+v, err %v", found, err)
	}
	got := map[string]Finding{}
	for _, f := range found {
		got[f.Resource] = f
	}
	if f := got["i-a"]; math.Abs(f.MonthlyUSD-(100*0.125+1000*0.065)) > 1e-9 || !strings.Contains(f.Detail, "100 GB") {
		t.Errorf("i-a = %+v", f)
	}
	if f := got["i-b"]; f.MonthlyUSD != 0 || !strings.Contains(f.Detail, "Auto Scaling group web") {
		t.Errorf("i-b = %+v", f)
	}
}
