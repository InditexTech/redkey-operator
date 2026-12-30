// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import "testing"

func TestAvailabilitySwitch(t *testing.T) {
	for _, tc := range []struct {
		value    string
		replicas int32
		want     bool
	}{
		{"", 1, false},
		{"off", 1, false},
		{"on", 1, true},
		{"on", 0, false},
	} {
		t.Setenv(EnvAvailability, tc.value)
		spec := ReplicatedClusterOptions("c", "ns", 3, tc.replicas, false).BuildRedkey().Spec
		if got := spec.Availability != nil && spec.Pdb.Enabled; got != tc.want {
			t.Errorf("%s=%q with %d replicas: got availability %+v and pdb %+v", EnvAvailability, tc.value,
				tc.replicas, spec.Availability, spec.Pdb)
		}
	}
}
