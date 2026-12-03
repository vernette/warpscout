package main

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

func TestScanModelFeed(t *testing.T) {
	var m tea.Model = newScanModel(nil, protoRun{}, false, false, "")

	step := func(msg tea.Msg) { m, _ = m.Update(msg) }

	step(barBeginMsg{label: "Phase 2", total: 3})
	step(foundMsg{result: endpointResult{endpoint: "a:2408", epPing: 50 * time.Millisecond}})
	step(foundMsg{result: endpointResult{endpoint: "b:2408", epPing: 20 * time.Millisecond}})
	step(foundMsg{result: endpointResult{endpoint: "c:2408", epPing: 0}})
	step(foundMsg{result: endpointResult{endpoint: "d:2408", epPing: 20 * time.Millisecond}})
	step(probedMsg{})
	step(probedMsg{})
	step(probedMsg{})

	sm := m.(scanModel)
	var got []string
	for _, r := range sm.feed {
		got = append(got, r.endpoint)
	}
	want := []string{"b:2408", "d:2408", "a:2408", "c:2408"}
	if !slices.Equal(got, want) {
		t.Errorf("feed order = %v, want %v (by ping, then endpoint, unknown last)", got, want)
	}
	if sm.done != 3 {
		t.Errorf("probed = %d, want 3", sm.done)
	}
	if sm.finished {
		t.Error("model finished before doneMsg")
	}

	step(doneMsg{})
	if !m.(scanModel).finished {
		t.Error("doneMsg should mark the model finished")
	}
}

func TestScanModelFitsWindow(t *testing.T) {
	var m tea.Model = newScanModel(nil, protoRun{}, false, false, "")
	m, _ = m.Update(tea.WindowSizeMsg{Width: 60, Height: 26})
	m, _ = m.Update(barBeginMsg{label: "Phase 2", total: 200})
	for i := 0; i < 200; i++ {
		ep, exit, colo := fmt.Sprintf("1.2.3.%d:2408", i), fmt.Sprintf("C%d", i%9), fmt.Sprintf("N%d", i%9)
		m, _ = m.Update(foundMsg{exit: exit, colo: colo, result: endpointResult{endpoint: ep, epPing: time.Duration(i) * time.Millisecond, exit: metaResult{loc: exit, colo: colo}}})
	}

	lines := strings.Count(m.(scanModel).View(), "\n")
	if lines > 26 {
		t.Errorf("view = %d lines, want <= 26 (window height)", lines)
	}
	if lines < 20 {
		t.Errorf("view = %d lines, wastes a 26-line window", lines)
	}

	m, _ = m.Update(tea.WindowSizeMsg{Width: 60, Height: 60})
	if rows := strings.Count(m.(scanModel).View(), ":2408"); rows != feedMax {
		t.Errorf("feed = %d rows in a tall window, want the %d cap", rows, feedMax)
	}
}

func TestScanModelExpandFeed(t *testing.T) {
	var m tea.Model = newScanModel(nil, protoRun{}, false, false, "")
	m, _ = m.Update(tea.WindowSizeMsg{Width: 70, Height: 29})
	m, _ = m.Update(stepMsg{done: true, label: "Phase 1", summary: "2408"})
	m, _ = m.Update(barBeginMsg{label: "Phase 2", total: 200})
	for i := 0; i < 60; i++ {
		m, _ = m.Update(foundMsg{exit: "DE", colo: "FRA", result: endpointResult{endpoint: fmt.Sprintf("1.2.3.%d:2408", i), epPing: time.Duration(i) * time.Millisecond, exit: metaResult{loc: "DE", colo: "FRA"}}})
	}

	before := strings.Count(m.(scanModel).View(), "\n")
	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'f'}})
	v := m.(scanModel).View()

	if strings.Contains(v, "NODES") || strings.Contains(v, "Phase 1") {
		t.Error("f should leave the feed alone on screen")
	}
	if rows := strings.Count(v, ":2408"); rows <= 9 {
		t.Errorf("feed = %d rows after f, want more than the 9 it had", rows)
	}
	if lines := strings.Count(v, "\n"); lines > 29 || lines != before {
		t.Errorf("view = %d lines after f, want %d (window height)", lines, before)
	}
}

func TestScanModelDropsFeedOnDone(t *testing.T) {
	sm := newScanModel(nil, protoRun{}, false, false, "")
	sm.dropLists = true
	var m tea.Model = sm
	m, _ = m.Update(tea.WindowSizeMsg{Width: 70, Height: 30})
	m, _ = m.Update(foundMsg{exit: "DE", colo: "FRA", result: endpointResult{endpoint: "1.2.3.4:2408", exit: metaResult{loc: "DE", colo: "FRA"}}})
	m, _ = m.Update(barEndMsg{label: "Phase 2", summary: "done"})
	m, _ = m.Update(doneMsg{})

	if v := m.(scanModel).View(); v != "" {
		t.Errorf("view = %q, want it cleared for the report that repeats it", v)
	}

	m, _ = m.Update(stepMsg{fail: true, summary: "no reachable WARP port"})
	if v := m.(scanModel).View(); !strings.Contains(v, "no reachable WARP port") {
		t.Errorf("view = %q, want the failure kept", v)
	}
}

