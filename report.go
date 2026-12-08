package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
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
	// Items worth less than MinUSD a month are left out and counted here.
	MinUSD              float64 `json:"min_usd"`
	HiddenItems         int     `json:"hidden_items"`
	HiddenUSD           float64 `json:"hidden_usd"`
	HiddenUpperBoundUSD float64 `json:"hidden_upper_bound_usd"`
}

func buildReport(findings []Finding, warnings []string, minUSD float64) report {
	r := report{Findings: []Finding{}, Warnings: append([]string{}, warnings...), MinUSD: minUSD}
	for _, f := range findings {
		if f.MonthlyUSD < minUSD {
			if f.MonthlyUSD > 0 {
				r.HiddenItems++
				r.HiddenUSD += f.MonthlyUSD
				if f.UpperBound {
					r.HiddenUpperBoundUSD += f.MonthlyUSD
				}
			}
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
	var s string
	if len(r.Findings) > 0 {
		s = fmt.Sprintf("Estimated savings: %s a month (%s a year) from %s.",
			usd(r.MonthlyUSD), usd(r.MonthlyUSD*12), items(len(r.Findings), "item"))
		if r.UpperBoundUSD > 0 {
			s += fmt.Sprintf(" %s of the monthly figure is a ceiling, marked \"up to\".", usd(r.UpperBoundUSD))
		}
	} else {
		by := "these checks"
		if len(r.Warnings) > 0 {
			by = "the checks that ran"
		}
		s = fmt.Sprintf("No savings found by %s.", by)
		if r.HiddenItems > 0 {
			s = fmt.Sprintf("Nothing worth %s a month or more found by %s.", minText(r.MinUSD), by)
		}
	}
	if r.HiddenItems > 0 {
		// Rounded down, so a total just under -min never prints as -min.
		shown := math.Floor(r.HiddenUSD*100+1e-6) / 100
		if shown >= 10 {
			shown = math.Floor(shown)
		}
		hidden := "less than a cent"
		if shown > 0 {
			hidden = amount(Finding{MonthlyUSD: shown, UpperBound: r.HiddenUpperBoundUSD > 0})
		}
		s += fmt.Sprintf(" %s worth %s a month in all left out by -min.", items(r.HiddenItems, "smaller item"), hidden)
	}
	return s
}

// minText prints the -min threshold as given: usd would round 12.5 to $12.
func minText(v float64) string {
	if v == math.Trunc(v) {
		return usd(v)
	}
	return "$" + strconv.FormatFloat(v, 'f', -1, 64)
}

// items says "1 item" or "3 items".
func items(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

const priceNote = "Figures use us-east-1 list prices and ignore discounts, so treat them as estimates."

// groups returns per-check totals in checkOrder. A total that includes a
// ceiling is itself a ceiling and reads "up to".
func (r report) groups() (keys []string, count map[string]int, total map[string]string) {
	count, sum, ceiling := map[string]int{}, map[string]float64{}, map[string]bool{}
	for _, f := range r.Findings {
		count[f.Check]++
		sum[f.Check] += f.MonthlyUSD
		ceiling[f.Check] = ceiling[f.Check] || f.UpperBound
	}
	total = map[string]string{}
	for k, v := range sum {
		total[k] = amount(Finding{MonthlyUSD: v, UpperBound: ceiling[k]})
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
			fmt.Fprintf(w, "\n%s (%d, %s a month, %s risk)\n  %s\n", info[k].Title, count[k], total[k], info[k].Risk, info[k].Fix)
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
			fmt.Fprintf(w, "| %s | %d | %s | %s |\n", info[k].Title, count[k], total[k], info[k].Risk)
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
