// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"testing"
	"time"
)

func TestWriterResultWindow(t *testing.T) {
	base := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	at := func(s float64) time.Time { return base.Add(time.Duration(s * float64(time.Second))) }
	r := WriterResult{Events: []WriterEvent{
		{Time: at(0.5), OK: false}, // before the window: not counted
		{Time: at(1), OK: true},
		{Time: at(2), OK: false},
		{Time: at(7), OK: false},
		{Time: at(8), OK: true},
		{Time: at(9), OK: false},
		{Time: at(20), OK: false}, // after the window: not counted
	}}

	w := r.Window(at(1), at(10))
	if w.Acked != 2 || w.Failed != 3 {
		t.Fatalf("Window counted %d acknowledged and %d failed, want 2 and 3", w.Acked, w.Failed)
	}
	if w.Streak != 2 {
		t.Fatalf("Window streak = %d, want 2: a success ends a run of failures", w.Streak)
	}
	if w.Gap != 7*time.Second {
		t.Fatalf("Window gap = %s, want 7s (from the acknowledgement at 1s to the one at 8s)", w.Gap)
	}

	// An outage that spans the whole window shows up as a gap as long as the window.
	if out := r.Window(at(2), at(7)); out.Acked != 0 || out.Gap != 5*time.Second {
		t.Fatalf("Window without acknowledgements = %+v, want a gap of 5s", out)
	}
}

func TestWriterResultAckTimes(t *testing.T) {
	res := ParseWriterLog("ACK 0 1797450647463\nERR 1 1797450647500 10.244.0.1 CLUSTERDOWN\nACK 2 1797450647583\nACK 3\n")

	times := res.AckTimes()

	if len(times) != 2 {
		t.Fatalf("AckTimes = %v, want the two acknowledged writes with a time, not the failed one or the one without", times)
	}
	if got, want := times[2], time.UnixMilli(1797450647583); !got.Equal(want) {
		t.Errorf("the time of write 2 is %v, want %v", got, want)
	}
}
