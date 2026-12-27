// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import "testing"

// `nofailover` is the flag of a node with cluster-replica-no-failover on, which Robin and the upgrade engine use to
// keep a replica from taking a shard over by itself, and it contains "fail": it is not a failure (redkey-operator#282,
// run 52144523785, where four jobs failed with `slave,nofailover`).
func TestClusterNodeIsFailingComparesWholeFlags(t *testing.T) {
	for flags, want := range map[string]bool{
		"master":                   false,
		"myself,master,nofailover": false,
		"slave,nofailover":         false,
		"slave,nofailover,noaddr":  false,
		"master,fail":              true,
		"master,fail?":             true,
		"slave,nofailover,fail":    true,
		"slave,nofailover,fail?":   true,
		"":                         false,
	} {
		if got := (ClusterNode{Flags: flags}).IsFailing(); got != want {
			t.Errorf("IsFailing(%q) = %v, want %v", flags, got, want)
		}
	}
}
