// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The log of a chaos job says, for every window, how much of each client limit it used (LIMITS) and how long the
// recovery took (RECOVERY and REDUNDANCY). Calibrating the limits and bounding the recoveries is reading those
// lines of several runs per kind of window; this does it as a command (see test/chaos/hack/chaoslog) and not by
// hand (redkey-operator#160 and #161).

var (
	ansiCode   = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	jobStamp   = regexp.MustCompile(`^\d{4}-\d\d-\d\dT[\d:.]+Z `)
	limitsLine = regexp.MustCompile(`^LIMITS (.+?): gap (\S+) of (\S+), ` +
		`failed ([\d.]+)(?: %)? of ([\d.]+)(?: %)?, streak (\d+) of (\d+)$`)
	soakFaults  = regexp.MustCompile(`^SOAK (.+?): (\d+) faults during it, done in `)
	recoveryRe  = regexp.MustCompile(`^RECOVERY (.+?): (?:back (\S+) after the first fault, )?waited (\S+) \(`)
	redundancy  = regexp.MustCompile(`^REDUNDANCY (.+?): (\S+) from the first fault`)
	anomalyRe   = regexp.MustCompile(`^ANOMALY (\S+) (.+?) x(\d+): (.*)$`)
	podName     = regexp.MustCompile(`redis-cluster-\d+`)
	primaryName = regexp.MustCompile(`\b\d+ primaries\b`)
	replicaName = regexp.MustCompile(`\b\d+ replicas per primary\b`)
)

// WindowKind normalizes the description of a window so that the windows of the same kind are grouped: the pod
// names and the numbers of primaries and of replicas are replaced.
func WindowKind(what string) string {
	what = podName.ReplaceAllString(what, "<pod>")
	what = primaryName.ReplaceAllString(what, "N primaries")
	return replicaName.ReplaceAllString(what, "N replicas per primary")
}

// WindowUsage is how much of each limit a window used, as a fraction of the limit (1 is all of it), and the number
// of faults injected in it when the log says so (FaultsKnown): only the soaks print it, and in a spec on its own a
// window with no number is not a window with no faults.
type WindowUsage struct {
	Kind        string
	Faults      int
	FaultsKnown bool
	Gap         float64
	Failed      float64
	Streak      float64
}

// Worst is the largest of the three usages.
func (w WindowUsage) Worst() float64 { return math.Max(w.Gap, math.Max(w.Failed, w.Streak)) }

// RecoverySample is one RECOVERY line, with the REDUNDANCY line that follows it when there is one.
type RecoverySample struct {
	Kind        string
	Back        time.Duration
	Waited      time.Duration
	Redundancy  time.Duration
	HasBack     bool
	HasExposure bool
}

// LogSummary is what was read from the logs of one or more jobs.
type LogSummary struct {
	Windows    []WindowUsage
	Recoveries []RecoverySample
	// Anomalies are the ANOMALY lines, one per spec and kind (see Anomaly).
	Anomalies []Anomaly
}

