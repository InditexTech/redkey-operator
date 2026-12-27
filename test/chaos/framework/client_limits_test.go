// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"strings"
	"testing"
	"time"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

func TestClientLimitsAllow(t *testing.T) {
	limits := ClientLimits{Gap: 3, FailedBase: 2, FailedPerFault: 5, Streak: 4}

	a := limits.Allow(2, 5*time.Second, 1)
	if a.Gap != 15*time.Second || a.Failed != 12 || a.Streak != 4 {
		t.Fatalf("Allow(2 faults, 5s) = %+v, want gap 15s, failed 12, streak 4", a)
	}

	a = limits.Allow(2, 10*time.Second, 1.5)
	if a.Gap != 45*time.Second || a.Failed != 18 || a.Streak != 6 {
		t.Fatalf("Allow(2 faults, 10s, factor 1.5) = %+v, want gap 45s, failed 18, streak 6", a)
	}

	soak := ClientLimits{Gap: 3, FailedRatio: 0.015, Streak: 4}.Allow(40, 5*time.Second, 2)
	if soak.Failed != 0 || soak.FailedRatio != 0.03 {
		t.Fatalf("a limit with a ratio does not count failures: %+v", soak)
	}
}

// A primary killed without grace in a cluster without replicas can fail fast for the few seconds that its pod takes to
// come back: one third of the writes of the probe, with no gap. 19 failed writes were seen in such a window, above
// the 18 that the limit allowed (#276, run 51566447511).
func TestLimitsNoReplicaPrimaryFaultAllowsTheFastFailuresOfAKilledPrimary(t *testing.T) {
	allow := LimitsNoReplicaPrimaryFault.Allow(1, 5*time.Second, 1)
	for _, failed := range []int{3, 19, 30} {
		w := e2e.WriterWindow{Acked: 259, Failed: failed, Streak: 2, Gap: 300 * time.Millisecond}
		if v := allow.Violations(w); len(v) != 0 {
			t.Errorf("%d failed writes with no gap must pass, got %v", failed, v)
		}
	}
	w := e2e.WriterWindow{Acked: 250, Failed: 31, Streak: 2, Gap: 300 * time.Millisecond}
	if v := allow.Violations(w); len(v) != 1 || !strings.Contains(v[0], "31 writes failed, above 30") {
		t.Errorf("31 failed writes must exceed the allowance of 30, got %v", v)
	}
}

func TestClientAllowanceViolations(t *testing.T) {
	allow := ClientAllowance{Gap: 10 * time.Second, Failed: 5, Streak: 3}

	if v := allow.Violations(e2e.WriterWindow{Acked: 100, Failed: 5, Streak: 3, Gap: 10 * time.Second}); len(v) != 0 {
		t.Fatalf("a window at the limits must pass, got %v", v)
	}

	v := allow.Violations(e2e.WriterWindow{Acked: 100, Failed: 6, Streak: 4, Gap: 10200 * time.Millisecond})
	if len(v) != 3 {
		t.Fatalf("every limit exceeded must be reported, got %v", v)
	}
	for _, want := range []string{"10.2s, above 10s", "4 writes failed in a row", "6 writes failed, above 5"} {
		if !strings.Contains(strings.Join(v, "\n"), want) {
			t.Errorf("violations %v do not mention %q", v, want)
		}
	}

	ratio := ClientAllowance{Gap: time.Minute, Streak: 9, FailedRatio: 0.01}
	if v := ratio.Violations(e2e.WriterWindow{Acked: 990, Failed: 10, Streak: 1}); len(v) != 0 {
		t.Fatalf("1 %% of failures is within a 1 %% ratio, got %v", v)
	}
	if v := ratio.Violations(e2e.WriterWindow{Acked: 980, Failed: 20, Streak: 1}); len(v) != 1 {
		t.Fatalf("2 %% of failures must exceed a 1 %% ratio, got %v", v)
	}
}

func TestClientLimitsEnvironment(t *testing.T) {
	t.Setenv(EnvClientLimits, "")
	t.Setenv(EnvClientLimitsFactor, "")
	if GetClientLimitsMode() != LimitsEnforce || GetClientLimitsFactor() != 1 {
		t.Fatal("by default the limits are enforced with a factor of 1")
	}

	t.Setenv(EnvClientLimits, "WARN")
	t.Setenv(EnvClientLimitsFactor, "2.5")
	if GetClientLimitsMode() != LimitsWarn || GetClientLimitsFactor() != 2.5 {
		t.Fatal("the mode and the factor must come from the environment")
	}

	t.Setenv(EnvClientLimits, "whatever")
	t.Setenv(EnvClientLimitsFactor, "-1")
	if GetClientLimitsMode() != LimitsEnforce || GetClientLimitsFactor() != 1 {
		t.Fatal("an invalid mode or factor must fall back to the defaults")
	}
}

// The upgrade hands each shard over with a coordinated failover, and the node that wins it can be slow once: 3.3 s in
// the window of an upgrade with the reserve pod deleted, above the 2.5 s of a replica that is deleted (#279, run
// 52095747618). A gap of a whole step of the probe is still a failure.
func TestLimitsReserveDeletedAllowsOneSlowFailoverAndNotAWholeStep(t *testing.T) {
	allow := LimitsReserveDeleted.Allow(1, 5*time.Second, 1)
	w := e2e.WriterWindow{Acked: 2306, Failed: 1, Streak: 1, Gap: 3300 * time.Millisecond}
	if v := allow.Violations(w); len(v) != 0 {
		t.Errorf("a gap of 3.3 s and one failed write must pass, got %v", v)
	}
	w.Gap = 5100 * time.Millisecond
	if v := allow.Violations(w); len(v) != 1 || !strings.Contains(v[0], "5.1s") {
		t.Errorf("a gap of 5.1 s must exceed the allowance of 5 s, got %v", v)
	}
	slow := e2e.WriterWindow{Acked: 2306, Gap: 3300 * time.Millisecond}
	if v := LimitsReplicaFault.Allow(1, 5*time.Second, 1).Violations(slow); len(v) == 0 {
		t.Error("the limits of a replica that is deleted are the ones that run 52095747618 broke")
	}
}
