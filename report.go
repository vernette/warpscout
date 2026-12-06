package main

import (
	"fmt"
	"io"
	"net/netip"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

var (
	dimColor    = lipgloss.Color("240")
	faintColor  = lipgloss.Color("238")
	okColor     = lipgloss.Color("42")
	failColor   = lipgloss.Color("196")
	warnColor   = lipgloss.Color("214")
	accentColor = lipgloss.Color("39")
	violetColor = lipgloss.Color("141")
)

type conStyles struct {
	title, dim, faint, ok, fail, warn, accent, violet, box lipgloss.Style
}

func newConStyles(r *lipgloss.Renderer) conStyles {
	return conStyles{
		title:  r.NewStyle().Bold(true),
		dim:    r.NewStyle().Foreground(dimColor),
		faint:  r.NewStyle().Foreground(faintColor),
		ok:     r.NewStyle().Foreground(okColor),
		fail:   r.NewStyle().Foreground(failColor),
		warn:   r.NewStyle().Foreground(warnColor),
		accent: r.NewStyle().Foreground(accentColor),
		violet: r.NewStyle().Foreground(violetColor),
		box:    r.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(dimColor).Padding(0, 1),
	}
}

const projectURL = "https://github.com/vernette/warpscout"

const (
	col1W         = 24
	col2W         = 37
	epPingColW    = 15
	tunPingColW   = 13
	lossColW      = 6
	speedColW     = 4
	nodeColW      = 6
	colGap        = 2
	flagW         = 3 // "🇩🇪 " in front of LOCATION under -emoji
	headerDivider = " · "
	highLoss      = 0.2
	slowMbps      = 20
)

type endpointResult struct {
	ip       netip.Addr
	endpoint string
	exit     metaResult
	epPing   time.Duration // host ICMP ping to the bare IP, no tunnel involved
	tunPing  time.Duration // in-tunnel RTT to pingTarget, valid only when measured
	loss     float32       // in-tunnel packet loss 0..1, valid only when measured
	speed    float64       // in-tunnel download Mbit/s (-speed), 0 when not measured
	measured bool          // tunPing/loss were sampled (-tun-ping)
	ok       bool
	durable  bool
}

func (r endpointResult) sortPing() time.Duration {
	if r.measured {
		return r.tunPing
	}
	return r.epPing
}

func (r endpointResult) epPingStr() string  { return latencyStr(r.epPing) }
func (r endpointResult) tunPingStr() string { return latencyStr(r.tunPing) }

func (r endpointResult) lossStr() string {
	if !r.measured {
		return "-"
	}
	return fmt.Sprintf("%.0f%%", r.loss*100)
}

func tunFields(tunPing, loss string, ping bool) string {
	if !ping {
		return ""
	}
	return fmt.Sprintf("%-11s %-6s ", tunPing, loss)
}

func tunFieldsOf(r endpointResult, ping bool) string {
	return tunFields(r.tunPingStr(), r.lossStr(), ping)
}

func anySpeed(results []endpointResult) bool {
	for _, r := range results {
		if r.speed > 0 {
			return true
		}
	}
	return false
}

func speedStr(mbps float64) string {
	if mbps <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f Mbps", mbps)
}

func speedField(s string, show bool) string {
	if !show {
		return ""
	}
	return fmt.Sprintf("%-5s ", s)
}

func sortNote(ping bool) string {
	if bestBy == bestKeySpeed {
		return "sorted by download speed"
	}
	if ping {
		return "sorted by in-tunnel loss, then in-tunnel ping"
	}
	return "sorted by ping to the endpoint"
}

func bestNote(ping bool) string {
	if bestBy == bestKeySpeed {
		return "highest download speed"
	}
	if ping {
		return "lowest in-tunnel loss, then in-tunnel ping"
	}
	return "lowest ping to the endpoint"
}

func shownLatency(d time.Duration) time.Duration {
	if d < time.Millisecond {
		return d.Round(subMsPrecision)
	}
	return d.Truncate(time.Millisecond)
}

func latencyStr(d time.Duration) string {
	if d <= 0 {
		return "?"
	}
	if d < time.Millisecond {
		return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond))
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

func (r endpointResult) working() bool  { return r.ok && r.durable }
func (r endpointResult) tornDown() bool { return r.ok && !r.durable }

func withFlag(flag, code string) string {
	if flag == "" {
		return code
	}
	return flag + " " + code
}

func exitRegion(t metaResult) string {
	if t.loc == "" {
		return "?"
	}
	return withFlag(flagEmoji(t.loc), t.loc)
}

func exitColo(t metaResult) string {
	if t.colo == "" {
		return "?"
	}
	return t.colo
}

func exitColoLocation(t metaResult) string { return coloLocation(t) }

// An empty row is only worth showing when the scan really covered the whole
// subnet, so subnets a filter emptied are dropped.
func poolsWithHits(ph phaseResult) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(pools))
	for _, p := range pools {
		if len(subnetEndpoints(ph.results, p)) > 0 {
			out = append(out, p)
		}
	}
	return out
}

