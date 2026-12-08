package main

import (
	"regexp"
	"strings"
)

// Billing names as Cost Explorer reports them, in words a non-specialist
// would use. Anything not listed is shown unchanged.
var serviceNames = map[string]string{
	"Amazon Elastic Compute Cloud - Compute":          "EC2 servers",
	"EC2 - Other":                                     "EC2 extras (disks, NAT, data transfer)",
	"Amazon Simple Storage Service":                   "S3 storage",
	"Amazon Relational Database Service":              "RDS databases",
	"AmazonCloudWatch":                                "CloudWatch (logs and metrics)",
	"Amazon Virtual Private Cloud":                    "VPC (public IPs, endpoints)",
	"Amazon Elastic Load Balancing":                   "Load balancers",
	"Amazon Elastic Container Service":                "ECS containers",
	"Amazon Elastic Container Service for Kubernetes": "EKS (Kubernetes)",
	"Amazon EC2 Container Registry (ECR)":             "ECR (container images)",
	"Amazon DynamoDB":                                 "DynamoDB",
	"Amazon ElastiCache":                              "ElastiCache",
	"Amazon CloudFront":                               "CloudFront (CDN)",
	"Amazon Route 53":                                 "Route 53 (DNS)",
	"AWS Key Management Service":                      "KMS (encryption keys)",
	"AWS Secrets Manager":                             "Secrets Manager",
	"Amazon Simple Queue Service":                     "SQS queues",
	"Amazon Simple Notification Service":              "SNS notifications",
	"AWS Lambda":                                      "Lambda functions",
	"AWS IoT":                                         "IoT",
}

func friendlyService(name string) string {
	if n, ok := serviceNames[name]; ok {
		return n
	}
	return name
}

// Region codes at the start of usage types, from AWS's list of billing
// codes. us-east-1 usage often has no code at all.
var regionCodes = map[string]string{
	"USE1": "N. Virginia", "USE2": "Ohio", "USW1": "N. California", "USW2": "Oregon",
	"CAN1": "Canada", "CAN2": "Calgary", "MXC1": "Mexico", "SAE1": "São Paulo",
	"EU": "Ireland", "EUW2": "London", "EUW3": "Paris", "EUC1": "Frankfurt", "EUC2": "Zurich",
	"EUN1": "Stockholm", "EUS1": "Milan", "EUS2": "Spain",
	"AFS1": "Cape Town", "MES1": "Bahrain", "MEC1": "UAE", "ILC1": "Tel Aviv",
	"APE1": "Hong Kong", "APE2": "Taipei", "APN1": "Tokyo", "APN2": "Seoul", "APN3": "Osaka",
	"APS1": "Singapore", "APS2": "Sydney", "APS3": "Mumbai", "APS4": "Jakarta", "APS5": "Hyderabad",
	"APS6": "Melbourne", "APS7": "Malaysia", "APS8": "New Zealand", "APS9": "Thailand",
	"UGW1": "GovCloud (US-West)", "UGE1": "GovCloud (US-East)",
}

// CloudFront usage types start with an edge area rather than a region.
var edgeAreas = map[string]string{
	"AP": "Asia Pacific", "AU": "Australia", "CA": "Canada", "EU": "Europe and Israel", "IN": "India",
	"JP": "Japan", "ME": "Middle East", "SA": "South America", "US": "United States", "ZA": "South Africa",
}

var (
	regionPrefix = regexp.MustCompile(`^([A-Z]{2,3}\d?)-`)
	// A region code AWS adds later still has this shape.
	newRegion = regexp.MustCompile(`^[A-Z]{2,3}\d$`)
	// A region code repeated inside a Marketplace dimension, as in
	// "MP:USE1_cache_write_tokens-Units".
	marketplaceRegion = regexp.MustCompile(`^[A-Z]{2,3}\d_`)
)

const cloudFront = "Amazon CloudFront"

type usagePattern struct {
	contains string
	text     string
	// service, when set, limits the pattern to one Cost Explorer service.
	service string
	// suffix, when set, must also end the usage type.
	suffix string
	// suffixAfter, when set, appends what follows it in the usage type,
	// for example the server size after "BoxUsage:".
	suffixAfter string
}

