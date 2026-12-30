// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// The defects of 2026-12-18 were visible in runs that passed: an ASM task retried for hours, transient errors of
// Robin, a client error in every final handover. The specs check what the client sees, not what the cluster left
// behind, so every spec that passes also checks a few invariants before its namespace is deleted, and prints the
// anomalies of its namespace so that the summary of the job lists those of a green run (redkey-operator#211).

// InvariantsMode is what a spec does when an invariant does not hold at its end.
type InvariantsMode string

const (
	// InvariantsEnforce fails the spec.
	InvariantsEnforce InvariantsMode = "enforce"
	// InvariantsWarn logs the violation (INVARIANTS WARNING) and lets the spec pass, to calibrate the allowlist.
	InvariantsWarn InvariantsMode = "warn"
	// InvariantsOff skips the checks; the anomalies are still printed.
	InvariantsOff InvariantsMode = "off"
)

// RobinContainer is the name of the container of the Robin pod of a Redkey.
const RobinContainer = "robin"

// The kinds of Anomaly that fail a spec.
const (
	AnomalyError = "ERROR"
	AnomalyCrash = "crash"
)

// AllowedRobinError is an ERROR line of Robin that a spec may leave: Robin recovers from it by itself, and the
// issue says what would make it a lower level. Pattern matches the message of the line, followed by ": " and its
// error attribute when it has one.
type AllowedRobinError struct {
	Pattern *regexp.Regexp
	Reason  string
}

// AllowedRobinErrors is the allowlist of the invariant "no ERROR line in Robin's log". Every entry says why the line
// is expected and which issue tracks it; an entry is removed when its issue is closed. It is empty: the conflict on
// the StatefulSet was retried and lowered to a WARN by InditexTech/redkey-robin#168, and the errors that Robin
// handles and retries by InditexTech/redkey-robin#174 (#230).
var AllowedRobinErrors []AllowedRobinError

// allowedRobinError returns the entry of the allowlist that the line matches, or nil.
func allowedRobinError(line RobinLogLine) *AllowedRobinError {
	for i := range AllowedRobinErrors {
		if AllowedRobinErrors[i].Pattern.MatchString(line.Key()) {
			return &AllowedRobinErrors[i]
		}
	}
	return nil
}

var (
	slogLevel = regexp.MustCompile(`(?:^|\s)level=(\S+)`)
	slogMsg   = regexp.MustCompile(`(?:^|\s)msg=("(?:[^"\\]|\\.)*"|\S+)`)
	slogError = regexp.MustCompile(`(?:^|\s)error=("(?:[^"\\]|\\.)*"|\S+)`)
	// recorderStamp is the timestamp the recorder asks Kubernetes to put before every line of a container.
	recorderStamp = regexp.MustCompile(`^\d{4}-\d\d-\d\dT[\d:.]+Z `)
	nodeIDs       = regexp.MustCompile(`\b[0-9a-f]{40}\b`)
	addresses     = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
	numbers       = regexp.MustCompile(`\d+`)
)

// RobinLogLine is a WARN or ERROR line of Robin.
type RobinLogLine struct {
	Level string
	Msg   string
	Error string
	Raw   string
}

// Key is the message of the line, followed by its error attribute when it has one.
func (l RobinLogLine) Key() string {
	if l.Error == "" {
		return l.Msg
	}
	return l.Msg + ": " + l.Error
}

// ParseRobinLogLine reads a line of the slog text handler of Robin, with or without the timestamp of the recorder.
func ParseRobinLogLine(line string) (RobinLogLine, bool) {
	line = recorderStamp.ReplaceAllString(line, "")
	lvl := slogLevel.FindStringSubmatch(line)
	msg := slogMsg.FindStringSubmatch(line)
	if lvl == nil || msg == nil {
		return RobinLogLine{}, false
	}
	l := RobinLogLine{Level: strings.ToUpper(lvl[1]), Msg: unquote(msg[1]), Raw: line}
	if e := slogError.FindStringSubmatch(line); e != nil {
		l.Error = unquote(e[1])
	}
	return l, true
}

