// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"fmt"
	"slices"
	"strings"
	"time"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

const (
	// lostBurstGap is the time without a lost write that ends a burst of lost writes.
	lostBurstGap = 5 * time.Second
	// lostSlotRunGap is the distance between two slots of lost writes that ends a run of slots.
	lostSlotRunGap = 1024
)

// DescribeLostWrites summarizes lost writes, one line per burst: when they were acknowledged and in which slots. The
// slots tell which primary held them, and the time when it was hit. A write with no known acknowledgement time makes a
// last line of its own.
func DescribeLostWrites(prefix string, lost []int, ackedAt map[int]time.Time) string {
	var timed, untimed []int
	for _, i := range lost {
		if _, known := ackedAt[i]; known {
			timed = append(timed, i)
		} else {
			untimed = append(untimed, i)
		}
	}
	slices.SortFunc(timed, func(a, b int) int { return ackedAt[a].Compare(ackedAt[b]) })

	var lines []string
	for start := 0; start < len(timed); {
		end := start + 1
		for end < len(timed) && ackedAt[timed[end]].Sub(ackedAt[timed[end-1]]) <= lostBurstGap {
			end++
		}
		burst := timed[start:end]
		lines = append(lines, fmt.Sprintf("acknowledged between %s and %s: %d lost, slots %s, keys %s ... %s",
			ackedAt[burst[0]].UTC().Format("15:04:05.000"), ackedAt[burst[len(burst)-1]].UTC().Format("15:04:05.000"),
			len(burst), lostSlotRuns(prefix, burst), e2e.KeyName(prefix, burst[0]), e2e.KeyName(prefix, burst[len(burst)-1])))
		start = end
	}
	if len(untimed) > 0 {
		lines = append(lines, fmt.Sprintf("no acknowledgement time: %d lost, slots %s",
			len(untimed), lostSlotRuns(prefix, untimed)))
	}
	return strings.Join(lines, "\n")
}

// lostSlotRuns lists the slots of the keys as runs of nearby slots with their number of keys, as in
// "12290-15956 (29), 3358-3482 (2)".
func lostSlotRuns(prefix string, indexes []int) string {
	slots := make([]int, 0, len(indexes))
	for _, i := range indexes {
		slots = append(slots, KeySlot(e2e.KeyName(prefix, i)))
	}
	slices.Sort(slots)
	var runs []string
	for start := 0; start < len(slots); {
		end := start + 1
		for end < len(slots) && slots[end]-slots[end-1] <= lostSlotRunGap {
			end++
		}
		runs = append(runs, fmt.Sprintf("%d-%d (%d)", slots[start], slots[end-1], end-start))
		start = end
	}
	return strings.Join(runs, ", ")
}
