package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
)

type checkInfo struct {
	Title string
	Risk  string
	Fix   string
}

// Order here is the order of the "what to do" section.
var checkOrder = []string{
	"unattached-volume", "stopped-instance", "idle-nat-gateway",
	"empty-load-balancer", "unused-address", "gp2-volume", "logs-kept-forever",
}

var info = map[string]checkInfo{
	"unattached-volume": {
		"Disks not attached to any server", "low",
		"Take a snapshot if the data might matter, then delete the disk. A snapshot costs about half as much to keep.",
	},
	"stopped-instance": {
		"Servers stopped for over a month", "low",
		"A stopped server costs nothing to run but its disks are still billed. Save an image of it and terminate it, or delete it if nobody needs it.",
	},
	"idle-nat-gateway": {
		"NAT gateways carrying no traffic", "medium",
		"Confirm nothing in the private network still needs internet access, then delete the gateway.",
	},
	"empty-load-balancer": {
		"Load balancers with nothing behind them", "low",
		"Usually left over from a deleted service. Check that no DNS record points at it, then delete it.",
	},
	"unused-address": {
		"Reserved IP addresses not in use", "low",
		"Release the address unless an outside party has it on an allow-list.",
	},
	"gp2-volume": {
		"Disks on the older gp2 type", "low",
		"Change the type to gp3. It is done in place with no downtime. The figure already pays for the extra IOPS and throughput gp3 needs to match the disk's gp2 speed; set those when you change it.",
	},
	"logs-kept-forever": {
		"Logs that are never deleted", "low",
		"Set an expiry (for example 30 or 90 days) on each log group. The figure is the most you could save; the real amount depends on the expiry you choose.",
	},
}

type report struct {
	Findings   []Finding `json:"findings"`
	Warnings   []string  `json:"warnings"`
	MonthlyUSD float64   `json:"monthly_usd"`
	// UpperBoundUSD is the part of MonthlyUSD that is a ceiling.
	UpperBoundUSD float64 `json:"upper_bound_usd"`
}

func buildReport(findings []Finding, warnings []string, minUSD float64) report {
	r := report{Findings: []Finding{}, Warnings: append([]string{}, warnings...)}
	for _, f := range findings {
		if f.MonthlyUSD < minUSD {
			continue
		}
		r.Findings = append(r.Findings, f)
		r.MonthlyUSD += f.MonthlyUSD
		if f.UpperBound {
			r.UpperBoundUSD += f.MonthlyUSD
		}
	}
	sort.Slice(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if a.MonthlyUSD != b.MonthlyUSD {
			return a.MonthlyUSD > b.MonthlyUSD
		}
		return a.Resource < b.Resource
	})
	return r
}

// write renders the report whole before writing it, so a failed write is
// reported instead of leaving a cut-off report behind.
func (r report) write(w io.Writer, format string) error {
	var buf bytes.Buffer
	switch format {
	case "json":
		enc := json.NewEncoder(&buf)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			return err
		}
	case "md":
		r.writeMarkdown(&buf)
	default:
		r.writeText(&buf)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func (r report) headline() string {
	if len(r.Findings) == 0 {
		if len(r.Warnings) > 0 {
			return "No savings found by the checks that ran."
		}
		return "No savings found by these checks."
	}
	s := fmt.Sprintf("Estimated savings: %s a month (%s a year) from %d items.",
		usd(r.MonthlyUSD), usd(r.MonthlyUSD*12), len(r.Findings))
	if r.UpperBoundUSD > 0 {
		s += fmt.Sprintf(" %s of the monthly figure is a ceiling, marked \"up to\".", usd(r.UpperBoundUSD))
	}
	return s
}

const priceNote = "Figures use us-east-1 list prices and ignore discounts, so treat them as estimates."

// groups returns per-check totals in checkOrder.
func (r report) groups() (keys []string, count map[string]int, total map[string]float64) {
	count, total = map[string]int{}, map[string]float64{}
	for _, f := range r.Findings {
		count[f.Check]++
		total[f.Check] += f.MonthlyUSD
	}
	for _, k := range checkOrder {
		if count[k] > 0 {
			keys = append(keys, k)
		}
	}
	return keys, count, total
}

func amount(f Finding) string {
	if f.UpperBound {
		return "up to " + usd(f.MonthlyUSD)
	}
	return usd(f.MonthlyUSD)
}

func (r report) writeText(w io.Writer) {
	fmt.Fprintln(w, r.headline())
	if len(r.Findings) > 0 {
		fmt.Fprintln(w, priceNote)
		fmt.Fprintln(w)
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "PER MONTH\tREGION\tRESOURCE\tWHAT")
		for _, f := range r.Findings {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", amount(f), f.Region, f.Resource, f.Detail)
		}
		tw.Flush()

		fmt.Fprintln(w, "\nWhat to do")
		keys, count, total := r.groups()
		for _, k := range keys {
			fmt.Fprintf(w, "\n%s (%d, %s a month, %s risk)\n  %s\n", info[k].Title, count[k], usd(total[k]), info[k].Risk, info[k].Fix)
		}
	}
	for _, warn := range r.Warnings {
		fmt.Fprintln(w, "\nwarning:", warn)
	}
}

func (r report) writeMarkdown(w io.Writer) {
	fmt.Fprintf(w, "# AWS savings report\n\n%s\n", r.headline())
	if len(r.Findings) > 0 {
		fmt.Fprintf(w, "\n%s\n\n## Summary\n\n| What | Items | Per month | Risk |\n|---|---|---|---|\n", priceNote)
		keys, count, total := r.groups()
		for _, k := range keys {
			fmt.Fprintf(w, "| %s | %d | %s | %s |\n", info[k].Title, count[k], usd(total[k]), info[k].Risk)
		}
		fmt.Fprint(w, "\n## What to do\n")
		for _, k := range keys {
			fmt.Fprintf(w, "\n**%s.** %s\n", info[k].Title, info[k].Fix)
		}
		fmt.Fprint(w, "\n## Every item\n\n| Per month | Region | Resource | What |\n|---|---|---|---|\n")
		for _, f := range r.Findings {
			fmt.Fprintf(w, "| %s | %s | %s | %s |\n", amount(f), md(f.Region), md(f.Resource), md(f.Detail))
		}
	}
	if len(r.Warnings) > 0 {
		fmt.Fprint(w, "\n## Checks that could not run\n\n")
		for _, warn := range r.Warnings {
			fmt.Fprintf(w, "- %s\n", md(warn))
		}
	}
}

// usd formats whole dollars with thousands separators, keeping cents
// only for amounts under ten dollars. A refund shows as "-$40".
func usd(v float64) string {
	if v < 0 {
		return "-" + usd(-v)
	}
	if v < 10 {
		return fmt.Sprintf("$%.2f", v)
	}
	s := fmt.Sprintf("%.0f", v)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return "$" + b.String()
}