// want=false inverts the filter, which is all -exclude-node/-exclude-country
// are. An endpoint with no colo at all is dropped by the positive filter and
// kept by the negative one.
func filterByColo(ph phaseResult, colos []string, want bool) phaseResult {
	listed := upperSet(colos)
	return filterResults(ph, func(r endpointResult) bool {
		_, ok := listed[strings.ToUpper(r.exit.colo)]
		return ok == want
	})
}

func filterByCountry(ph phaseResult, countries []string, want bool) phaseResult {
	listed := upperSet(countries)
	return filterResults(ph, func(r endpointResult) bool {
		if r.exit.coloISO == "" {
			return !want
		}
		_, ok := listed[strings.ToUpper(r.exit.coloISO)]
		return ok == want
	})
}

func upperSet(vals []string) map[string]struct{} {
	set := make(map[string]struct{}, len(vals))
	for _, v := range vals {
		set[strings.ToUpper(v)] = struct{}{}
	}
	return set
}

func filterResults(ph phaseResult, keep func(endpointResult) bool) phaseResult {
	var kept []endpointResult
	for _, r := range ph.results {
		if keep(r) {
			kept = append(kept, r)
		}
	}
	ph.results = kept
	return ph
}

func workingSorted(results []endpointResult) []endpointResult {
	return filterSorted(results, endpointResult.working)
}

func tornSorted(results []endpointResult) []endpointResult {
	return filterSorted(results, endpointResult.tornDown)
}

func filterSorted(results []endpointResult, keep func(endpointResult) bool) []endpointResult {
	out := make([]endpointResult, 0, len(results))
	for _, r := range results {
		if keep(r) {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return lessByLossRTT(out[i], out[j]) })
	return out
}

const (
	bestKeyPing  = "ping"
	bestKeySpeed = "speed"
)

var bestKeys = []string{bestKeyPing, bestKeySpeed}

var bestBy = bestKeyPing

const subMsPrecision = 10 * time.Microsecond

// Loss before ping, mirroring CloudflareWarpSpeedTest. Unmeasured endpoints
// carry loss 0, so without -tun-ping this degrades to ping-only ordering.
func lessByLossRTT(a, b endpointResult) bool {
	if bestBy == bestKeySpeed && a.speed != b.speed {
		return a.speed > b.speed // unmeasured is 0, so it sinks
	}
	if a.loss != b.loss {
		return a.loss < b.loss
	}
	if pa, pb := shownLatency(a.sortPing()), shownLatency(b.sortPing()); pa != pb {
		return lessDur(pa, pb)
	}
	if a.measured && b.measured && a.epPing != b.epPing {
		return lessDur(a.epPing, b.epPing)
	}
	return a.endpoint < b.endpoint
}

func lessDur(a, b time.Duration) bool {
	if (a <= 0) != (b <= 0) {
		return a > 0
	}
	return a < b
}

