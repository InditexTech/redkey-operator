// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The writes of a primary that a reserve pod replaced during an upgrade are not required, the rest are
// (redkey-operator#177).
func TestSplitLostWritesSeparatesTheUpgradeWindows(t *testing.T) {
	base := time.Date(2026, 12, 16, 19, 50, 0, 0, time.UTC)
	at := func(s float64) time.Time { return base.Add(time.Duration(s * float64(time.Second))) }
	ackedAt := map[int]time.Time{1: at(10), 2: at(47.5), 3: at(60), 4: at(100), 5: at(130)}
	upgrades := []TimeSpan{{From: at(3), To: at(130)}, {From: at(200), To: at(300)}}

	inside, outside := SplitLostWrites([]int{1, 2, 3, 4, 5, 6}, ackedAt, upgrades[:1])
	if want := []int{1, 2, 3, 4, 5}; !slices.Equal(inside, want) {
		t.Errorf("inside = %v, want %v: the span includes both of its ends", inside, want)
	}
	if want := []int{6}; !slices.Equal(outside, want) {
		t.Errorf("outside = %v, want %v: a write with no known time is required", outside, want)
	}

	spans := []TimeSpan{{From: at(50), To: at(70)}, {From: at(99), To: at(101)}}
	inside, outside = SplitLostWrites([]int{1, 2, 4}, ackedAt, spans)
	if want := []int{4}; !slices.Equal(inside, want) {
		t.Errorf("inside = %v, want %v", inside, want)
	}
	if want := []int{1, 2}; !slices.Equal(outside, want) {
		t.Errorf("outside = %v, want %v", outside, want)
	}
}

func TestDescribeLostWritesGroupsBurstsAndSlots(t *testing.T) {
	base := time.Date(2026, 12, 16, 19, 50, 47, 0, time.UTC)
	ackedAt := map[int]time.Time{}
	lost := make([]int, 0, 3)
	// 33638 and 33702 are in the slots 15956 and 15741; 33701 is in the slot 3358, 54 s later than the first two.
	for i, s := range map[int]float64{33638: 0, 33702: 0.2, 33701: 54} {
		ackedAt[i] = base.Add(time.Duration(s * float64(time.Second)))
		lost = append(lost, i)
	}

	got := DescribeLostWrites("probe", lost, ackedAt)

	lines := strings.Split(got, "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want a burst of 2 writes and a burst of 1:\n%s", len(lines), got)
	}
	if !strings.HasPrefix(lines[0], "acknowledged between 19:50:47.000 and 19:50:47.200: 2 lost, slots 15741-15956 (2)") {
		t.Errorf("the first burst is described as %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "acknowledged between 19:51:41.000 and 19:51:41.000: 1 lost, slots 3358-3358 (1)") {
		t.Errorf("the second burst is described as %q", lines[1])
	}

	const noTime = "no acknowledgement time: 1 lost, slots 15956-15956 (1)"
	if got := DescribeLostWrites("probe", []int{33638}, nil); got != noTime {
		t.Errorf("a write with no time is described as %q", got)
	}
}
