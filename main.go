// Command whatspend explains what a team spends on AWS and on AI and
// coding tools in plain words, and lists AWS resources that cost money
// without doing anything. It makes read-only calls only.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/costexplorer"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	elb "github.com/aws/aws-sdk-go-v2/service/elasticloadbalancingv2"
)

const usage = `whatspend explains where your money goes and finds wasted spend. It only
reads; it never changes anything.

Start with AWS. whatspend uses your AWS CLI sign-in:

  whatspend bill -profile NAME
      what you spent in the last 4 weeks, what changed and since when
  whatspend waste -profile NAME -regions all
      resources that cost money without doing anything

  NAME is one of your AWS CLI profiles ("aws configure list-profiles" lists
  them). Leave -profile out to use AWS_PROFILE or the default profile. For
  an AWS Organization, use the management (payer) account to see every
  account. Cost Explorer must be turned on in the account; it is once anyone
  has opened it in the AWS console. AWS charges $0.01 per Cost Explorer
  request, and a bill makes about four.

Commands:

  bill     where the money goes and what changed in the last 4 weeks
  waste    AWS resources that cost money without doing anything
  policy   print a read-only IAM policy with every call whatspend makes
  version  print the version

AI and coding tools: bill also reads these when their key is set (pick
vendors with -vendors aws,anthropic,openai,cursor):

` + aiVendorHelp + `

  A Claude Console Admin key could also manage the organization; whatspend
  only reads with it. These vendors report usage charges only, so seat and
  subscription fees are not in the totals.

Exit status: 0 on success, 1 if no report could be made, 2 with -strict
when the report leaves something out.

"whatspend bill -h" and "whatspend waste -h" list every option.`

const aiVendorHelp = `  ANTHROPIC_ADMIN_KEY  Admin API key from the Claude Console, or a
                       read:analytics key (Claude Enterprise)
  OPENAI_ADMIN_KEY     admin key from the OpenAI organization settings
  CURSOR_API_KEY       Cursor team API key with read access`

const billHelp = `Usage: whatspend bill [options]

What you spent in the last 4 weeks, what changed against the 4 weeks before,
and since when. Reads AWS through your AWS CLI sign-in, and Anthropic,
OpenAI and Cursor when their keys are set ("whatspend -h" lists them).

Examples:

  whatspend bill -profile NAME          AWS, plus any AI vendor with a key
  whatspend bill -vendors aws -profile NAME
  whatspend bill -vendors openai,cursor -format md`

const wasteHelp = `Usage: whatspend waste [options]

AWS resources that cost money without doing anything: unattached disks,
idle load balancers and NAT gateways, unused public IPs, stopped servers
with disks, log groups kept forever. Reads the account the credentials
belong to, in the regions you name.

Examples:

  whatspend waste -profile NAME -regions all
  whatspend waste -profile NAME -regions us-east-1,eu-west-1 -min 5`

// The complete set of API actions the tool uses.
const policy = `{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Action": [
      "ce:GetCostAndUsage",
      "ec2:DescribeRegions",
      "ec2:DescribeVolumes",
      "ec2:DescribeInstances",
      "ec2:DescribeAddresses",
      "ec2:DescribeNatGateways",
      "elasticloadbalancing:DescribeLoadBalancers",
      "elasticloadbalancing:DescribeTargetGroups",
      "elasticloadbalancing:DescribeTargetHealth",
      "elasticloadbalancing:DescribeListeners",
      "cloudwatch:GetMetricStatistics",
      "logs:DescribeLogGroups"
    ],
    "Resource": "*"
  }]
}`

// version is set at release time with -ldflags "-X main.version=...".
var version = "dev"

// versionString falls back to the module version Go records, so a
// binary from "go install ...@v0.1.0" reports 0.1.0 too.
func versionString() string {
	if version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return strings.TrimPrefix(info.Main.Version, "v")
	}
	return version
}

// errPartial means the report was written but leaves something out.
var errPartial = errors.New("the report leaves something out")

// errUsage means the flags were wrong; the flag package has already said
// how. It exits 1, not the 2 that flag.ExitOnError uses, because 2 means
// a partial report.
var errUsage = errors.New("bad usage")

func main() {
	err := run(os.Args[1:])
	switch {
	case errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errPartial):
		os.Exit(2)
	case errors.Is(err, errUsage):
		os.Exit(1)
	case err != nil:
		fmt.Fprintln(os.Stderr, "whatspend:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Println(usage)
		return nil
	}
	switch args[0] {
	case "bill":
		return runBill(args[1:])
	case "waste":
		return runWaste(args[1:])
	case "policy":
		fmt.Println(policy)
		return nil
	case "version", "-v", "--version":
		fmt.Println("whatspend", versionString())
		return nil
	case "-h", "--help", "help":
		fmt.Println(usage)
		return nil
	}
	return fmt.Errorf("unknown command %q\n\n%s", args[0], usage)
}

// common holds the flags every command shares.
type common struct {
	profile, format *string
	strict          *bool
}