func bestByPing(picks []endpointResult) endpointResult {
	best := picks[0]
	for _, r := range picks[1:] {
		if lessByLossRTT(r, best) {
			best = r
		}
	}
	return best
}

const (
	// LOCATION last: it is the one field with spaces, so awk can take $1..$N before it.
	reportRowFmt = "%-22s %-5s %-8s %-13s %s%s%s\n"
)

func writeHeader(w io.Writer, working, probed int, ping, speed bool) {
	fmt.Fprintf(w, "# WARP endpoints: %d working / %d probed\n", working, probed)
	fmt.Fprintf(w, "# %s\n", sortNote(ping))
	if outer != nil {
		fmt.Fprintf(w, "# Scanned from inside a tunnel to %s - every endpoint here exits through that node's region\n", outer.label)
		fmt.Fprintln(w, "# ENDPOINT PING = ICMP from inside that tunnel to the endpoint, so it carries the outer hop too")
	} else {
		fmt.Fprintln(w, "# ENDPOINT PING = ICMP ping to the endpoint address from this host, no tunnel involved")
	}
	if ping {
		fmt.Fprintf(w, "# TUNNEL PING / LOSS = RTT and packet loss measured inside the tunnel, to %s\n", pingTargetLabel())
	}
	if speed {
		note := "the ordering does not depend on it"
		if bestBy == bestKeySpeed {
			note = "only the endpoints the tables pick are measured, so the rest sort last"
		}
		fmt.Fprintf(w, "# Mbps = download throughput measured inside the tunnel; %s\n", note)
	}
	fmt.Fprintln(w, "# SEEN AS = region external services see through the tunnel")
	fmt.Fprintln(w, "# NODE / LOCATION = Cloudflare WARP edge node the tunnel landed on, and where it sits")
	fmt.Fprintln(w, "# One /24 pool can land on several different nodes - NODE is per endpoint, not per subnet")
}

func writeFullReport(w io.Writer, results []endpointResult, ping bool) {
	working := workingSorted(results)
	torn := tornSorted(results)
	speed := anySpeed(results)
	writeHeader(w, len(working), len(results), ping, speed)
	if len(working) == 0 && len(torn) == 0 {
		fmt.Fprintln(w, "\nNo working endpoints found.")
		return
	}

	if len(working) > 0 {
		fmt.Fprintln(w)
		writeRows(w, working, ping, speed)
	}
	if len(torn) > 0 {
		fmt.Fprintf(w, "\n# %d torn down (handshake ok, data flowed, then cut and never recovered)\n", len(torn))
		writeRows(w, torn, ping, speed)
	}
	if len(working) > 0 {
		writeNodePicks(w, working, ping, speed)
	}
}

func writeRows(w io.Writer, results []endpointResult, ping, speed bool) {
	fmt.Fprintf(w, reportRowFmt, "ENDPOINT", "NODE", "SEEN AS", "ENDPOINT PING", tunFields("TUNNEL PING", "LOSS", ping), speedField("Mbps", speed), "LOCATION")
	for _, r := range results {
		fmt.Fprintf(w, reportRowFmt, r.endpoint, exitColo(r.exit), exitRegion(r.exit), r.epPingStr(), tunFieldsOf(r, ping), speedField(mbpsStr(r.speed), speed), exitColoLocation(r.exit))
	}
}

func subnetEndpoints(working []endpointResult, p netip.Prefix) []endpointResult {
	var picks []endpointResult
	for _, r := range working {
		if p.Contains(r.ip) {
			picks = append(picks, r)
		}
	}
	return picks
}