func unquote(s string) string {
	if u, err := strconv.Unquote(s); err == nil {
		return u
	}
	return s
}

// NormalizeAnomaly replaces in a message what changes from one occurrence to another (node IDs, addresses and
// numbers), so that the occurrences of the same anomaly are counted together, and keeps it on one line (OneLine).
func NormalizeAnomaly(s string) string {
	s = OneLine(s)
	s = nodeIDs.ReplaceAllString(s, "<id>")
	s = addresses.ReplaceAllString(s, "<ip>")
	s = podName.ReplaceAllString(s, "<pod>")
	return numbers.ReplaceAllString(s, "N")
}

// OneLine keeps a message of several lines on one: its first line, which says what failed, and its last one, which
// says why. An error of Robin that carries the output of redis-cli (rebalance, fix) is quoted by slog with its line
// breaks, and the reason is what redis-cli prints at the end (`*** clusterManagerAtomicMoveSlots: reply error`). An
// ANOMALY line with line breaks was grouped by chaoslog by its first line only, and printed the rest as stray lines
// of the job log (#230).
func OneLine(s string) string {
	var lines []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	switch len(lines) {
	case 0:
		return ""
	case 1:
		return lines[0]
	}
	return lines[0] + " … " + lines[len(lines)-1]
}

// RedisCrash is a crash report of Redis (REDIS BUG REPORT).
type RedisCrash struct {
	File     string
	Header   string // the line that says why it crashed
	Injected bool   // the client that crashed it ran DEBUG (the AbruptCrash fault)
}

// Anomaly is something that the log of a namespace shows and that the spec did not check, counted per kind.
type Anomaly struct {
	Source string // robin or redis
	Kind   string // WARN, ERROR, "ERROR (allowed)", crash, "crash (injected)", "failed task"
	Count  int
	Msg    string
}

// String is the line that the spec prints and that ReadChaosLog reads back.
func (a Anomaly) String() string {
	return fmt.Sprintf("ANOMALY %s %s x%d: %s", a.Source, a.Kind, a.Count, a.Msg)
}

// SlotsGivenUpMessage is the WARN with which Robin forgets a dead primary that owns slots because no replica of it
// can take them over. In a cluster with replicas it can mean that data was lost (redkey-operator#301).
const SlotsGivenUpMessage = "Giving up the slots of a dead primary: no replica of it can take them over"

// RecordingScan is what the recorded logs of a namespace show.
type RecordingScan struct {
	// RobinErrors are the ERROR lines of Robin that the allowlist does not accept.
	RobinErrors []RobinLogLine
	// SlotsGivenUp are the SlotsGivenUpMessage lines of Robin.
	SlotsGivenUp []RobinLogLine
	// RedisCrashes are the crash reports of Redis, injected or not.
	RedisCrashes []RedisCrash
	// Anomalies are the WARN and ERROR lines of Robin and the crash reports of Redis, counted per kind.
	Anomalies []Anomaly
}

// UninjectedCrashes are the crash reports that no fault of the spec caused.
func (s RecordingScan) UninjectedCrashes() []RedisCrash {
	var crashes []RedisCrash
	for _, c := range s.RedisCrashes {
		if !c.Injected {
			crashes = append(crashes, c)
		}
	}
	return crashes
}

