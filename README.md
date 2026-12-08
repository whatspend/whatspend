# whatspend

whatspend explains, in plain words, what your team spends on AWS and on AI
and coding tools: where the money goes, what changed, what drove the
change and when it started. It also lists AWS resources that cost money
without doing anything.

It runs on your machine or in your CI. It makes read-only calls straight
to each vendor's API, sends no telemetry, and no AI model is involved: the
same bill gives the same report.

Vendors: **AWS**, **Anthropic** (Claude), **OpenAI** and **Cursor**.

```
$ whatspend bill
Last 4 weeks (2026-11-13 to 2026-12-10): $5,285. That is $900 more than the 4 weeks before (+21%).
Covers: AWS (3 accounts).
December so far: $2,500 over 10 days. At the recent daily rate it ends near $7,750; November came to $3,600.
Daily spend: ▁▁▁▁▁▁▁▃▃▃▃▃▅▃▃▃▃▃██████████  lowest $100, highest $250 on 2026-12-01.

WHERE THE MONEY GOES
  $3,000  57%  EC2 servers
  $2,000  38%  EC2 extras (disks, NAT, data transfer)  up $1,150
  $200    4%   S3 storage                              down $300

WHAT CHANGED
  EC2 extras (disks, NAT, data transfer): up $1,150 (+135%), since 2026-11-20
      NAT gateway data processed, N. Virginia: up $1,200
  S3 storage: down $300 (-60%)
      stored data: down $300
```

(Example output from the test data, shortened.)

## Install

With Homebrew:

```sh
brew install --cask whatspend/tap/whatspend
```

With Go 1.27.4 or later:

```sh
go install github.com/whatspend/whatspend@latest
```

