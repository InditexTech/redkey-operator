// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"testing"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

func primaryState(pod, id string, slots ...string) e2e.RedisPodState {
	return e2e.RedisPodState{
		Pod: pod, ClusterState: "ok",
		Myself: e2e.ClusterNode{ID: id, Flags: "myself,master", MasterID: "-", Slots: slots},
	}
}

func replicaState(pod, id, primaryID string, linked bool) e2e.RedisPodState {
	return e2e.RedisPodState{
		Pod: pod, ClusterState: "ok", MasterLinkUp: linked,
		Myself: e2e.ClusterNode{ID: id, Flags: "myself,slave", MasterID: primaryID},
	}
}

func threeShardsWithReplicas() *e2e.Topology {
	return &e2e.Topology{Pods: []e2e.RedisPodState{
		primaryState("c-0", "p0", "0-5460"),
		primaryState("c-1", "p1", "5461-10922"),
		primaryState("c-2", "p2", "10923-16383"),
		replicaState("c-3", "r0", "p0", true),
		replicaState("c-4", "r1", "p1", true),
		replicaState("c-5", "r2", "p2", true),
	}}
}

func TestEveryShardRedundant(t *testing.T) {
	linkDown := threeShardsWithReplicas()
	linkDown.Pods[4].MasterLinkUp = false

	// The primary of a scale-up that has received its first slots and has no replica yet.
	growing := threeShardsWithReplicas()
	growing.Pods[2].Myself.Slots = []string{"10923-16000"}
	growing.Pods = append(growing.Pods, primaryState("c-6", "p3", "16001-16383"))

	for name, tc := range map[string]struct {
		topology *e2e.Topology
		want     bool
	}{
		"every shard has a linked replica":        {threeShardsWithReplicas(), true},
		"a replica whose link is down":            {linkDown, false},
		"a new primary with slots and no replica": {growing, false},
		"no slot owner":                           {&e2e.Topology{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := EveryShardRedundant(tc.topology); got != tc.want {
				t.Errorf("EveryShardRedundant = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestEveryShardServed(t *testing.T) {
	served := threeShardsWithReplicas()
	served.Pods = served.Pods[:3]
	missingSlots := &e2e.Topology{Pods: served.Pods[:2]}
	notOK := threeShardsWithReplicas()
	notOK.Pods[1].ClusterState = "fail"

	for name, tc := range map[string]struct {
		topology *e2e.Topology
		want     bool
	}{
		"every pod ok and all the slots covered": {served, true},
		"slots without an owner":                 {missingSlots, false},
		"a node that sees the cluster as down":   {notOK, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := EveryShardServed(tc.topology); got != tc.want {
				t.Errorf("EveryShardServed = %v, want %v", got, tc.want)
			}
		})
	}
}