func writeConsole(w io.Writer, ph phaseResult, r *lipgloss.Renderer, ping bool) {
	st := newConStyles(r)
	results := ph.results
	working := workingSorted(results)
	fmt.Fprintln(w, header(st, ph.run, ping, ""))
	fmt.Fprintln(w)
	fmt.Fprintln(w, stats(st, ph, working, col3W(ping, anySpeed(results))))
	// Torn down endpoints only show up in the WORKING count, so it stays when none work.
	if len(working) == 0 {
		fmt.Fprintln(w, "\n"+st.fail.Render("No working endpoints found."))
		return
	}
	writePicksTable(w, st, working, ping)
}

func fit(s string, w int) string {
	return s + strings.Repeat(" ", max(0, w-lipgloss.Width(s)))
}

func col2Width() int {
	if showEmoji {
		return col2W + flagW
	}
	return col2W
}

func gridRow(a, b, c string) string {
	return strings.TrimRight(fit(a, col1W)+" "+fit(b, col2Width())+" "+c, " ")
}

func col3W(ping, speed bool) int {
	w := epPingColW
	if ping {
		w += tunPingColW + lossColW
	}
	if speed {
		w += speedColW
	}
	return w
}

func protoName(run protoRun) string {
	name := strings.ToUpper(run.name)
	if outer == nil {
		return name
	}
	return name + " via " + strings.ToUpper(outer.run.name)
}

func i1Short() string {
	if genI1Label != "" {
		return "I1 " + genI1Label
	}
	switch awgI1 {
	case "":
		return "no I1"
	case i1Default:
		return "I1 iCloud"
	}
	return "I1 custom"
}

// The protocol-specific setting: junk for awg (the outer's under -through), the SNI for masque.
func protoParam(st conStyles, run protoRun) (label, value string) {
	if outer != nil {
		run = outer.run
	}
	switch {
	case run.isAWG():
		return "JUNK", fmt.Sprintf("jc=%d jmin=%d jmax=%d", awgJc, awgJmin, awgJmax) + st.faint.Render(headerDivider) + i1Short()
	case run.isMASQUE():
		return "SNI", masqueSNI
	}
	return "", ""
}

func header(st conStyles, run protoRun, ping bool, note string) string {
	divider := st.faint.Render(headerDivider)
	credit := st.accent.Bold(true).Render("warpscout") + divider +
		st.dim.Render("Made with ") + st.fail.Render("<3") + st.dim.Render(" by vernette") + divider +
		st.accent.Render(strings.TrimPrefix(projectURL, "https://"))
	paramLabel, param := protoParam(st, run)
	if note != "" {
		paramLabel += "  " + note
	}
	labels := []string{"PROTOCOL", paramLabel, ""}
	values := []string{st.title.Render(protoName(run)), param, ""}
	if ping {
		labels[2], values[2] = "TUNNEL PING TO", pingTargetLabel()
	}
	rows := []string{credit, "",
		gridRow(st.dim.Render(labels[0]), st.dim.Render(labels[1]), st.dim.Render(labels[2])),
		gridRow(values[0], values[1], values[2])}
	if outer != nil {
		rows = append(rows, "", st.dim.Render("THROUGH"), outer.endpoint)
	}
	return strings.Join(rows, "\n")
}

// Items that fit in w, the rest as "+N".
func truncList(items []string, w int) string {
	out := ""
	for i, it := range items {
		next := strings.TrimSpace(out + " " + it)
		rest := ""
		if i < len(items)-1 {
			rest = fmt.Sprintf(" +%d", len(items)-i-1)
		}
		if len(next)+len(rest) > w {
			return strings.TrimSpace(fmt.Sprintf("%s +%d", out, len(items)-i))
		}
		out = next
	}
	return out
}

// masque skips phase 1, so its ports are the ones that carried data.
func shownPorts(ph phaseResult, working []endpointResult) []int {
	if !ph.run.isMASQUE() {
		return slices.Sorted(slices.Values(ph.ports))
	}
	var ports []int
	for _, r := range working {
		if ap, err := netip.ParseAddrPort(r.endpoint); err == nil && !slices.Contains(ports, int(ap.Port())) {
			ports = append(ports, int(ap.Port()))
		}
	}
	slices.Sort(ports)
	return ports
}

