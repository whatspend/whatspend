package main

import (
	"math"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// List prices for us-east-1 in US dollars, from AWS's pricing pages in
// December 2026. Most other regions cost the same or more, so figures for
// them are on the low side.
const (
	hoursPerMonth = 730.0

	publicIPv4Hourly = 0.005
	natGatewayHourly = 0.045
	// Application and Network Load Balancers, before traffic charges.
	loadBalancerHourly = 0.0225
	logStorageGBMonth  = 0.03

	// gp3 includes 3,000 IOPS and 125 MiB/s; more is charged per month.
	gp3FreeIOPS   = 3000
	gp3FreeMiBps  = 125
	gp3IOPSMonth  = 0.005
	gp3MiBpsMonth = 0.04
	io1IOPSMonth  = 0.065

	// gp3a costs what gp3 does per GB for the first 500 GB, and a quarter
	// less after that.
	gp3aTierGB        = 500
	gp3aOverTierMonth = 0.06
)

var ebsGBMonth = map[ec2types.VolumeType]float64{
	ec2types.VolumeTypeGp2:      0.10,
	ec2types.VolumeTypeGp3:      0.08,
	ec2types.VolumeTypeIo1:      0.125,
	ec2types.VolumeTypeIo2:      0.125,
	ec2types.VolumeTypeSt1:      0.045,
	ec2types.VolumeTypeSc1:      0.015,
	ec2types.VolumeTypeStandard: 0.05,
}

// The dearest storage rate above, used as a ceiling for disk types
// whatspend has no price for.
const maxGBMonth = 0.125

// io2 provisioned IOPS get cheaper in tiers.
var io2IOPSTiers = []struct{ upTo, perMonth float64 }{
	{32000, 0.065},
	{64000, 0.046},
	{math.Inf(1), 0.032},
}

// volumeMonthly is what a disk costs a month: storage plus any
// provisioned IOPS and throughput. ceiling is empty when the figure is
// exact, and otherwise says why it is only an upper bound.
func volumeMonthly(v ec2types.Volume) (usd float64, ceiling string) {
	gb := float64(aws.ToInt32(v.Size))
	iops := float64(aws.ToInt32(v.Iops))
	mibps := float64(aws.ToInt32(v.Throughput))
	if v.VolumeType == ec2types.VolumeTypeGp3a {
		// gp3a includes no IOPS or throughput: all of it is charged at
		// gp3's rates for extra performance.
		usd = min(gb, gp3aTierGB)*ebsGBMonth[ec2types.VolumeTypeGp3] + max(0, gb-gp3aTierGB)*gp3aOverTierMonth +
			iops*gp3IOPSMonth + mibps*gp3MiBpsMonth
		return usd, "gp3a bills for the data stored, which whatspend cannot see"
	}
	rate, known := ebsGBMonth[v.VolumeType]
	if !known {
		// The dearest rates whatspend knows, for every part of the disk.
		return gb*maxGBMonth + iops*io1IOPSMonth + mibps*gp3MiBpsMonth, "whatspend has no price for this type"
	}
	usd = gb * rate
	switch v.VolumeType {
	case ec2types.VolumeTypeGp3:
		usd += max(0, iops-gp3FreeIOPS)*gp3IOPSMonth + max(0, mibps-gp3FreeMiBps)*gp3MiBpsMonth
	case ec2types.VolumeTypeIo1:
		usd += iops * io1IOPSMonth
	case ec2types.VolumeTypeIo2:
		from := 0.0
		for _, t := range io2IOPSTiers {
			usd += max(0, min(iops, t.upTo)-from) * t.perMonth
			from = t.upTo
		}
	}
	return usd, ""
}

// gp3Saving is what moving a gp2 disk to gp3 saves a month, after paying
// for the IOPS and throughput gp3 needs to match the disk's gp2
// performance: 3 IOPS per GB (100 to 16,000), and up to 250 MiB/s.
func gp3Saving(gb float64) float64 {
	iops := min(max(3*gb, 100), 16000)
	mibps := 128.0
	if gb > 170 {
		mibps = 250
	}
	gp3 := gb*ebsGBMonth[ec2types.VolumeTypeGp3] + max(0, iops-gp3FreeIOPS)*gp3IOPSMonth + max(0, mibps-gp3FreeMiBps)*gp3MiBpsMonth
	// In cents, so sizes where gp3 costs the same come out as exactly 0
	// rather than a rounding error either side of it.
	return math.Round((gb*ebsGBMonth[ec2types.VolumeTypeGp2]-gp3)*100) / 100
}