func TestScanModelHidesTorn(t *testing.T) {
	var m tea.Model = newScanModel(nil, protoRun{}, false, false, "")
	m, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m, _ = m.Update(barBeginMsg{label: "Phase 2", total: 10, kind: barVerify})
	m, _ = m.Update(foundMsg{exit: "DE", colo: "FRA", result: endpointResult{endpoint: "a:2408", exit: metaResult{loc: "DE", colo: "FRA"}}})
	m, _ = m.Update(foundMsg{exit: "NL", colo: "AMS", torn: true, result: endpointResult{endpoint: "c:2408", exit: metaResult{loc: "NL", colo: "AMS"}}})

	v := m.(scanModel).View()
	if !strings.Contains(v, "a:2408") || strings.Contains(v, "c:2408") {
		t.Errorf("view = %q, want the working endpoint and not the torn one", v)
	}

	m, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}})
	v = m.(scanModel).View()
	if !strings.Contains(v, "DE › FRA") || strings.Contains(v, "a:2408") {
		t.Errorf("view = %q, want n to swap the feed for the node pairs", v)
	}
}

func TestScanModelElapsed(t *testing.T) {
	if got := took(time.Now().Add(-92 * time.Second)); got != " in 1m32s" {
		t.Errorf("took() = %q", got)
	}
	if got := took(time.Time{}); got != "" {
		t.Errorf("took(zero) = %q, want empty", got)
	}
	if got := since(time.Now()); got != "" {
		t.Errorf("since(now) = %q, want empty under a second", got)
	}

	var m tea.Model = newScanModel(nil, protoRun{}, false, false, "")
	m, _ = m.Update(barBeginMsg{label: "Speedtest", total: 10, kind: barSpeed})
	sm := m.(scanModel)
	sm.barAt = time.Now().Add(-time.Minute)
	if v := sm.View(); !strings.Contains(v, "0 / 10") || !strings.Contains(v, "1m0s") {
		t.Errorf("view = %q, want the bar's count and elapsed time", v)
	}

	m, _ = m.Update(barBeginMsg{label: "Phase 2", total: 10, kind: barVerify})
	if v := m.(scanModel).View(); strings.Contains(v, "0 / 10") {
		t.Errorf("view = %q, want no count on the verify bar, WORKING carries it", v)
	}
}

func TestPlainProgress(t *testing.T) {
	var buf bytes.Buffer
	plainOut = &buf
	defer func() { plainOut = os.Stderr }()

	plainEmit(probedMsg{})
	plainEmit(barBeginMsg{label: "Phase 2", total: 25})
	for i := 0; i < 25; i++ {
		plainEmit(probedMsg{})
	}
	plainEmit(barEndMsg{label: "Phase 2", summary: "20 working"})

	want := "Phase 2: 25...\n  2/25\n  4/25\n  6/25\n  8/25\n  10/25\n  12/25\n  14/25\n  16/25\n  18/25\n  20/25\n  22/25\n  24/25\nPhase 2: 20 working\n"
	if buf.String() != want {
		t.Errorf("plain output =\n%q\nwant\n%q", buf.String(), want)
	}
}

func TestScanModelNodes(t *testing.T) {
	var m tea.Model = newScanModel(nil, protoRun{}, false, false, "")

	step := func(msg tea.Msg) { m, _ = m.Update(msg) }

	step(foundMsg{exit: "DE", colo: "FRA", result: endpointResult{endpoint: "a:2408", exit: metaResult{loc: "DE", colo: "FRA"}}})
	step(foundMsg{exit: "RU", colo: "DME", result: endpointResult{endpoint: "b:2408", exit: metaResult{loc: "RU", colo: "DME"}}})
	step(foundMsg{exit: "RU", colo: "DME", result: endpointResult{endpoint: "c:2408", exit: metaResult{loc: "RU", colo: "DME"}}})
	step(foundMsg{exit: "NL", colo: "AMS", torn: true, result: endpointResult{endpoint: "d:2408", exit: metaResult{loc: "NL", colo: "AMS"}}})
	step(foundMsg{result: endpointResult{endpoint: "e:2408"}})

	nodes := m.(scanModel).nodes
	want := []nodeStat{{"RU", "DME", 2}, {"DE", "FRA", 1}}
	if len(nodes) != len(want) {
		t.Fatalf("nodes = %v, want %v", nodes, want)
	}
	for i := range want {
		if nodes[i] != want[i] {
			t.Errorf("nodes[%d] = %v, want %v", i, nodes[i], want[i])
		}
	}
}

func TestScanModelSpeedInPlace(t *testing.T) {
	ph := phaseResult{results: []endpointResult{
		{endpoint: "a:2408", ok: true, durable: true, epPing: 10 * time.Millisecond, exit: metaResult{loc: "DE", colo: "FRA"}},
		{endpoint: "b:2408", ok: true, durable: true, epPing: 20 * time.Millisecond, exit: metaResult{loc: "SE", colo: "ARN"}},
		{endpoint: "c:2408"},
	}}
	var m tea.Model = newScanModel(nil, protoRun{}, false, true, "").seeded(ph)
	m, _ = m.Update(barBeginMsg{total: 2, kind: barSpeed})
	m, _ = m.Update(speedMsg{endpoint: "b:2408", measuring: true})
	if sm := m.(scanModel); sm.measuring != "b:2408" || len(sm.feed) != 2 || sm.verified != 3 {
		t.Fatalf("measuring = %q, feed = %d, verified = %d; want b:2408, 2, 3", sm.measuring, len(sm.feed), sm.verified)
	}
	m, _ = m.Update(speedMsg{endpoint: "b:2408", mbps: 90})

	sm := m.(scanModel)
	if sm.measuring != "" || sm.feed[1].speed != 90 || sm.feed[0].endpoint != "a:2408" {
		t.Errorf("feed = %+v, want b:2408 filled in place at 90 and a:2408 still first", sm.feed)
	}
}
