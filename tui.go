package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type (
	stepMsg struct {
		label, summary string
		done, fail     bool
	}
	barBeginMsg struct {
		label string
		total int
		kind  barKind
	}
	portsMsg struct {
		ports []int
		set   string
	}
	probedMsg struct{}
	foundMsg  struct {
		exit, colo string
		result     endpointResult
		torn       bool
	}
	speedMsg struct {
		endpoint  string
		mbps      float64
		measuring bool
	}
	barEndMsg struct{ label, summary string }
	doneMsg   struct{}
)

type emitter func(tea.Msg)

type barKind int

const (
	barProbe barKind = iota
	barSweep
	barVerify
	barSpeed
)

var barTitles = map[barKind]string{
	barProbe:  "Probing ports",
	barSweep:  "Sweeping alternate ports",
	barVerify: "Verifying tunnels",
	barSpeed:  "Measuring speed",
}

var (
	plainNodes sync.Map
	plainOut   io.Writer = os.Stderr
	plainTotal atomic.Int64
	plainStep  atomic.Int64
	plainDone  atomic.Int64
)

func plainEmit(msg tea.Msg) {
	switch m := msg.(type) {
	case stepMsg:
		switch {
		case m.fail:
			fmt.Fprintln(plainOut, m.summary)
		case m.done:
			fmt.Fprintf(plainOut, "%s: %s\n", m.label, m.summary)
		default:
			fmt.Fprintln(plainOut, m.label+"...")
		}
	case barBeginMsg:
		plainTotal.Store(int64(m.total))
		plainStep.Store(int64(max(1, m.total/plainProgressSteps)))
		plainDone.Store(0)
		fmt.Fprintf(plainOut, "%s: %d...\n", m.label, m.total)
	case probedMsg:
		step, total := plainStep.Load(), plainTotal.Load()
		if step == 0 {
			return
		}
		if done := plainDone.Add(1); done%step == 0 && done < total {
			fmt.Fprintf(plainOut, "  %d/%d\n", done, total)
		}
	case foundMsg:
		if m.exit == "" || m.torn {
			return
		}
		if _, seen := plainNodes.LoadOrStore(m.exit+" "+m.colo, true); !seen {
			fmt.Fprintf(plainOut, "  node: %s %s (%s)\n", m.exit, m.colo, m.result.endpoint)
		}
	case speedMsg:
		if m.measuring {
			return
		}
		fmt.Fprintf(plainOut, "  %-22s %s\n", m.endpoint, speedStr(m.mbps))
	case barEndMsg:
		fmt.Fprintf(plainOut, "%s: %s\n", m.label, m.summary)
	}
}

const (
	plainProgressSteps = 10

	feedMax     = 12
	minListRows = 3
	listChrome  = 6
	nodeCellW   = 12
	nodeKeySep  = " › "
	// the longest location seen on real runs, so the live columns match the result's
	liveLocation = "Frankfurt-am-Main, DE"
)

type nodeStat struct {
	exit, colo string
	n          int
}

type scanModel struct {
	cancel   context.CancelFunc
	run      protoRun
	ping     bool
	speed    bool
	note     string
	quitHint string
	st       conStyles
	spin     spinner.Model

	width    int
	height   int
	barAt    time.Time
	lines    []string
	kind     barKind
	total    int
	done     int
	verified int
	ports    []int
	portsSet string
	feed     []endpointResult
	nodes    []nodeStat
	// the endpoint the speedtest phase is downloading through right now
	measuring string

	feedFull  bool
	nodesAll  bool
	dropLists bool
	finished  bool
}

func newScanModel(cancel context.CancelFunc, run protoRun, ping, speed bool, note string) scanModel {
	st := newConStyles(lipgloss.NewRenderer(os.Stderr))
	sp := spinner.New()
	sp.Spinner = scanSpinner
	sp.Style = st.violet
	return scanModel{
		cancel:   cancel,
		run:      run,
		ping:     ping,
		speed:    speed,
		note:     note,
		quitHint: "q to quit",
		st:       st,
		spin:     sp,
	}
}

func (m scanModel) Init() tea.Cmd { return m.spin.Tick }