Or download an archive for macOS, Linux or Windows from the
[releases page](https://github.com/whatspend/whatspend/releases) and check it
against the checksums file published with it. The binaries are not signed; on
macOS, a downloaded binary may need
`xattr -d com.apple.quarantine whatspend` before it will run. The Homebrew
install does this for you.

## Commands

```
whatspend bill     where the money goes and what changed in the last 4 weeks
whatspend waste    AWS resources that cost money without doing anything
whatspend policy   print the read-only IAM policy for AWS
whatspend version  print the version
```

Both `bill` and `waste` take:

| Option | Meaning |
|---|---|
| `-format text\|md\|json` | Output format. `md` suits pull requests and CI summaries. |
| `-profile NAME` | AWS profile to use, instead of the standard credential chain. |
| `-strict` | Exit with status 2 if anything could not be read. |

`bill` also takes `-vendors aws,anthropic,openai,cursor` to read only some
vendors. Without it, `bill` reads every vendor it finds credentials for.

`waste` also takes `-regions us-east-1,eu-west-1` (or `-regions all`) and
`-min 5` to hide items worth less than $5 a month (the default is $1).

## Setting up each vendor

whatspend only reads. Give it the narrowest credential each vendor offers.

**AWS.** whatspend uses your AWS CLI sign-in: pass `-profile NAME` with
one of your profiles (`aws configure list-profiles` lists them; `aws
configure sso` sets one up), or leave it out to use `AWS_PROFILE`, the
default profile, environment variables or an instance role. Profiles that
need an MFA code prompt for one; when an SSO sign-in has expired, whatspend
says which `aws sso login` command to run.
`whatspend policy` prints an IAM policy with every action whatspend uses,
all of them read-only.

- Cost Explorer must be turned on in the account. It is once anyone has
  opened Cost Explorer in the AWS console.
- AWS charges $0.01 for each Cost Explorer request. A bill usually takes
  four.
- For an AWS Organization, run `bill` with credentials for the management
  (payer) account to see every member account; the report says how many
  accounts had spend. From a member account, you see that account only.
- `waste` looks at the resources of the account the credentials belong to,
  in the regions you name.

**Anthropic.** Set `ANTHROPIC_ADMIN_KEY`.

- Claude Console organizations: only an Admin API key can read costs, and
  an Admin key can also manage the organization. whatspend uses it only to
  read the cost report. Keep it out of shared CI if that matters to you.
- Claude Enterprise: a key with the `read:analytics` scope works instead.
- Claude Team plans have no API for costs, so they cannot be read.

**OpenAI.** Set `OPENAI_ADMIN_KEY` to an admin key from the organization
settings.

**Cursor.** Set `CURSOR_API_KEY` to a team API key with read access,
created by a team admin.

whatspend sends each key only to that vendor's own API host. It ignores
`ANTHROPIC_BASE_URL` and similar settings, so a stray variable cannot send
your key somewhere else.

## What the bill shows

- The last 4 weeks against the 4 weeks before. Four whole weeks keep the
  same mix of weekdays and weekends on both sides.
- The bill ends with the day before yesterday (UTC), because vendors take
  up to a day to finish billing a day. Recent days can still rise a little;
  when Anthropic reports that it has not finished a day, the report says so.
- The month so far, and where it ends at the recent daily rate. On the
  1st, the bill still ends in the month before, so the report names the
  months it means.
- The services that cost the most, and those that changed. A change counts
  when it is at least $1 and at least 2% of the larger of the two periods.
- For each change, the line items that drove it, and when it started
  ("since 2026-11-20") or whether one day explains most of it
  ("mostly on 2026-11-25"). When the days show no clear start, as with a
  gradual climb, a cost that pauses at weekends or a change only a few
  days old, no date is given rather than a guess.

AWS figures are amortized: upfront payments for Savings Plans and Reserved
Instances are spread over the days they cover, the way they are used.
Credits and refunds are left out, so the figures show what you use rather
than what a credit covered. Tax is left out too: it follows usage rather
than explaining it, and AWS settles it once a month, so comparing a
closed month's tax with an open month's would read as a change in spend.

The AI vendors report usage charges only. **Seat and subscription fees are
not in the totals.**

## What waste checks

| Check | What it finds |
|---|---|
| `unattached-volume` | Disks not attached to any server. |
| `stopped-instance` | Servers stopped for over 30 days, whose disks are still billed. |
| `idle-nat-gateway` | NAT gateways that sent no traffic in the last 14 days. |
| `empty-load-balancer` | Application and Network Load Balancers with no servers behind them. |
| `unused-address` | Reserved public IP addresses not attached to anything. |
| `gp2-volume` | Disks on the older gp2 type, which cost less as gp3. |
| `logs-kept-forever` | Log groups with no expiry date. |

Savings are estimates from us-east-1 list prices. Most other regions cost
the same or more, so figures there are on the low side. They ignore
discounts such as Savings Plans or negotiated rates. Where whatspend has
no price, or the saving depends on a choice you make, the figure is a
ceiling and marked "up to".

Not checked yet: Gateway Load Balancers, Classic Load Balancers, snapshots,
idle databases and anything outside EC2, Elastic Load Balancing and
CloudWatch Logs.

## In CI

Exit status:

| Status | Meaning |
|---|---|
| 0 | The report was written. |
| 1 | No report could be made, or the options were wrong. |
| 2 | With `-strict`: the report was written but leaves something out, such as a vendor that could not be read. |

Warnings also go to stderr when the output is not a terminal, so they show
in CI logs.

A weekly spend summary in GitHub Actions:

```yaml
on:
  schedule:
    - cron: "0 9 * * 1"
jobs:
  spend:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/setup-go@v7
        with:
          go-version: "1.27"
      - run: go install github.com/whatspend/whatspend@latest
      - run: whatspend bill -vendors openai,cursor -format md -strict >> "$GITHUB_STEP_SUMMARY"
        env:
          OPENAI_ADMIN_KEY: ${{ secrets.OPENAI_ADMIN_KEY }}
          CURSOR_API_KEY: ${{ secrets.CURSOR_API_KEY }}
```

Name the vendors with `-vendors` in CI. Without it, a runner that has
AWS credentials of its own, such as a self-hosted runner on EC2 with an
instance role, adds AWS to the bill, and `-strict` fails the job if that
role cannot read Cost Explorer.

`-format json` gives every figure in the report. Every field is always
present: lists are empty rather than missing. `month` names the month the
month figures describe, and `projected_month_usd` is `null` when none of
that month is billed yet (on the 2nd, UTC). In `waste`, `hidden_items` and
`hidden_usd` count what `-min` left out, and `hidden_upper_bound_usd` is
the part of that which is a ceiling.

## Building from source

```sh
go build
go test ./...
```

## License

Apache License 2.0. See [LICENSE](LICENSE).
