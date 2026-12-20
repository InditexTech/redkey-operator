// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"testing"
	"time"
)

func TestParseFailoversCountsTheElectionsAndTheTakeovers(t *testing.T) {
	log := `1:S 19 Dec 2026 04:41:20.812 * Start of election delayed for 512 milliseconds (rank #0, offset 1234).
1:S 19 Dec 2026 04:41:21.330 * Starting a failover election for epoch 12.
1:S 19 Dec 2026 04:41:31.330 # Failover attempt expired.
1:S 19 Dec 2026 04:41:41.512 * Starting a failover election for epoch 13.
1:S 19 Dec 2026 04:41:41.530 * Failover election won: I'm the new master.
1:S 19 Dec 2026 04:52:00.001 # Taking over the master (user request).
`
	got := ParseFailovers(log)
	if want := (Failovers{Won: 1, Expired: 1, Takeovers: 1}); got != want {
		t.Fatalf("failovers = %+v, want %+v", got, want)
	}
	if !got.Any() || (Failovers{}).Any() {
		t.Fatal("Any does not tell a window with failovers from one without")
	}
}

func TestAnElectionThatExpiredIsAllowedTheFailedWritesOfOneMoreFault(t *testing.T) {
	limits := LimitsSoakOperation
	without := limits.AllowWithFailovers(1, Failovers{Won: 2}, 5*time.Second, 1)
	with := limits.AllowWithFailovers(1, Failovers{Won: 2, Expired: 1}, 5*time.Second, 1)
	if with.Failed-without.Failed != limits.FailedPerFault {
		t.Fatalf("failed writes %d with an expired election, %d without: want %d more", with.Failed, without.Failed,
			limits.FailedPerFault)
	}
	if with.Gap != without.Gap || with.Streak != without.Streak {
		t.Fatalf("the gap or the streak changed: %+v, %+v", with, without)
	}
}
