package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	billNote = "Credits, refunds and tax are left out. The bill stops at the day before yesterday (UTC), because vendors take up to a day to finish billing a day; recent days can still change a little."
	seatNote = "Anthropic, OpenAI and Cursor report usage charges only: seat and subscription fees are not in these totals."
)

// covers names the vendors behind the figures.
func (b Bill) covers() string {
	names := make([]string, len(b.Vendors))
	for i, v := range b.Vendors {
		names[i] = v.Name
		if v.Scope != "" {
			names[i] += " (" + v.Scope + ")"
		}
	}
	return "Covers: " + strings.Join(names, ", ") + "."
}

// caveats are the notes that apply to this bill.
func (b Bill) caveats() []string {
	out := []string{billNote}
	for _, v := range b.Vendors {
		if v.Name != "AWS" {
			out = append(out, seatNote)
			break
		}
	}
	return append(out, b.Notes...)
}

// write renders the bill whole before writing it, so a failed write is
// reported instead of leaving a cut-off report behind.
func (b Bill) write(w io.Writer, format string) error {
	var buf bytes.Buffer
	switch format {
	case "json":
		enc := json.NewEncoder(&buf)
		enc.SetIndent("", "  ")
		if err := enc.Encode(b); err != nil {
			return err
		}
	case "md":
		b.writeMarkdown(&buf)
	default:
		b.writeText(&buf)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

// upDown renders a change as "up $300" or "down $300".
func upDown(change float64) string {
	if change < 0 {
		return "down " + usd(-change)
	}
	return "up " + usd(change)
}

// pct renders a change relative to its starting point, or "new" when
// there was effectively nothing before.
func pct(now, before float64) string {
	if before < minChangeUSD {
		return "new"
	}
	return fmt.Sprintf("%+.0f%%", (now-before)/before*100)
}

// summary renders a mover as "up $1,150 (+135%), since 2026-11-20".
func (m Mover) summary() string {
	s := fmt.Sprintf("%s (%s)", upDown(m.USD-m.Previous), pct(m.USD, m.Previous))
	if m.When != "" {
		s += ", " + m.When
	}
	return s
}

// label names a service, with its vendor when the bill covers several.
func (b Bill) label(l ServiceLine) string {
	if len(b.Vendors) > 1 && l.Vendor != l.Name {
		return l.Vendor + " / " + l.Name
	}
	return l.Name
}

func (b Bill) headline() string {
	s := fmt.Sprintf("Last 4 weeks (%s to %s): %s.", b.From, b.To, usd(b.Current))
	change := b.Current - b.Previous
	switch {
	case b.Previous < minChangeUSD:
	case !noticeable(b.Current, b.Previous):
		s += " About the same as the 4 weeks before."
	case change > 0:
		s += fmt.Sprintf(" That is %s more than the 4 weeks before (%s).", usd(change), pct(b.Current, b.Previous))
	default:
		s += fmt.Sprintf(" That is %s less than the 4 weeks before (%s).", usd(-change), pct(b.Current, b.Previous))
	}
	return s
}

// monthLine names the months, because on the 1st the bill's month is
// still the month before.
func (b Bill) monthLine() string {
	month, _ := time.Parse("2006-01", b.Month)
	before := month.AddDate(0, -1, 0).Month()
	if b.Projected == nil {
		return fmt.Sprintf("%s came to %s.", before, usd(b.LastMonth))
	}
	return fmt.Sprintf("%s so far: %s over %d days. At the recent daily rate it ends near %s; %s came to %s.",
		month.Month(), usd(b.MonthToDate), b.MonthDays, usd(*b.Projected), before, usd(b.LastMonth))
}

func (b Bill) dailyLine() string {
	if len(b.Daily) == 0 {
		return ""
	}
	lo, hi := b.Daily[0], b.Daily[0]
	for _, d := range b.Daily {
		if d.USD < lo.USD {
			lo = d
		}
		if d.USD > hi.USD {
			hi = d
		}
	}
	bars := []rune("▁▂▃▄▅▆▇█")
	var spark strings.Builder
	for _, d := range b.Daily {
		i := 0
		if hi.USD > lo.USD {
			i = int((d.USD - lo.USD) / (hi.USD - lo.USD) * float64(len(bars)-1))
		}
		spark.WriteRune(bars[i])
	}
	return fmt.Sprintf("Daily spend: %s  lowest %s, highest %s on %s.", spark.String(), usd(lo.USD), usd(hi.USD), hi.Date)
}

// share renders part as a percentage of whole, or nothing when that
// would not make sense (a refund line, or no spend at all).
func share(part, whole float64) string {
	if whole <= 0 || part < 0 {
		return ""
	}
	return fmt.Sprintf("%.0f%%", part/whole*100)
}

func changeNote(now, before float64) string {
	if noticeable(now, before) {
		return upDown(now - before)
	}
	return ""
}

func (b Bill) writeText(w io.Writer) {
	fmt.Fprintln(w, b.headline())
	fmt.Fprintln(w, b.covers())
	fmt.Fprintln(w, b.monthLine())
	if s := b.dailyLine(); s != "" {
		fmt.Fprintln(w, s)
	}

	if len(b.Vendors) > 1 {
		fmt.Fprintln(w, "\nBY VENDOR")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, v := range b.Vendors {
			fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", usd(v.USD), share(v.USD, b.Current), v.Name, changeNote(v.USD, v.Previous))
		}
		tw.Flush()
	}

	fmt.Fprintln(w, "\nWHERE THE MONEY GOES")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, l := range b.Services {
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", usd(l.USD), share(l.USD, b.Current), b.label(l), changeNote(l.USD, l.Previous))
	}
	if b.OtherCount > 0 {
		fmt.Fprintf(tw, "  %s\t%s\t%d other services\t\n", usd(b.OtherUSD), share(b.OtherUSD, b.Current), b.OtherCount)
	}
	tw.Flush()

	if len(b.Movers) > 0 {
		fmt.Fprintln(w, "\nWHAT CHANGED")
		for _, m := range b.Movers {
			fmt.Fprintf(w, "  %s: %s\n", b.label(m.ServiceLine), m.summary())
			for _, d := range m.Drivers {
				fmt.Fprintf(w, "      %s: %s\n", d.What, upDown(d.Change))
			}
		}
	}
	fmt.Fprintln(w)
	for _, note := range b.caveats() {
		fmt.Fprintln(w, note)
	}
	for _, warn := range b.Warnings {
		fmt.Fprintln(w, "warning:", warn)
	}
}

// md makes text safe inside a markdown table cell or list item, so a
// name from a vendor cannot become an image, a link with text of its
// choosing, or other markup. (A bare web address in a name can still be
// shown as a link by renderers that link them.)
func md(s string) string {
	return strings.NewReplacer(`\`, `\\`, "|", `\|`, "*", `\*`, "_", `\_`, "`", "\\`", "[", `\[`, "]", `\]`, "!", `\!`,
		"<", "&lt;", ">", "&gt;").Replace(s)
}

func (b Bill) writeMarkdown(w io.Writer) {
	fmt.Fprintf(w, "# Spend summary\n\n%s\n\n%s\n\n%s\n", b.headline(), md(b.covers()), b.monthLine())
	if s := b.dailyLine(); s != "" {
		fmt.Fprintf(w, "\n%s\n", s)
	}
	if len(b.Vendors) > 1 {
		fmt.Fprint(w, "\n## By vendor\n\n| Vendor | Last 4 weeks | Share | Change |\n|---|---|---|---|\n")
		for _, v := range b.Vendors {
			fmt.Fprintf(w, "| %s | %s | %s | %s |\n", md(v.Name), usd(v.USD), share(v.USD, b.Current), changeNote(v.USD, v.Previous))
		}
	}
	fmt.Fprint(w, "\n## Where the money goes\n\n| Service | Last 4 weeks | Share | Change |\n|---|---|---|---|\n")
	for _, l := range b.Services {
		fmt.Fprintf(w, "| %s | %s | %s | %s |\n", md(b.label(l)), usd(l.USD), share(l.USD, b.Current), changeNote(l.USD, l.Previous))
	}
	if b.OtherCount > 0 {
		fmt.Fprintf(w, "| %d other services | %s | %s | |\n", b.OtherCount, usd(b.OtherUSD), share(b.OtherUSD, b.Current))
	}
	if len(b.Movers) > 0 {
		fmt.Fprint(w, "\n## What changed\n")
		for _, m := range b.Movers {
			fmt.Fprintf(w, "\n**%s: %s**\n\n", md(b.label(m.ServiceLine)), m.summary())
			for _, d := range m.Drivers {
				fmt.Fprintf(w, "- %s: %s\n", md(d.What), upDown(d.Change))
			}
		}
	}
	notes := b.caveats()
	for i := range notes {
		notes[i] = md(notes[i])
	}
	fmt.Fprintf(w, "\n%s\n", strings.Join(notes, " "))
	if len(b.Warnings) > 0 {
		fmt.Fprint(w, "\n## Vendors that could not be read\n\n")
		for _, warn := range b.Warnings {
			fmt.Fprintf(w, "- %s\n", md(warn))
		}
	}
}
