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

func TestRunKnownIssue(t *testing.T) {
	t.Setenv(EnvKnownIssues, "")
	if RunKnownIssue("robin-99") {
		t.Fatal("known issues are skipped by default")
	}
	t.Setenv(EnvKnownIssues, "run")
	if !RunKnownIssue("robin-99") || !RunKnownIssue("robin-103") {
		t.Fatal("run includes every known issue")
	}
	t.Setenv(EnvKnownIssues, "robin-103, other")
	if RunKnownIssue("robin-99") || !RunKnownIssue("robin-103") {
		t.Fatal("a list includes only the issues in it")
	}
}