func (m scanModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil

	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c", "esc":
			if m.cancel != nil {
				m.cancel()
			}
			m.finished = true
			return m, tea.Quit
		case "f":
			m.feedFull = !m.feedFull
			return m, nil
		case "n":
			m.nodesAll = !m.nodesAll
			return m, nil
		}

	case stepMsg:
		if msg.fail {
			m.lines = append(m.lines, m.st.fail.Render(glyphFail+" "+msg.summary))
		}
		return m, nil

	case portsMsg:
		m.ports, m.portsSet = msg.ports, msg.set
		return m, nil

	case barBeginMsg:
		m.kind, m.total, m.done, m.barAt = msg.kind, msg.total, 0, time.Now()
		m.spin.Style = m.barStyle()
		return m, nil

	case probedMsg:
		if m.total > 0 {
			m.done++
		}
		if m.kind == barVerify {
			m.verified++
		}
		return m, nil

	case foundMsg:
		if msg.torn {
			return m, nil
		}
		m.feed = insertSorted(m.feed, msg.result, lessByLossRTT)
		m.nodes = countNode(m.nodes, msg)
		return m, nil

	case speedMsg:
		m.measuring = ""
		if msg.measuring {
			m.measuring = msg.endpoint
			return m, nil
		}
		if i := slices.IndexFunc(m.feed, func(r endpointResult) bool { return r.endpoint == msg.endpoint }); i >= 0 {
			m.feed[i].speed = msg.mbps
		}
		return m, nil

	case barEndMsg:
		m.total, m.done = 0, 0
		return m, nil

	case doneMsg:
		m.finished = true
		return m, tea.Quit

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd
	}
	return m, nil
}

// The speedtest pass picks up the finished scan, so its screen continues the scan's.
func (m scanModel) seeded(ph phaseResult) scanModel {
	m.verified, m.ports, m.portsSet = len(ph.results), ph.ports, ph.portsSet
	m.feed = workingSorted(ph.results)
	for _, r := range m.feed {
		m.nodes = countNode(m.nodes, foundMsg{exit: exitRegion(r.exit), colo: exitColo(r.exit), result: r})
	}
	return m
}

func insertSorted[T any](list []T, v T, less func(a, b T) bool) []T {
	i := sort.Search(len(list), func(i int) bool { return less(v, list[i]) })
	list = append(list, v)
	copy(list[i+1:], list[i:])
	list[i] = v
	return list
}

func countNode(nodes []nodeStat, msg foundMsg) []nodeStat {
	if msg.exit == "" || msg.torn {
		return nodes
	}
	found := false
	for i := range nodes {
		if nodes[i].exit == msg.exit && nodes[i].colo == msg.colo {
			nodes[i].n++
			found = true
			break
		}
	}
	if !found {
		nodes = append(nodes, nodeStat{exit: msg.exit, colo: msg.colo, n: 1})
	}
	sort.SliceStable(nodes, func(i, j int) bool {
		if nodes[i].n != nodes[j].n {
			return nodes[i].n > nodes[j].n
		}
		if nodes[i].exit != nodes[j].exit {
			return nodes[i].exit < nodes[j].exit
		}
		return nodes[i].colo < nodes[j].colo
	})
	return nodes
}

func (m scanModel) barStyle() lipgloss.Style {
	switch m.kind {
	case barProbe, barSweep:
		return m.st.violet
	case barSpeed:
		return m.st.accent
	}
	return m.st.ok
}

func (m scanModel) gridW3() int { return col3W(m.ping, m.speed) }

func (m scanModel) liveStats() string {
	st := m.st
	pending := st.faint.Render("-")
	workingVal := pending
	if m.verified > 0 {
		workingVal = workingCell(st, len(m.feed), m.verified)
	}
	nodesVal := pending
	if nodes := uniqueSorted(m.feed, func(r endpointResult) string { return r.exit.colo }); len(nodes) > 0 {
		nodesVal = nodesCell(st, nodes)
	}
	head, portsVal := portsLabel(st, false), m.spin.View()+st.dim.Render(" probing")
	if m.ports != nil {
		head = portsLabel(st, primaryBlocked(phaseResult{run: m.run, ports: m.ports, portsSet: m.portsSet}))
		portsVal = portsCell(st, m.ports, m.portsSet, m.gridW3())
	}
	return statsGrid(st, m.gridW3(), head, workingVal, nodesVal, portsVal)
}

func (m scanModel) progressBar() string {
	st, w := m.st, gridWidth(m.gridW3())
	left := m.spin.View() + " " + st.title.Render(barTitles[m.kind])
	right := st.dim.Render(time.Since(m.barAt).Truncate(time.Second).String())
	if m.kind != barVerify {
		right = fmt.Sprintf("%d / %d", m.done, m.total) + st.faint.Render(headerDivider) + right
	}
	return phaseBar(st, w, left, right, m.done, m.total, m.barStyle())
}

func phaseBar(st conStyles, w int, left, right string, done, total int, fill lipgloss.Style) string {
	gap := strings.Repeat(" ", max(1, w-lipgloss.Width(left)-lipgloss.Width(right)))
	filled := w * done / total
	return left + gap + right + "\n" + fill.Render(strings.Repeat("━", filled)) + st.faint.Render(strings.Repeat("━", w-filled))
}

