// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"errors"
	"slices"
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

// The probe used to be read from the container log, which the kubelet rotates at 10 MiB: a soak of three hours saw only
// its last 25 minutes and reported a gap of 2h35m (#206). Its file is read a piece at a time, each read fetching what
// was appended, and a line that is still being written waits for the next read.
func TestWriterPodHistoryReadsTheFileInPieces(t *testing.T) {
	file := "ACK 0 1797450647463\nERR 1 1797450647500 10.244.0.1 CLUSTERDOWN\nACK 2 1797450647583\nACK 3 1797450647640\n"
	growth := []int{0, 30, 70, len(file) - 5, len(file)}
	step := 0
	var offsets []int
	w := &WriterPod{Name: "probe", read: func(_ context.Context, offset int) (string, error) {
		offsets = append(offsets, offset)
		size := growth[step]
		step++
		return file[offset:size], nil
	}}

	wantAcked := [][]int{nil, {0}, {0}, {0, 2}, {0, 2, 3}}
	for i, want := range wantAcked {
		res, err := w.Result(context.Background())
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if !slices.Equal(res.Acked, want) {
			t.Fatalf("read %d: acknowledged %v, want %v (a line being written is not parsed)", i, res.Acked, want)
		}
	}
	if want := growth[:len(growth)-1]; !slices.Equal(offsets[1:], want) {
		t.Fatalf("each read must start where the previous one ended: offsets %v, want %v", offsets, append([]int{0}, want...))
	}
}

func TestWriterPodHistoryThatDoesNotStartAtTheFirstWrite(t *testing.T) {
	w := &WriterPod{Name: "probe", read: func(context.Context, int) (string, error) {
		return "ACK 87370 1797561366664\nACK 87371 1797561366725\n", nil
	}}
	if _, err := w.Result(context.Background()); !errors.Is(err, ErrWriterHistoryIncomplete) {
		t.Fatalf("a history that starts at write 87370 must fail with ErrWriterHistoryIncomplete, got %v", err)
	}
}
