// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"strings"
	"testing"
	"time"
)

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
