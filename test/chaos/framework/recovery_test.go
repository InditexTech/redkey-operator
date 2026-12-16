// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"strings"
	"testing"
	"time"
)

func TestRecoveryStages(t *testing.T) {
	start := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	r := StartRecovery(start)
	r.Mark("Ready", start.Add(12*time.Second+120*time.Millisecond))
	r.Mark("roles", start.Add(15*time.Second+520*time.Millisecond))
	r.Mark("client", start.Add(15*time.Second+700*time.Millisecond))

	got := r.Stages()
	want := []time.Duration{
		12*time.Second + 120*time.Millisecond, 3*time.Second + 400*time.Millisecond, 180 * time.Millisecond,
	}
	if len(got) != len(want) {
		t.Fatalf("got %d stages, want %d", len(got), len(want))
	}
	for i, d := range want {
		if got[i].Took != d {
			t.Errorf("stage %s took %s, want %s", got[i].Name, got[i].Took, d)
		}
	}
	if s := r.Summary(); s != "Ready 12.1s, roles 3.4s, client 200ms" {
		t.Fatalf("Summary = %q", s)
	}
}

func TestRecoveryLine(t *testing.T) {
	start := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	r := StartRecovery(start)
	r.Mark("Ready", start.Add(12*time.Second))
	r.Mark("roles", start.Add(15*time.Second))

	line := RecoveryLine("a primary", 23*time.Second+410*time.Millisecond, 15*time.Second, 21*time.Second, r)
	for _, want := range []string{
		"RECOVERY a primary: back 23.4s after the first fault, waited 15s (Ready 12s, roles 3s)",
		"REDUNDANCY a primary: 21s from the first fault until every replica was linked again",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the line lacks %q:\n%s", want, line)
		}
	}

	// A window without a fault, or of a cluster without replicas, leaves those parts out.
	line = RecoveryLine("a scale-up", 0, 15*time.Second, 0, r)
	if strings.Contains(line, "after the first fault") || strings.Contains(line, "REDUNDANCY") {
		t.Errorf("the line must leave out what is unknown:\n%s", line)
	}
}
