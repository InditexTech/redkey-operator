// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const stamp = "2026-12-19T14:45:31.123456789Z "

func writeRecording(t *testing.T, files map[string][]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, lines := range files {
		var b strings.Builder
		for _, l := range lines {
			b.WriteString(stamp + l + "\n")
		}
		if err := os.WriteFile(filepath.Join(dir, "logs", name), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// withAllowlist replaces AllowedRobinErrors for the test, which is empty in the suite (#230).
func withAllowlist(t *testing.T, entries ...AllowedRobinError) {
	t.Helper()
	saved := AllowedRobinErrors
	AllowedRobinErrors = entries
	t.Cleanup(func() { AllowedRobinErrors = saved })
}

func TestScanRecordingFindsTheErrorsOfRobinThatTheAllowlistDoesNotAccept(t *testing.T) {
	withAllowlist(t, AllowedRobinError{
		Pattern: regexp.MustCompile(`^Cluster reconciliation error: .*the object has been modified`),
		Reason:  "a conflict that the next reconcile retries",
	})
	dir := writeRecording(t, map[string][]string{
		"redis-cluster-robin-6f66_1a2b3c4d_robin_r0.log": {
			`time=2026-12-19T14:45:31Z level=INFO msg="Rolling upgrade: scaling up"`,
			`time=2026-12-19T14:45:32Z level=WARN msg="Failed to forget node from peer" peer=10.244.0.185:6379`,
			`time=2026-12-19T14:45:33Z level=WARN msg="Failed to forget node from peer" peer=10.244.0.186:6379`,
			`time=2026-12-19T14:45:34Z level=ERROR msg="Cluster reconciliation error" error="scaling up for rolling ` +
				`upgrade: scaling StatefulSet redis-cluster to 8 replicas: Operation cannot be fulfilled on ` +
				`statefulsets.apps \"redis-cluster\": the object has been modified; please apply your changes to the ` +
				`latest version and try again"`,
		},
		"redis-cluster-robin-6f66_1a2b3c4d_robin_r1.log": {
			`time=2026-12-19T14:46:00Z level=ERROR msg="Cluster reconciliation error" error="node 10.244.0.9:6379 ` +
				`owns slot 42"`,
		},
		"redis-cluster-0_99887766_redis_r0.log": {`1:M 19 Dec 2026 14:45:31.115 * Ready to accept connections tcp`},
	})

	scan, err := ScanRecording(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.RobinErrors) != 1 || scan.RobinErrors[0].Error != "node 10.244.0.9:6379 owns slot 42" {
		t.Fatalf("errors = %+v, want only the one that the allowlist does not accept, from the restarted Robin",
			scan.RobinErrors)
	}
	want := []string{
		"ANOMALY robin ERROR x1: Cluster reconciliation error: node <ip> owns slot N",
		"ANOMALY robin ERROR (allowed) x1: Cluster reconciliation error: scaling up for rolling upgrade: scaling " +
			"StatefulSet redis-cluster to N replicas: Operation cannot be fulfilled on statefulsets.apps " +
			`"redis-cluster": the object has been modified; please apply your changes to the latest version and ` +
			"try again",
		"ANOMALY robin WARN x2: Failed to forget node from peer",
	}
	got := make([]string, 0, len(scan.Anomalies))
	for _, a := range scan.Anomalies {
		got = append(got, a.String())
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("anomalies:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestScanRecordingFindsTheSlotsThatRobinGaveUp(t *testing.T) {
	line := `time=2026-12-19T14:45:31Z level=WARN msg="` + SlotsGivenUpMessage + `" nodeID=abc slots=0-5460`
	scan, err := ScanRecording(writeRecording(t, map[string][]string{
		"redis-cluster-robin-6f66_1a2b3c4d_robin_r0.log": {
			`time=2026-12-19T14:45:30Z level=WARN msg="Failed to forget node from peer"`, line,
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.SlotsGivenUp) != 1 || scan.SlotsGivenUp[0].Raw != line {
		t.Errorf("got %+v, want the line that gives up the slots", scan.SlotsGivenUp)
	}
}

func TestScanRecordingTellsTheInjectedCrashesOfRedisFromTheOthers(t *testing.T) {
	report := func(cmd string) []string {
		return []string{
			"=== REDIS BUG REPORT START: Cut & paste starting from here ===",
			"1:M 19 Dec 2026 15:44:53.909 # Redis 8.10.2 crashed by signal: 11, si_code: 2",
			"------ CURRENT CLIENT INFO ------",
			"id=4 addr=127.0.0.1:53460 laddr=127.0.0.1:6379 fd=12 name= age=0 cmd=" + cmd + " user=default redir=-1",
			"=== REDIS BUG REPORT END. Make sure to include from START to END. ===",
		}
	}
	dir := writeRecording(t, map[string][]string{
		"redis-cluster-1_aabbccdd_redis_r0.log": report("debug"),
		"redis-cluster-2_aabbccdd_redis_r0.log": append(report("cluster|migration"),
			"=== REDIS BUG REPORT START: Cut & paste starting from here ===",
			"1:M 19 Dec 2026 15:50:00.000 # === ASSERTION FAILED ===",
		),
	})

	scan, err := ScanRecording(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.RedisCrashes) != 3 {
		t.Fatalf("crashes = %+v, want the three reports, the last one cut", scan.RedisCrashes)
	}
	uninjected := scan.UninjectedCrashes()
	if len(uninjected) != 2 || uninjected[0].File != "redis-cluster-2_aabbccdd_redis_r0.log" ||
		uninjected[0].Header != "crashed by signal: 11, si_code: 2" || uninjected[1].Header != "ASSERTION FAILED ===" {
		t.Fatalf("crashes that no fault caused = %+v", uninjected)
	}
}

func TestReadChaosLogGroupsTheAnomaliesOfTheSpecs(t *testing.T) {
	log := strings.Join([]string{
		"2026-12-19T09:00:48.351Z   ANOMALY robin WARN x2: Failed to forget node from peer",
		"2026-12-19T09:10:48.351Z   ANOMALY robin WARN x3: Failed to forget node from peer",
		"2026-12-19T09:10:48.351Z   ANOMALY robin ERROR (allowed) x1: Cluster reconciliation error: a | b",
		"2026-12-19T09:10:48.351Z   ANOMALY redis crash x1: crashed by signal: N, si_code: N",
		"2026-12-19T09:20:48.351Z   ANOMALY redis task x4: import task failed",
	}, "\n")
	var s LogSummary
	if err := s.ReadChaosLog(strings.NewReader(log)); err != nil {
		t.Fatal(err)
	}
	want := "| Source | Kind | Message | times | specs |\n| --- | --- | --- | ---: | ---: |\n" +
		"| redis | crash | crashed by signal: N, si_code: N | 1 | 1 |\n" +
		"| robin | ERROR (allowed) | Cluster reconciliation error: a \\| b | 1 | 1 |\n" +
		"| redis | task | import task failed | 4 | 1 |\n" +
		"| robin | WARN | Failed to forget node from peer | 5 | 2 |\n"
	if got := s.AnomalyTable(); got != want {
		t.Fatalf("table:\n%s\nwant:\n%s", got, want)
	}
}

func TestScanRecordingKeepsAnErrorOfSeveralLinesOnOneLineWithItsReason(t *testing.T) {
	rebalance := `time=2026-12-19T17:11:56.753Z level=ERROR msg="Rebalance failed during scale down" error="rebalance ` +
		`from redis-cluster-0 did not converge after 5 attempt(s): redis-cli --cluster rebalance on 10.244.0.156:6379 ` +
		`exited with code 1: >>> Performing Cluster Check (using node 10.244.0.156:6379)\n[OK] All nodes agree about ` +
		`slots configuration.\n>>> Rebalancing across 4 nodes. Total weight = 3.00\nMoving 1366 slots from ` +
		`10.244.0.156:6379 to 10.244.0.152:6379\n*** clusterManagerAtomicMoveSlots: ERR overlapping import exists ` +
		`for slot range: 12288-13653\n"`
	scan, err := ScanRecording(writeRecording(t, map[string][]string{
		"redis-cluster-robin-6f66_1a2b3c4d_robin_r0.log": {rebalance, rebalance},
	}))
	if err != nil {
		t.Fatal(err)
	}
	want := "ANOMALY robin ERROR x2: Rebalance failed during scale down: rebalance from <pod> did not converge after " +
		"N attempt(s): redis-cli --cluster rebalance on <ip> exited with code N: >>> Performing Cluster Check " +
		"(using node <ip>) … *** clusterManagerAtomicMoveSlots: ERR overlapping import exists for slot range: N-N"
	if len(scan.Anomalies) != 1 || scan.Anomalies[0].String() != want {
		t.Fatalf("anomalies = %v, want the two occurrences on one line:\n%s", scan.Anomalies, want)
	}
}