func (m scanModel) View() string {
	st := m.st
	failures := strings.Join(m.lines, "\n")
	if m.finished && m.dropLists {
		if failures == "" {
			return ""
		}
		return failures + "\n"
	}
	full := m.feedFull && len(m.feed) > 0 && !m.nodesAll
	var b strings.Builder
	if !full {
		b.WriteString(header(st, m.run, m.ping, m.note) + "\n\n" + m.liveStats() + "\n\n")
		if failures != "" {
			b.WriteString(failures + "\n")
		}
	}
	if m.total > 0 {
		b.WriteString(m.progressBar() + "\n")
	}
	rows := m.listRows(strings.Count(b.String(), "\n"))
	if m.nodesAll {
		b.WriteString("\n" + m.renderNodes(rows))
	} else {
		b.WriteString("\n" + m.renderFeed(rows))
	}
	if !m.finished {
		b.WriteString("\n" + centered(st.dim.Render(m.hint()), gridWidth(m.gridW3())) + "\n")
	}
	return b.String()
}

func since(start time.Time) string {
	if start.IsZero() {
		return ""
	}
	d := time.Since(start).Truncate(time.Second)
	if d < time.Second {
		return ""
	}
	return "  " + d.String()
}

func took(start time.Time) string {
	if e := since(start); e != "" {
		return " in" + e[1:]
	}
	return ""
}

func (m scanModel) hint() string {
	keys := m.quitHint
	if m.nodesAll {
		return keys + headerDivider + "n back to the feed"
	}
	if len(m.feed) > 0 {
		keys += headerDivider + "f full list"
	}
	if len(m.nodes) > 0 {
		keys += headerDivider + "n nodes"
	}
	return keys
}

func (m scanModel) listRows(used int) int {
	if m.height <= 0 {
		return feedMax
	}
	rows := max(minListRows, m.height-used-listChrome)
	if m.feedFull {
		return rows
	}
	return min(feedMax, rows)
}

func pad(s string, n int) string { return fmt.Sprintf("%-*s", n, s) }

func capped[T any](rows []T, n int) ([]T, int) {
	if len(rows) <= n {
		return rows, 0
	}
	return rows[:n], len(rows) - n
}

func (m scanModel) moreLine(extra int, keyHint string) string {
	if extra == 0 {
		return ""
	}
	line := m.st.dim.Render(fmt.Sprintf("+%d more", extra))
	if keyHint != "" {
		line += m.st.faint.Render(headerDivider) + m.st.dim.Render(keyHint)
	}
	return line + "\n"
}

// Every exit›colo pair with its count, three to a grid row.
func (m scanModel) renderNodes(limit int) string {
	st := m.st
	rows, extra := capped(m.nodes, limit*3)
	cell := func(n nodeStat) string {
		return fit(st.title.Render(n.exit+nodeKeySep+n.colo), nodeCellW) + strconv.Itoa(n.n)
	}
	var b strings.Builder
	b.WriteString(st.dim.Render("SEEN AS"+nodeKeySep+"NODE") + "\n" + st.faint.Render(strings.Repeat("─", gridWidth(m.gridW3()))) + "\n")
	for i := 0; i < len(rows); i += 3 {
		c := []string{"", "", ""}
		for j := 0; j < 3 && i+j < len(rows); j++ {
			c[j] = cell(rows[i+j])
		}
		b.WriteString(gridRow(c[0], c[1], c[2]) + "\n")
	}
	b.WriteString(m.moreLine(extra, ""))
	return b.String()
}

func (m scanModel) renderFeed(limit int) string {
	st := m.st
	locW := lipgloss.Width(liveLocation) + colGap + col2Width() - col2W
	var b strings.Builder
	b.WriteString(picksHead(st, locW, m.ping, m.speed) + "\n")
	if len(m.feed) == 0 {
		b.WriteString(st.faint.Render("nothing verified yet") + "\n")
		return b.String()
	}
	rows, extra := capped(m.feed, limit)
	for i, r := range rows {
		if r.endpoint == m.measuring {
			b.WriteString(fit(pickRow(st, r, locW, i == 0, m.ping, false), gridWidth(m.gridW3())-speedColW) + m.spin.View() + "\n")
			continue
		}
		b.WriteString(pickRow(st, r, locW, i == 0, m.ping, m.speed) + "\n")
	}
	keyHint := "f to show all"
	if m.feedFull {
		keyHint = ""
	}
	b.WriteString(m.moreLine(extra, keyHint))
	return b.String()
}