// ReadChaosLog adds to the summary what the log of a chaos job says. Lines that are not of interest are skipped,
// and the timestamps that GitHub puts before each line and the colors of Ginkgo are ignored.
func (s *LogSummary) ReadChaosLog(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	faultsOf := map[string]int{}
	// recovered is the window of the RECOVERY line that nothing has used yet. A spec asks for its limits with
	// another description than the one it waits for the recovery with ("replicas added with the primary of ordinal
	// 0 deleted" and "the primary of ordinal 0 deleted while replicas are added"), but the limits of a window are
	// always checked right after its recovery, so the two are the same window and take the name of the recovery.
	// It is dropped by anything that starts a window, so a LIMITS line is never paired with a window before it.
	recovered := ""
	for sc.Scan() {
		line := strings.TrimSpace(jobStamp.ReplaceAllString(ansiCode.ReplaceAllString(sc.Text(), ""), ""))
		switch {
		case strings.HasPrefix(line, "STEP:"):
			recovered = ""
		case strings.HasPrefix(line, "SOAK "):
			if m := soakFaults.FindStringSubmatch(line); m != nil {
				faultsOf[m[1]], _ = strconv.Atoi(m[2])
			} else {
				recovered = ""
			}
		case strings.HasPrefix(line, "LIMITS "):
			if w, ok := parseLimitsLine(line); ok {
				w.Faults, w.FaultsKnown = faultsOf[w.Kind], hasKey(faultsOf, w.Kind)
				if recovered != "" {
					w.Kind = recovered
				}
				recovered = ""
				w.Kind = WindowKind(w.Kind)
				s.Windows = append(s.Windows, w)
			}
		case strings.HasPrefix(line, "RECOVERY "):
			if m := recoveryRe.FindStringSubmatch(line); m != nil {
				sample := RecoverySample{Kind: WindowKind(m[1])}
				sample.Back, sample.HasBack = parseOptionalDuration(m[2])
				sample.Waited, _ = parseOptionalDuration(m[3])
				s.Recoveries = append(s.Recoveries, sample)
				recovered = m[1]
			}
		case strings.HasPrefix(line, "ANOMALY "):
			if m := anomalyRe.FindStringSubmatch(line); m != nil {
				n, _ := strconv.Atoi(m[3])
				s.Anomalies = append(s.Anomalies, Anomaly{Source: m[1], Kind: m[2], Count: n, Msg: m[4]})
			}
		case strings.HasPrefix(line, "REDUNDANCY "):
			if m := redundancy.FindStringSubmatch(line); m != nil && len(s.Recoveries) > 0 {
				last := &s.Recoveries[len(s.Recoveries)-1]
				if last.Kind == WindowKind(m[1]) {
					last.Redundancy, last.HasExposure = parseOptionalDuration(m[2])
				}
			}
		}
	}
	return sc.Err()
}

func hasKey(m map[string]int, key string) bool {
	_, ok := m[key]
	return ok
}

// parseLimitsLine reads "LIMITS <what>: gap 5.1s of 15s, failed 3 of 10, streak 1 of 6" and its variant with the
// failed writes as a fraction ("failed 14.52 % of 50.00 %"). The kind of the window is left as written so that the
// faults of the window can be looked up with it.
func parseLimitsLine(line string) (WindowUsage, bool) {
	m := limitsLine.FindStringSubmatch(line)
	if m == nil {
		return WindowUsage{}, false
	}
	gap, ok1 := parseOptionalDuration(m[2])
	gapLimit, ok2 := parseOptionalDuration(m[3])
	failed, err1 := strconv.ParseFloat(m[4], 64)
	failedLimit, err2 := strconv.ParseFloat(m[5], 64)
	streak, err3 := strconv.ParseFloat(m[6], 64)
	streakLimit, err4 := strconv.ParseFloat(m[7], 64)
	if !ok1 || !ok2 || err1 != nil || err2 != nil || err3 != nil || err4 != nil {
		return WindowUsage{}, false
	}
	return WindowUsage{
		Kind:   m[1],
		Gap:    fraction(gap.Seconds(), gapLimit.Seconds()),
		Failed: fraction(failed, failedLimit),
		Streak: fraction(streak, streakLimit),
	}, true
}

// fraction is used/limit; with no limit, nothing used is 0 and anything used is infinite.
func fraction(used, limit float64) float64 {
	if limit <= 0 {
		if used <= 0 {
			return 0
		}
		return math.Inf(1)
	}
	return used / limit
}

func parseOptionalDuration(s string) (time.Duration, bool) {
	if s == "" {
		return 0, false
	}
	d, err := time.ParseDuration(s)
	return d, err == nil
}

type kindUsage struct {
	kind                string
	n, hot, over        int
	gap, failed, streak float64
	maxFaults           int
	faultsKnown         bool
}