func primaryBlocked(ph phaseResult) bool {
	return ph.portsSet == "" && !ph.run.isMASQUE() && !slices.ContainsFunc(ph.ports, func(p int) bool { return slices.Contains(primaryWarpPorts, p) })
}

func stats(st conStyles, ph phaseResult, working []endpointResult, w3 int) string {
	nodes := uniqueSorted(working, func(r endpointResult) string { return r.exit.colo })
	return statsGrid(st, w3, portsLabel(st, primaryBlocked(ph)),
		workingCell(st, len(working), len(ph.results)), nodesCell(st, nodes), portsCell(st, shownPorts(ph, working), ph.portsSet, w3))
}

func statsGrid(st conStyles, w3 int, portsHead, working, nodes, ports string) string {
	bar := func(s lipgloss.Style, w int) string { return s.Render(strings.Repeat("━", w)) }
	return gridRow(st.title.Render("WORKING"), st.title.Render("NODES"), portsHead) + "\n" +
		bar(st.ok, col1W) + " " + bar(st.accent, col2Width()) + " " + bar(st.violet, w3) + "\n" +
		gridRow(working, nodes, ports)
}

func portsLabel(st conStyles, blocked bool) string {
	if blocked {
		return st.title.Render("PORTS") + st.warn.Render("  primary blocked")
	}
	return st.title.Render("PORTS")
}

func workingCell(st conStyles, working, probed int) string {
	return st.ok.Bold(true).Render(strconv.Itoa(working)) + st.dim.Render(fmt.Sprintf(" / %d probed", probed))
}

func nodesCell(st conStyles, nodes []string) string {
	count := strconv.Itoa(len(nodes))
	return st.accent.Bold(true).Render(count) + st.dim.Render("  "+truncList(nodes, col2Width()-len(count)-2))
}

func portsCell(st conStyles, ports []int, set string, w3 int) string {
	var names []string
	for _, p := range ports {
		names = append(names, strconv.Itoa(p))
	}
	cell := st.violet.Bold(true).Render(truncList(names, w3))
	if set != "" {
		cell += st.dim.Render("  set by " + set)
	}
	return cell
}

func consolePicks(working []endpointResult) []endpointResult {
	var picks []endpointResult
	for _, p := range pools {
		picks = append(picks, nodePicks(subnetEndpoints(working, p))...)
	}
	sort.Slice(picks, func(i, j int) bool { return lessByLossRTT(picks[i], picks[j]) })
	return picks
}

func gridWidth(w3 int) int { return col1W + col2Width() + w3 + 2 }

func mbpsStr(mbps float64) string {
	if mbps <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.0f", mbps)
}

func lossStyle(st conStyles, loss float32) lipgloss.Style {
	switch {
	case loss == 0:
		return st.ok
	case loss < highLoss:
		return st.warn
	}
	return st.fail
}

func speedStyle(st conStyles, mbps float64) lipgloss.Style {
	if mbps > 0 && mbps < slowMbps {
		return st.warn
	}
	return lipgloss.Style{}
}

func metricHeads(ping, speed bool) string {
	h := fit("ENDPOINT PING", epPingColW)
	if ping {
		h += fit("TUNNEL PING", tunPingColW) + fit("LOSS", lossColW)
	}
	if speed {
		h += "Mbps"
	}
	return h
}

func metricCells(st conStyles, r endpointResult, ping, speed bool) string {
	m := fit(r.epPingStr(), epPingColW)
	if ping {
		m += fit(r.tunPingStr(), tunPingColW) + fit(lossStyle(st, r.loss).Render(r.lossStr()), lossColW)
	}
	if speed {
		m += speedStyle(st, r.speed).Render(mbpsStr(r.speed))
	}
	return m
}