func commonFlags(fs *flag.FlagSet) common {
	return common{
		profile: fs.String("profile", "", "AWS CLI profile to use (default: AWS_PROFILE, else the default profile)"),
		format:  fs.String("format", "text", "output format: text, md or json"),
		strict:  fs.Bool("strict", false, "exit with status 2 if anything could not be read"),
	}
}

// setHelp makes -h print the command's own help and examples above its
// options.
func setHelp(fs *flag.FlagSet, help string) {
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "%s\n\nOptions:\n\n", help)
		fs.PrintDefaults()
	}
}

// parse reads the flags and checks them before anything is fetched.
func (c common) parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q: options go before it, as in -format md", fs.Arg(0))
	}
	if f := *c.format; f != "text" && f != "md" && f != "json" {
		return fmt.Errorf("unknown format %q: use text, md or json", f)
	}
	return nil
}

func (c common) load(ctx context.Context, extra ...func(*config.LoadOptions) error) (aws.Config, error) {
	opts := []func(*config.LoadOptions) error{
		config.WithAssumeRoleCredentialOptions(func(o *stscreds.AssumeRoleOptions) { o.TokenProvider = mfaCode }),
	}
	if *c.profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(*c.profile))
	}
	return config.LoadDefaultConfig(ctx, append(opts, extra...)...)
}

// mfaCode asks for an MFA code, for profiles that need one. The prompt
// goes to stderr so it never mixes with the report.
func mfaCode() (string, error) {
	fmt.Fprint(os.Stderr, "MFA code: ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if line = strings.TrimSpace(line); line != "" {
		return line, nil
	}
	if err == nil {
		err = errors.New("no MFA code given")
	}
	return "", err
}

// finish handles what could not be read once the report is out. When
// the report goes to a file or another program, warnings are repeated on
// stderr so they show in logs.
func finish(c common, warnings []string) error {
	if len(warnings) == 0 {
		return nil
	}
	if fi, err := os.Stdout.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		for _, w := range warnings {
			fmt.Fprintln(os.Stderr, "whatspend: warning:", w)
		}
	}
	if *c.strict {
		return errPartial
	}
	return nil
}

func runBill(args []string) error {
	fs := flag.NewFlagSet("bill", flag.ContinueOnError)
	setHelp(fs, billHelp)
	c := commonFlags(fs)
	vendors := fs.String("vendors", "", "comma-separated vendors to read: aws, anthropic, openai, cursor (default: every one with credentials)")
	if err := c.parse(fs, args); err != nil {
		return err
	}

	ctx := context.Background()
	sources, err := billSources(ctx, c, *vendors)
	if err != nil {
		return err
	}
	bill, err := fetchBill(ctx, sources, time.Now())
	if err != nil {
		return err
	}
	if err := bill.write(os.Stdout, *c.format); err != nil {
		return err
	}
	return finish(c, bill.Warnings)
}

// brokenSource stands in for a vendor whose setup failed, so the bill
// names it instead of quietly leaving it out.
type brokenSource struct {
	vendor string
	err    error
}

func (b brokenSource) Vendor() string { return b.vendor }

func (b brokenSource) Spend(context.Context, window) (spend, error) { return spend{}, b.err }

// billSources builds the vendors to read. With no list it takes every
// vendor that is set up; a vendor named in the list must have its key.
func billSources(ctx context.Context, c common, list string) ([]Source, error) {
	known := []string{"aws", "anthropic", "openai", "cursor"}
	want := map[string]bool{}
	for _, v := range strings.Split(list, ",") {
		if v = strings.ToLower(strings.TrimSpace(v)); v == "" {
			continue
		}
		if !slices.Contains(known, v) {
			return nil, fmt.Errorf("unknown vendor %q: use aws, anthropic, openai or cursor", v)
		}
		want[v] = true
	}
	auto := len(want) == 0

	var out []Source
	if auto || want["aws"] {
		// Cost Explorer is global; the SDK picks its endpoint for the
		// partition. A region is still needed to sign in through roles.
		profile := awsProfile(*c.profile)
		cfg, err := c.load(ctx, config.WithDefaultRegion("us-east-1"))
		configured := !auto || *c.profile != ""
		if err == nil && !configured {
			configured, err = awsConfigured(ctx, cfg)
		}
		switch {
		case err != nil:
			out = append(out, brokenSource{"AWS", explainAWS(err, profile)})
		case configured:
			out = append(out, awsSource{costexplorer.NewFromConfig(cfg), profile})
		}
	}
	for _, v := range []struct {
		name, env string
		source    func(key string) Source
	}{
		{"anthropic", "ANTHROPIC_ADMIN_KEY", func(key string) Source { return newAnthropicSource(key, anthropicAPI) }},
		{"openai", "OPENAI_ADMIN_KEY", func(key string) Source { return openaiSource{key, "https://api.openai.com"} }},
		{"cursor", "CURSOR_API_KEY", func(key string) Source { return cursorSource{key, "https://api.cursor.com"} }},
	} {
		key := strings.TrimSpace(os.Getenv(v.env))
		switch {
		case key != "" && (auto || want[v.name]):
			out = append(out, v.source(key))
		case want[v.name]:
			return nil, fmt.Errorf("%s: set %s", v.name, v.env)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no vendor credentials found.\n\nFor AWS, " + profileChoice() +
			".\n\nFor AI and coding tools, set one of these:\n\n" + aiVendorHelp)
	}
	return out, nil
}