// UsageTable returns, for every kind of window, how many there were, the worst usage of each limit, and how many
// used more than hot of a limit and more than all of it. The kinds with the worst window first.
func (s *LogSummary) UsageTable(hot float64) string {
	byKind := map[string]*kindUsage{}
	for _, w := range s.Windows {
		k := byKind[w.Kind]
		if k == nil {
			k = &kindUsage{kind: w.Kind}
			byKind[w.Kind] = k
		}
		k.n++
		k.gap, k.failed, k.streak = math.Max(k.gap, w.Gap), math.Max(k.failed, w.Failed), math.Max(k.streak, w.Streak)
		if w.Worst() > hot {
			k.hot++
		}
		if w.Worst() > 1 {
			k.over++
		}
		if w.FaultsKnown {
			k.maxFaults, k.faultsKnown = max(k.maxFaults, w.Faults), true
		}
	}
	kinds := make([]*kindUsage, 0, len(byKind))
	for _, k := range byKind {
		kinds = append(kinds, k)
	}
	sort.Slice(kinds, func(i, j int) bool {
		wi, wj := math.Max(kinds[i].gap, math.Max(kinds[i].failed, kinds[i].streak)),
			math.Max(kinds[j].gap, math.Max(kinds[j].failed, kinds[j].streak))
		if wi != wj {
			return wi > wj
		}
		return kinds[i].kind < kinds[j].kind
	})

	var b strings.Builder
	fmt.Fprintf(&b, "| Window | n | gap | failed | streak | > %.0f %% | > 100 %% | most faults |\n", 100*hot)
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, k := range kinds {
		fmt.Fprintf(&b, "| %s | %d | %s | %s | %s | %d | %d | %s |\n",
			k.kind, k.n, percent(k.gap), percent(k.failed), percent(k.streak), k.hot, k.over,
			faultsCell(k.maxFaults, k.faultsKnown))
	}
	return b.String()
}

// OverTable lists the windows that used more than all of a limit, with their faults.
func (s *LogSummary) OverTable() string {
	return s.windowsAbove(1, "No window used more than its limit.\n")
}

// HotTable lists the windows that used more than hot of a limit, with their faults: those that the next change of
// timing could take over it.
func (s *LogSummary) HotTable(hot float64) string {
	return s.windowsAbove(hot, fmt.Sprintf("No window used more than %s of a limit.\n", percent(hot)))
}

func (s *LogSummary) windowsAbove(fraction float64, none string) string {
	var over []WindowUsage
	for _, w := range s.Windows {
		if w.Worst() > fraction {
			over = append(over, w)
		}
	}
	sort.SliceStable(over, func(i, j int) bool { return over[i].Worst() > over[j].Worst() })
	if len(over) == 0 {
		return none
	}
	var b strings.Builder
	b.WriteString("| Window | faults | gap | failed | streak |\n| --- | ---: | ---: | ---: | ---: |\n")
	for _, w := range over {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n",
			w.Kind, faultsCell(w.Faults, w.FaultsKnown), percent(w.Gap), percent(w.Failed), percent(w.Streak))
	}
	return b.String()
}

func percent(f float64) string {
	if math.IsInf(f, 1) {
		return "inf"
	}
	return fmt.Sprintf("%.0f %%", 100*f)
}

// faultsCell is the number of faults of a window, or "-" when the log does not say (see WindowUsage).
func faultsCell(faults int, known bool) string {
	if !known {
		return "-"
	}
	return strconv.Itoa(faults)
}

