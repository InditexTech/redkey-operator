// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"math"
	"strings"
	"testing"
	"time"
)

// sampleChaosLog has lines as the jobs of the workflow print them, in the order of the specs (the recovery of a
// window, then its limits): with the timestamp of GitHub, indented, and with the colors of Ginkgo in one of them.
func sampleChaosLog() string {
	lines := []string{
		"STEP: a scale-down to 3 primaries under faults @ 12/16/26 09:01:09.536",
		"RECOVERY a scale-down to 3 primaries: back 2m27.7s after the first fault, waited 500ms (Ready 0s)",
		"SOAK a scale-down to 3 primaries: 2 faults during it, done in 1m1s",
		"PROBE a scale-down to 3 primaries: window 1m1s, 616 writes acknowledged, 312 failed",
		"LIMITS a scale-down to 3 primaries: gap 19.8s of 25s, failed 33.62 % of 50.00 %, streak 286 of 6",
		"LIMITS WARNING: the client probe saw too much during a scale-down to 3 primaries (2 faults): ...",
		"SOAK round 5 done in 1m22s: 33 faults so far",
		"STEP: a scale-down to 4 primaries under faults @ 12/16/26 09:05:12.000",
		"RECOVERY a scale-down to 4 primaries: waited 2s (Ready 0s)",
		"SOAK a scale-down to 4 primaries: 0 faults during it, done in 20s",
		"LIMITS a scale-down to 4 primaries: gap 200ms of 25s, failed 1.59 % of 50.00 %, streak 2 of 6",
		"STEP: deleting redis-cluster-0 (a primary)",
		"RECOVERY a primary redis-cluster-0: back 55.9s after the first fault, waited 41.9s (Ready 38s)",
		"REDUNDANCY a primary redis-cluster-0: 52.3s from the first fault until every replica was linked again",
		"LIMITS a primary redis-cluster-0: gap 5.1s of 15s, failed 3 of 10, streak 1 of 6",
		"STEP: adding replicas",
		"RECOVERY the primary of ordinal 0 deleted while replicas are added: waited 18s (Ready 1s)",
		"LIMITS replicas added with the primary of ordinal 0 deleted: gap 1s of 3s, failed 1 of 4, streak 1 of 2",
		"STEP: deleting redis-cluster-2 (a primary)",
		"LIMITS a primary redis-cluster-2: gap 3m26.2s of 25s, failed 14 of 10, streak 1 of 6",
		"RECOVERY a primary redis-cluster-2: waited 3.5s (Ready 2s)",
		"SOAK round 6 done in 2m: 40 faults so far",
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString("2026-12-16T09:00:48.351Z   " + l + "\n")
	}
	b.WriteString("\x1b[1m  LIMITS the whole soak: gap 17.3s of 25s, failed 11.20 % of 30.00 %, streak 6 of 6\x1b[0m\n")
	return b.String()
}

func readSample(t *testing.T) *LogSummary {
	t.Helper()
	var s LogSummary
	if err := s.ReadChaosLog(strings.NewReader(sampleChaosLog())); err != nil {
		t.Fatal(err)
	}
	return &s
}

func TestReadChaosLogParsesTheLimitsOfEveryWindow(t *testing.T) {
	s := readSample(t)

	if len(s.Windows) != 6 {
		t.Fatalf("got %d windows, want the 6 LIMITS lines (the WARNING line is not one): %+v", len(s.Windows), s.Windows)
	}
	first := s.Windows[0]
	if first.Kind != "a scale-down to N primaries" || first.Faults != 2 || !first.FaultsKnown {
		t.Errorf("the kind is normalized and the faults come from the SOAK line before it, got %+v", first)
	}
	if math.Abs(first.Gap-19.8/25) > 1e-9 || math.Abs(first.Failed-33.62/50) > 1e-9 || first.Streak != 286.0/6 {
		t.Errorf("usage of the limits wrong: %+v", first)
	}
	if second := s.Windows[1]; second.Faults != 0 || !second.FaultsKnown {
		t.Errorf("a window that the log says had no faults has none, got %+v", second)
	}
	counted := s.Windows[2]
	if counted.Kind != "a primary <pod>" || math.Abs(counted.Failed-0.3) > 1e-9 || counted.FaultsKnown {
		t.Errorf("the failed writes of a counted limit are failed/limit, and a spec's faults are not known, got %+v", counted)
	}
	if got := s.Windows[4].Gap; math.Abs(got-206.2/25) > 1e-9 {
		t.Errorf("a gap in minutes and seconds is read, got %v", got)
	}
	if soak := s.Windows[5]; soak.Kind != "the whole soak" || soak.Streak != 1 {
		t.Errorf("ANSI colors and an at-the-limit usage must be read, got %+v", soak)
	}
}