// awsConfigured reports whether AWS credentials are set up. It goes by
// where they would come from rather than fetching them, so an expired
// login shows up as a warning instead of AWS quietly dropping out. Only
// the instance role, which every machine could have, needs a quick look.
//
// AWS settings in the environment show AWS was meant to be used even when
// they are incomplete, as with a key but no secret. AWS is then named in
// the bill with what went wrong, rather than left out.
func awsConfigured(ctx context.Context, cfg aws.Config) (bool, error) {
	var meant string
	for _, k := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE"} {
		if os.Getenv(k) != "" {
			meant = k
			break
		}
	}
	if cfg.Credentials != nil {
		if p, ok := cfg.Credentials.(aws.CredentialProviderSource); ok {
			for _, s := range p.ProviderSources() {
				if s != aws.CredentialSourceIMDS {
					return true, nil
				}
			}
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if _, err := cfg.Credentials.Retrieve(ctx); err == nil {
			return true, nil
		}
	}
	if meant != "" {
		return true, fmt.Errorf("%s is set, but no complete AWS credentials were found", meant)
	}
	return false, nil
}

func runWaste(args []string) error {
	fs := flag.NewFlagSet("waste", flag.ContinueOnError)
	setHelp(fs, wasteHelp)
	c := commonFlags(fs)
	regionsFlag := fs.String("regions", "", `comma-separated AWS regions, or "all" for every region the account has enabled (default: the profile's region)`)
	minUSD := fs.Float64("min", 1, "hide items worth less than this many dollars a month")
	if err := c.parse(fs, args); err != nil {
		return err
	}
	if math.IsNaN(*minUSD) || math.IsInf(*minUSD, 0) {
		return fmt.Errorf("-min must be a number of dollars, not %v", *minUSD)
	}

	ctx := context.Background()
	var extra []func(*config.LoadOptions) error
	if *regionsFlag != "" {
		// Regions are named, so any region will do for signing in.
		extra = append(extra, config.WithDefaultRegion("us-east-1"))
	}
	profile := awsProfile(*c.profile)
	cfg, err := c.load(ctx, extra...)
	if err != nil {
		return explainAWS(err, profile)
	}
	// Signing in first turns a missing or expired login into one clear
	// error, instead of the same failure repeated for every check.
	if cfg.Credentials == nil {
		return noAWSCredentials()
	}
	if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
		return explainAWS(err, profile)
	}
	regions, err := resolveRegions(ctx, cfg, *regionsFlag)
	if err != nil {
		return explainAWS(err, profile)
	}

	now := time.Now()
	var findings []Finding
	var warnings []string
	ran := 0
	for _, region := range regions {
		rc := cfg.Copy()
		rc.Region = region
		found, ws, n := scanRegion(ctx, clients{
			ec2:     ec2.NewFromConfig(rc),
			cw:      cloudwatch.NewFromConfig(rc),
			elb:     elb.NewFromConfig(rc),
			logs:    cloudwatchlogs.NewFromConfig(rc),
			profile: profile,
		}, region, now)
		findings = append(findings, found...)
		warnings = append(warnings, ws...)
		ran += n
	}

	if ran == 0 {
		// A report would read as a clean account; there is nothing to show.
		for _, w := range warnings {
			fmt.Fprintln(os.Stderr, "whatspend: warning:", clean(w))
		}
		return errors.New("no check could run")
	}
	if err := buildReport(findings, warnings, *minUSD).write(os.Stdout, *c.format); err != nil {
		return err
	}
	return finish(c, warnings)
}

func resolveRegions(ctx context.Context, cfg aws.Config, flagValue string) ([]string, error) {
	switch flagValue {
	case "":
		if cfg.Region == "" {
			return nil, errors.New(`the AWS profile has no region: pass -regions all to check every region, or name them, as in -regions us-east-1,eu-west-1`)
		}
		return []string{cfg.Region}, nil
	case "all":
		resp, err := ec2.NewFromConfig(cfg).DescribeRegions(ctx, &ec2.DescribeRegionsInput{})
		if err != nil {
			return nil, err
		}
		var out []string
		for _, r := range resp.Regions {
			out = append(out, aws.ToString(r.RegionName))
		}
		return out, nil
	}
	var out []string
	for _, r := range strings.Split(flagValue, ",") {
		if r = strings.ToLower(strings.TrimSpace(r)); r != "" && !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no regions given")
	}
	return out, nil
}