func picksHead(st conStyles, locW int, ping, speed bool) string {
	return gridRow(st.dim.Render("ENDPOINT"),
		st.dim.Render(fit("NODE", nodeColW)+fit("LOCATION", locW)+"SEEN AS"),
		st.dim.Render(metricHeads(ping, speed))) + "\n" +
		st.faint.Render(strings.Repeat("─", gridWidth(col3W(ping, speed))))
}

func pickRow(st conStyles, r endpointResult, locW int, best, ping, speed bool) string {
	addr := st.title
	if best {
		addr = st.accent.Bold(true)
	}
	node := st.faint.Render("-")
	if r.exit != (metaResult{}) {
		node = st.title.Render(fit(exitColo(r.exit), nodeColW)) + st.dim.Render(fit(exitColoLocation(r.exit), locW)) + st.title.Render(exitRegion(r.exit))
	}
	return gridRow(addr.Render(r.endpoint), node, metricCells(st, r, ping, speed))
}

func writePicksTable(w io.Writer, st conStyles, working []endpointResult, ping bool) {
	speed := anySpeed(working)
	picks := consolePicks(working)
	locW := lipgloss.Width("LOCATION")
	for _, r := range picks {
		locW = max(locW, lipgloss.Width(exitColoLocation(r.exit)))
	}
	locW += colGap
	fmt.Fprintln(w)
	fmt.Fprintln(w, picksHead(st, locW, ping, speed))
	for i, r := range picks {
		fmt.Fprintln(w, pickRow(st, r, locW, i == 0, ping, speed))
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, centered(st.dim.Render(sortNote(ping)), gridWidth(col3W(ping, speed))))
}

func centered(s string, w int) string {
	return strings.Repeat(" ", max(0, (w-lipgloss.Width(s))/2)) + s
}

func uniqueSorted(working []endpointResult, key func(endpointResult) string) []string {
	seen := make(map[string]struct{})
	for _, r := range working {
		if v := key(r); v != "" {
			seen[v] = struct{}{}
		}
	}
	vals := make([]string, 0, len(seen))
	for v := range seen {
		vals = append(vals, v)
	}
	sort.Strings(vals)
	return vals
}

// Set from -sweep-ports (flags.go), for the reason bestBy is a global: a run that
// sweeps ports asks to compare them, so each ip:port keeps its own row instead of
// collapsing into the fastest port of its node.
var sweepingPorts bool

func pickKey(r endpointResult) string {
	if sweepingPorts {
		return r.endpoint
	}
	return exitColo(r.exit)
}

func nodePicks(working []endpointResult) []endpointResult {
	byNode := make(map[string][]endpointResult)
	for _, r := range working {
		byNode[pickKey(r)] = append(byNode[pickKey(r)], r)
	}
	picks := make([]endpointResult, 0, len(byNode))
	for _, group := range byNode {
		picks = append(picks, bestByPing(group))
	}
	sort.Slice(picks, func(i, j int) bool { return lessByLossRTT(picks[i], picks[j]) })
	return picks
}

func speedTargets(results []endpointResult) []endpointResult {
	working := workingSorted(results)
	seen := make(map[string]bool, len(pools))
	var out []endpointResult
	add := func(r endpointResult) {
		if !seen[r.endpoint] {
			seen[r.endpoint] = true
			out = append(out, r)
		}
	}
	for _, r := range consolePicks(working) {
		add(r)
	}
	for _, r := range nodePicks(working) {
		add(r)
	}
	sort.Slice(out, func(i, j int) bool { return lessByLossRTT(out[i], out[j]) })
	return out
}

func writeNodePicks(w io.Writer, working []endpointResult, ping, speed bool) {
	picks := nodePicks(working)
	fmt.Fprintf(w, "\n# Best endpoint per node (%s)\n", bestNote(ping))
	writeRows(w, picks, ping, speed)
}

type phaseResult struct {
	run      protoRun
	results  []endpointResult
	ports    []int
	portsSet string // the flag that fixed ports, empty when phase 1 found them
}

func writeToFile(path string, ph phaseResult, ping bool) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	writeFullReport(f, ph.results, ping)
	return nil
}
