// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"fmt"
	"strings"
	"time"
)

// Recovery times the stages that a recovery goes through, so a spec can say how long each took and not
// only that the cluster came back. It takes the time as an argument to be testable.
type Recovery struct {
	last   time.Time
	stages []RecoveryStage
}

// RecoveryStage is a stage of a recovery and the time it took.
type RecoveryStage struct {
	Name string
	Took time.Duration
}

// StartRecovery starts timing a recovery at the given time.
func StartRecovery(now time.Time) *Recovery { return &Recovery{last: now} }

// Mark ends the stage that was in progress, which started when the previous one ended.
func (r *Recovery) Mark(name string, now time.Time) {
	r.stages = append(r.stages, RecoveryStage{Name: name, Took: now.Sub(r.last)})
	r.last = now
}

// Stages returns the stages that were marked, in order.
func (r *Recovery) Stages() []RecoveryStage { return r.stages }

// Summary lists the stages with their times, for example "Ready 12.1s, roles 3.4s".
func (r *Recovery) Summary() string {
	parts := make([]string, 0, len(r.stages))
	for _, s := range r.stages {
		parts = append(parts, fmt.Sprintf("%s %s", s.Name, RoundDuration(s.Took)))
	}
	return strings.Join(parts, ", ")
}

// RoundDuration rounds a duration to a tenth of a second, which is what a recovery is measured in.
func RoundDuration(d time.Duration) time.Duration { return d.Round(100 * time.Millisecond) }

// RecoveryLine is the line a spec logs when a window ends: how long the cluster took to be back since the
// first fault of the window, when there was one, how long the spec waited for it, and the stages of the
// wait. A window of a cluster with replicas also says how long a shard may have been without a linked
// replica: from the first fault until the roles were verified, which requires every replica linked, so it
// is an upper bound of the exposure. Zero times are left out.
func RecoveryLine(what string, sinceFault, waited, redundancy time.Duration, r *Recovery) string {
	var b strings.Builder
	fmt.Fprintf(&b, "RECOVERY %s:", what)
	if sinceFault > 0 {
		fmt.Fprintf(&b, " back %s after the first fault,", RoundDuration(sinceFault))
	}
	fmt.Fprintf(&b, " waited %s (%s)", RoundDuration(waited), r.Summary())
	if redundancy > 0 {
		fmt.Fprintf(&b, "\nREDUNDANCY %s: %s from the first fault until every replica was linked again",
			what, RoundDuration(redundancy))
	}
	return b.String()
}