// RecoveryTable returns, for every kind of window, the median, the 95th percentile and the maximum of the time
// until the cluster was back since the first fault, of what the spec waited, and of the exposure of a shard
// without a linked replica (an upper bound, see RecoveryLine).
func (s *LogSummary) RecoveryTable() string {
	type series struct{ back, waited, exposure []float64 }
	byKind := map[string]*series{}
	for _, r := range s.Recoveries {
		sr := byKind[r.Kind]
		if sr == nil {
			sr = &series{}
			byKind[r.Kind] = sr
		}
		if r.HasBack {
			sr.back = append(sr.back, r.Back.Seconds())
		}
		sr.waited = append(sr.waited, r.Waited.Seconds())
		if r.HasExposure {
			sr.exposure = append(sr.exposure, r.Redundancy.Seconds())
		}
	}
	kinds := make([]string, 0, len(byKind))
	for k := range byKind {
		kinds = append(kinds, k)
	}
	sort.Slice(kinds, func(i, j int) bool {
		pi, pj := Percentile(byKind[kinds[i]].back, 95), Percentile(byKind[kinds[j]].back, 95)
		if pi != pj {
			return pi > pj
		}
		return kinds[i] < kinds[j]
	})

	var b strings.Builder
	b.WriteString("| Window | n | back (median / p95 / max) | waited (median / p95 / max) |" +
		" exposure (median / p95 / max) |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: |\n")
	for _, k := range kinds {
		sr := byKind[k]
		fmt.Fprintf(&b, "| %s | %d | %s | %s | %s |\n",
			k, len(sr.waited), triple(sr.back), triple(sr.waited), triple(sr.exposure))
	}
	return b.String()
}

// Percentile returns the nearest-rank percentile (0 to 100) of the values, or 0 when there are none.
func Percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	return sorted[min(max(rank, 1), len(sorted))-1]
}

func triple(values []float64) string {
	if len(values) == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f / %.1f / %.1f s", Percentile(values, 50), Percentile(values, 95), Percentile(values, 100))
}

// AnomalyTable groups the ANOMALY lines by source, kind and message: how many times it happened and in how many
// specs. The errors and the crashes first, then the most frequent.
func (s *LogSummary) AnomalyTable() string {
	type group struct {
		Anomaly
		specs int
	}
	byKey := map[[3]string]*group{}
	for _, a := range s.Anomalies {
		key := [3]string{a.Source, a.Kind, a.Msg}
		g := byKey[key]
		if g == nil {
			g = &group{Anomaly: Anomaly{Source: a.Source, Kind: a.Kind, Msg: a.Msg}}
			byKey[key] = g
		}
		g.Count += a.Count
		g.specs++
	}
	if len(byKey) == 0 {
		return "No anomaly in the logs of Robin and Redis.\n"
	}
	groups := make([]*group, 0, len(byKey))
	for _, g := range byKey {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool {
		ri, rj := anomalyRank(groups[i].Kind), anomalyRank(groups[j].Kind)
		if ri != rj {
			return ri < rj
		}
		if groups[i].Count != groups[j].Count {
			return groups[i].Count > groups[j].Count
		}
		return groups[i].Source+groups[i].Kind+groups[i].Msg < groups[j].Source+groups[j].Kind+groups[j].Msg
	})
	var b strings.Builder
	b.WriteString("| Source | Kind | Message | times | specs |\n| --- | --- | --- | ---: | ---: |\n")
	for _, g := range groups {
		fmt.Fprintf(&b, "| %s | %s | %s | %d | %d |\n", g.Source, g.Kind, markdownCell(g.Msg), g.Count, g.specs)
	}
	return b.String()
}

// anomalyRank orders the kinds of anomaly: what fails a spec, what the allowlist or a fault explains, the rest.
func anomalyRank(kind string) int {
	switch {
	case kind == AnomalyError || kind == AnomalyCrash:
		return 0
	case strings.HasPrefix(kind, AnomalyError) || strings.HasPrefix(kind, AnomalyCrash):
		return 1
	case kind == "task":
		return 2
	}
	return 3
}

// markdownCell keeps a message in its cell of a table: a pipe would end it. A long one is cut in the middle, so that
// it keeps its end, where the reason of an error is.
func markdownCell(s string) string {
	const head, tail = 150, 150
	if r := []rune(s); len(r) > head+tail {
		s = string(r[:head]) + " … " + string(r[len(r)-tail:])
	}
	return strings.ReplaceAll(s, "|", "\\|")
}
