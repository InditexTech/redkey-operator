// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import "testing"

func TestAnyNodeFailing(t *testing.T) {
	for name, tc := range map[string]struct {
		output string
		want   bool
	}{
		"healthy": {"a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n" +
			"b 10.0.0.2:6379@16379 slave a 0 1 1 connected\n", false},
		"a replica that carries nofailover": {"a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n" +
			"b 10.0.0.2:6379@16379 slave,nofailover a 0 1 1 connected\n", false},
		"a primary that carries nofailover": {
			"a 10.0.0.1:6379@16379 myself,master,nofailover - 0 0 1 connected 0-100\n", false},
		"a node that failed": {"a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n" +
			"b 10.0.0.2:6379@16379 slave,fail a 0 1 1 connected\n", true},
		"a node that may have failed": {"a 10.0.0.1:6379@16379 myself,master - 0 0 1 connected 0-100\n" +
			"b 10.0.0.2:6379@16379 slave,nofailover,fail? a 0 1 1 connected\n", true},
	} {
		if got := anyNodeFailing(tc.output); got != tc.want {
			t.Errorf("%s: anyNodeFailing = %v, want %v", name, got, tc.want)
		}
	}
}