// ScanRecording reads the logs that a NamespaceRecorder wrote under dir: those of every run of the Robin and the
// Redis containers. A missing directory is an empty scan.
func ScanRecording(dir string) (RecordingScan, error) {
	var scan RecordingScan
	if dir == "" {
		return scan, nil
	}
	files, err := filepath.Glob(filepath.Join(dir, "logs", "*.log"))
	if err != nil {
		return scan, err
	}
	sort.Strings(files)
	counts := map[[3]string]int{}
	for _, file := range files {
		var err error
		switch recordedContainer(file) {
		case RobinContainer:
			err = scanFile(file, func(r io.Reader) error { return scan.readRobin(r, counts) })
		case RedisContainer:
			err = scanFile(file, func(r io.Reader) error { return scan.readRedis(r, filepath.Base(file), counts) })
		}
		if err != nil {
			return scan, err
		}
	}
	for k, n := range counts {
		scan.Anomalies = append(scan.Anomalies, Anomaly{Source: k[0], Kind: k[1], Msg: k[2], Count: n})
	}
	sort.Slice(scan.Anomalies, func(i, j int) bool {
		a, b := scan.Anomalies[i], scan.Anomalies[j]
		if a.Source != b.Source || a.Kind != b.Kind {
			return a.Source+a.Kind < b.Source+b.Kind
		}
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		return a.Msg < b.Msg
	})
	return scan, nil
}

// recordedContainer is the container of a log that the recorder wrote (see containerTarget.file).
func recordedContainer(file string) string {
	parts := strings.Split(strings.TrimSuffix(filepath.Base(file), ".log"), "_")
	if len(parts) != 4 {
		return ""
	}
	return parts[2]
}

func scanFile(path string, read func(io.Reader) error) error {
	f, err := os.Open(path) //nolint:gosec // a file that the recorder wrote
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return read(f)
}

func newLineScanner(r io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	return sc
}

func (s *RecordingScan) readRobin(r io.Reader, counts map[[3]string]int) error {
	sc := newLineScanner(r)
	for sc.Scan() {
		l, ok := ParseRobinLogLine(sc.Text())
		if !ok {
			continue
		}
		switch l.Level {
		case "WARN":
			if l.Msg == SlotsGivenUpMessage {
				s.SlotsGivenUp = append(s.SlotsGivenUp, l)
			}
			counts[[3]string{RobinContainer, "WARN", NormalizeAnomaly(l.Msg)}]++
		case AnomalyError:
			kind := AnomalyError
			if allowedRobinError(l) != nil {
				kind = AnomalyError + " (allowed)"
			} else {
				s.RobinErrors = append(s.RobinErrors, l)
			}
			counts[[3]string{RobinContainer, kind, NormalizeAnomaly(l.Key())}]++
		}
	}
	return sc.Err()
}

var crashHeader = regexp.MustCompile(`crashed by signal|ASSERTION FAILED|Guru Meditation`)

// readRedis finds the crash reports in the log of a Redis container. A crash that DEBUG SEGFAULT caused says so in
// the client info of the report (cmd=debug).
func (s *RecordingScan) readRedis(r io.Reader, file string, counts map[[3]string]int) error {
	sc := newLineScanner(r)
	var crash *RedisCrash
	end := func() {
		if crash == nil {
			return
		}
		if crash.Header == "" {
			crash.Header = "a crash report that says no reason"
		}
		kind := AnomalyCrash
		if crash.Injected {
			kind = AnomalyCrash + " (injected)"
		}
		counts[[3]string{RedisContainer, kind, NormalizeAnomaly(crash.Header)}]++
		s.RedisCrashes = append(s.RedisCrashes, *crash)
		crash = nil
	}
	for sc.Scan() {
		line := recorderStamp.ReplaceAllString(sc.Text(), "")
		switch {
		case strings.Contains(line, "=== REDIS BUG REPORT START"):
			end()
			crash = &RedisCrash{File: file}
		case crash == nil:
		case strings.Contains(line, "=== REDIS BUG REPORT END"):
			end()
		case crash.Header == "" && crashHeader.MatchString(line):
			crash.Header = strings.TrimSpace(line[crashHeader.FindStringIndex(line)[0]:])
		case strings.Contains(line, " cmd=debug "):
			crash.Injected = true
		}
	}
	end()
	return sc.Err()
}