// A spec asks for its limits with another description than the one it waits for the recovery with, and the two
// tables could not be put side by side: the limits of a window take the name of the recovery that precedes them.
func TestReadChaosLogNamesAWindowAfterItsRecovery(t *testing.T) {
	s := readSample(t)

	if got := s.Windows[3].Kind; got != "the primary of ordinal 0 deleted while replicas are added" {
		t.Errorf("the window of the replicas must carry the name of its recovery, got %q", got)
	}
	if got := s.Windows[4].Kind; got != "a primary <pod>" {
		t.Errorf("limits with no recovery of their own before them keep their name, got %q", got)
	}
	if got := s.Windows[5].Kind; got != "the whole soak" {
		t.Errorf("the whole soak is never paired with the recovery of the last window, got %q", got)
	}
}

func TestReadChaosLogParsesTheRecoveries(t *testing.T) {
	s := readSample(t)

	if len(s.Recoveries) != 5 {
		t.Fatalf("got %d recoveries, want 5: %+v", len(s.Recoveries), s.Recoveries)
	}
	primary := s.Recoveries[2]
	if primary.Kind != "a primary <pod>" || !primary.HasBack || primary.Back != 55900*time.Millisecond ||
		primary.Waited != 41900*time.Millisecond {
		t.Errorf("got %+v", primary)
	}
	if !primary.HasExposure || primary.Redundancy != 52300*time.Millisecond {
		t.Errorf("the REDUNDANCY line is attached to the RECOVERY before it, got %+v", primary)
	}
	if last := s.Recoveries[4]; last.HasBack || last.HasExposure {
		t.Errorf("a window with no fault has no time since it and one with no replicas no exposure, got %+v", last)
	}
}

func TestUsageTableCountsTheWindowsOverTheirLimits(t *testing.T) {
	table := readSample(t).UsageTable(0.7)

	// The scale-down of the first window used 4 767 % of the streak limit: it is over, and over 70 %.
	if !strings.Contains(table, "| a scale-down to N primaries | 2 | 79 % | 67 % | 4767 % | 1 | 1 | 2 |") {
		t.Errorf("the scale-down row is wrong:\n%s", table)
	}
	if !strings.Contains(table, "| the whole soak | 1 | 69 % | 37 % | 100 % | 1 | 0 | - |") {
		t.Errorf("a window at 100 %% of a limit is over 70 %% and not over its limit, and has no known faults:\n%s", table)
	}
	if first := strings.Split(table, "\n")[2]; !strings.HasPrefix(first, "| a scale-down") {
		t.Errorf("the kind with the worst window comes first, got %q", first)
	}
}

func TestOverTableListsOnlyTheWindowsOverTheirLimits(t *testing.T) {
	table := readSample(t).OverTable()

	if !strings.Contains(table, "| a scale-down to N primaries | 2 |") ||
		!strings.Contains(table, "| a primary <pod> | - |") {
		t.Errorf("the two windows over a limit must be listed, with their faults or a dash:\n%s", table)
	}
	if strings.Contains(table, "the whole soak") {
		t.Errorf("a window at its limit is not over it:\n%s", table)
	}
	var none LogSummary
	if got := none.OverTable(); !strings.Contains(got, "No window used more than its limit") {
		t.Errorf("got %q", got)
	}
}

func TestRecoveryTable(t *testing.T) {
	table := readSample(t).RecoveryTable()

	want := "| a primary <pod> | 2 | 55.9 / 55.9 / 55.9 s | 3.5 / 41.9 / 41.9 s | 52.3 / 52.3 / 52.3 s |"
	if !strings.Contains(table, want) {
		t.Errorf("the median, the p95 and the maximum of each series are wrong:\n%s", table)
	}
}

func TestPercentile(t *testing.T) {
	values := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	for p, want := range map[float64]float64{50: 50, 95: 100, 100: 100, 10: 10} {
		if got := Percentile(values, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if Percentile(nil, 50) != 0 {
		t.Error("no values, no percentile")
	}
	if values[0] != 10 || values[9] != 100 {
		t.Error("the input must not be reordered")
	}
}

func TestHotTableListsTheWindowsOverTheHotFractionOfALimit(t *testing.T) {
	s := readSample(t)
	hot := s.HotTable(0.7)
	if strings.Count(hot, "\n") != 2+3 || !strings.Contains(hot, "| the whole soak | - | 69 % | 37 % | 100 % |") {
		t.Fatalf("hot windows:\n%s\nwant the two over their limit and the soak that used all of its streak", hot)
	}
	if strings.Contains(s.OverTable(), "the whole soak") {
		t.Fatal("a window that used all of a limit, and not more, is over it")
	}
}

func TestAnomalyTableCutsALongMessageInTheMiddle(t *testing.T) {
	msg := "Rebalance failed during scale up: " + strings.Repeat("redis-cli output ", 40) +
		"*** clusterManagerAtomicMoveSlots: reply error"
	s := LogSummary{Anomalies: []Anomaly{{Source: "robin", Kind: "ERROR", Count: 1, Msg: msg}}}
	table := s.AnomalyTable()
	if !strings.Contains(table, "| Rebalance failed during scale up: ") ||
		!strings.Contains(table, " … ") || !strings.Contains(table, "clusterManagerAtomicMoveSlots: reply error |") {
		t.Fatalf("table:\n%s\nwant the start and the end of the message", table)
	}
}