// First match wins, so more specific patterns come first.
var usagePatterns = []usagePattern{
	{contains: "Requests-HTTP-Proxy", text: "HTTP requests passed to the origin", service: cloudFront},
	{contains: "Requests-HTTPS-Proxy", text: "HTTPS requests passed to the origin", service: cloudFront},
	{contains: "Requests-Tier1", text: "HTTP requests", service: cloudFront},
	{contains: "Requests-Tier2-HTTPS", text: "HTTPS requests", service: cloudFront},
	{contains: "DataTransfer-Out-OBytes", text: "data sent to the origin", service: cloudFront},
	{contains: "DataTransfer-Out-Bytes", text: "data sent to viewers", service: cloudFront},
	{contains: "Invalidations", text: "cache invalidations", service: cloudFront},

	{contains: "NatGateway-Bytes", text: "NAT gateway data processed"},
	{contains: "NatGateway-Hours", text: "NAT gateway running hours"},
	{contains: "PublicIPv4:IdleAddress", text: "public IP addresses not in use"},
	{contains: "PublicIPv4:InUseAddress", text: "public IP addresses in use"},
	{contains: "VpcEndpoint", text: "VPC endpoints"},
	{contains: "DataTransfer-Out-Bytes", text: "data sent out to the internet"},
	{contains: "DataTransfer-Regional-Bytes", text: "data moved between availability zones"},
	{contains: "AWS-Out-Bytes", text: "data sent to another region"},
	{contains: "AWS-In-Bytes", text: "data received from another region"},
	{contains: "VpcPeering-Out-Bytes", text: "data sent over VPC peering"},
	{contains: "VpcPeering-In-Bytes", text: "data received over VPC peering"},
	{contains: "BoxUsage", text: "on-demand servers", suffixAfter: ":"},
	{contains: "SpotUsage", text: "spot servers", suffixAfter: ":"},
	{contains: "EBS:VolumeUsage", text: "disk storage", suffixAfter: "."},
	{contains: "EBS:SnapshotUsage", text: "disk snapshots"},
	{contains: "EBS:VolumeP-IOPS", text: "provisioned disk IOPS"},
	{contains: "EBS:VolumeP-Throughput", text: "provisioned disk throughput"},
	{contains: "LoadBalancerUsage", text: "load balancer running hours"},
	{contains: "LCUUsage", text: "load balancer traffic"},
	{contains: "DataProcessing-Bytes", text: "load balancer data processed", service: "Amazon Elastic Load Balancing"},
	{contains: "DataProcessing-Bytes", text: "logs ingested", service: "AmazonCloudWatch"},
	{contains: "Multi-AZUsage:db.", text: "multi-AZ database servers", suffixAfter: ":"},
	{contains: "InstanceUsage:db.", text: "database servers", suffixAfter: ":"},
	{contains: "RDS:ChargedBackupUsage", text: "database backups"},
	{contains: "RDS:StorageIOUsage", text: "database disk I/O"},
	{contains: "RDS:", suffix: "-Storage", text: "database storage"},
	{contains: "RDS:", suffix: "StorageUsage", text: "database storage"},
	{contains: "RDS:", suffix: "PIOPS", text: "provisioned database IOPS"},
	{contains: "RDS:", suffix: "-Throughput", text: "provisioned database throughput"},
	{contains: "Aurora:StorageUsage", text: "Aurora storage"},
	{contains: "Aurora:ServerlessV2Usage", text: "Aurora Serverless capacity"},
	{contains: "VendedLog-Bytes", text: "service logs ingested"},
	{contains: "CW:MetricMonitorUsage", text: "custom metrics"},
	{contains: "CW:AlarmMonitorUsage", text: "alarms"},
	{contains: "CW:Requests", text: "CloudWatch API requests"},
	{contains: "TimedStorage-", text: "stored data"},
	{contains: "Requests-Tier1", text: "write and list requests", service: "Amazon Simple Storage Service"},
	{contains: "Requests-Tier2", text: "read requests", service: "Amazon Simple Storage Service"},
	{contains: "Lambda-GB-Second", text: "function compute time"},
	{contains: "Fargate-vCPU-Hours", text: "Fargate CPU time"},
	{contains: "Fargate-GB-Hours", text: "Fargate memory"},
	{contains: "NodeUsage", text: "cache servers", suffixAfter: ":"},
	{contains: "AmazonEKS-Hours", text: "Kubernetes cluster running hours"},
	{contains: "ReadRequestUnits", text: "table reads"},
	{contains: "WriteRequestUnits", text: "table writes"},
}

// describeUsage turns a billing usage type such as
// "USE1-NatGateway-Bytes" into "NAT gateway data processed, N. Virginia".
// service is the Cost Explorer service the usage belongs to. Unrecognised
// types come back unchanged so nothing is hidden.
func describeUsage(service, usageType string) string {
	switch {
	case usageType == "NoUsageType":
		// Cost Explorer's name for a charge that has no usage type.
		return "no further detail from AWS"
	case usageType == "Dollar" && strings.HasPrefix(service, "AWS Support"):
		return "support fee"
	}
	rest, region := usageType, ""
	if m := regionPrefix.FindStringSubmatch(usageType); m != nil {
		areas := regionCodes
		if service == cloudFront {
			areas = edgeAreas
		}
		name, ok := areas[m[1]]
		if !ok && service != cloudFront && newRegion.MatchString(m[1]) {
			name, ok = m[1], true
		}
		if ok {
			rest, region = usageType[len(m[0]):], name
		}
	}
	// AWS Marketplace usage is "MP:" and the seller's own dimension name,
	// sometimes with a region code of its own and a "-Units" ending.
	if dim, ok := strings.CutPrefix(rest, "MP:"); ok {
		if m := marketplaceRegion.FindString(dim); m != "" {
			dim = dim[len(m):]
		}
		dim = strings.ReplaceAll(strings.TrimSuffix(dim, "-Units"), "_", " ")
		text := "Marketplace usage: " + dim
		if region != "" {
			text += ", " + region
		}
		return text
	}
	for _, p := range usagePatterns {
		if p.service != "" && p.service != service {
			continue
		}
		i := strings.Index(rest, p.contains)
		if i < 0 || !strings.HasSuffix(rest, p.suffix) {
			continue
		}
		text := p.text
		if p.suffixAfter != "" {
			if j := strings.Index(rest[i:], p.suffixAfter); j >= 0 {
				if suffix := rest[i+j+1:]; suffix != "" {
					text += " (" + suffix + ")"
				}
			}
		}
		if region != "" {
			text += ", " + region
		}
		return text
	}
	return usageType
}
