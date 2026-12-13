// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPartitionScript(t *testing.T) {
	script, err := partitionScript([]string{"10.244.0.5", "10.244.0.6"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`peers="10.244.0.5 10.244.0.6"`,
		"trap lift EXIT",
		"sleep 20",
		"iptables-legacy",
		partitionApplied,
		partitionLifted,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the script does not contain %q:\n%s", want, script)
		}
	}
	if strings.Index(script, partitionApplied) > strings.Index(script, "sleep 20") ||
		strings.Index(script, "sleep 20") > strings.Index(script, partitionLifted) {
		t.Errorf("the script must apply the rules, wait and then lift them:\n%s", script)
	}
}

func TestPartitionScriptRejectsWhatIsNotAnIP(t *testing.T) {
	if _, err := partitionScript([]string{"10.244.0.5; reboot"}, time.Second); err == nil {
		t.Fatal("a peer that is not an IP address must be rejected: it goes into a shell script")
	}
}

func TestOOMKeysFillTwiceTheLimit(t *testing.T) {
	const limit = 512 << 20
	if got := oomKeys(limit) * oomValueSize; got < 2*limit {
		t.Fatalf("the keys fill %d bytes, below twice the limit (%d)", got, 2*limit)
	}
}

func TestAbruptReply(t *testing.T) {
	if err := abruptReply("DEBUG SEGFAULT", "pod-0", "", "Error: Server closed the connection"); err != nil {
		t.Fatalf("a connection lost by the crash is expected, got %v", err)
	}
	if err := abruptReply("DEBUG SEGFAULT", "pod-0", "ERR DEBUG command not allowed.", ""); err == nil {
		t.Fatal("a refused command must be reported: the fault was not injected")
	}
}

func redisPod(restarts int32, terminated *corev1.ContainerStateTerminated) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "redis-cluster-0", Namespace: "ns"},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name:                 RedisContainer,
			Ready:                true,
			RestartCount:         restarts,
			LastTerminationState: corev1.ContainerState{Terminated: terminated},
		}}},
	}
}

func TestWaitRedisRestarted(t *testing.T) {
	t.Cleanup(func(old time.Duration) func() {
		return func() { unreportedTerminationGrace = old }
	}(unreportedTerminationGrace))
	unreportedTerminationGrace = 2 * time.Second

	t.Run("reports how the container ended", func(t *testing.T) {
		cs := fake.NewSimpleClientset(redisPod(1, &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}))
		end, err := WaitRedisRestarted(context.Background(), cs, "ns", "redis-cluster-0", 0, time.Minute)
		if err != nil || !end.Known || end.Reason != "OOMKilled" || end.ExitCode != 137 {
			t.Fatalf("got %+v, %v", end, err)
		}
	})

	t.Run("takes the restart as the proof when the kubelet does not report the end", func(t *testing.T) {
		cs := fake.NewSimpleClientset(redisPod(1, nil))
		end, err := WaitRedisRestarted(context.Background(), cs, "ns", "redis-cluster-0", 0, time.Minute)
		if err != nil || end.Known {
			t.Fatalf("got %+v, %v: the restart must be accepted with an unknown end", end, err)
		}
	})

	t.Run("does not accept a container that was not restarted", func(t *testing.T) {
		cs := fake.NewSimpleClientset(redisPod(1, &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 1}))
		if _, err := WaitRedisRestarted(context.Background(), cs, "ns", "redis-cluster-0", 1, 3*time.Second); err == nil {
			t.Fatal("the restart count did not change: it must time out")
		}
	})
}

func TestFailureLogged(t *testing.T) {
	const id = "6f954f208728cdf0a8717811457910486dad989c"
	const other = "841bf6ffd1d5afd98227fe52be7130912d376952"
	failing := []string{
		"1:M 12 Dec 2026 15:35:43.840 * FAIL message received from " + other + " () about " + id + " ()",
		"1:M 12 Dec 2026 15:35:43.100 * Marking node " + id + " () as failing (quorum reached).",
	}
	for _, line := range failing {
		if !FailureLogged("1:M * something else\n"+line+"\n", id) {
			t.Errorf("%q must report the failure", line)
		}
	}
	notAboutIt := "1:M 12 Dec 2026 15:35:43.840 * FAIL message received from " + id + " () about " + other + " ()"
	if FailureLogged(notAboutIt, id) {
		t.Error("a FAIL message sent by the node is not a failure of the node")
	}
	if FailureLogged("1:M * Clear FAIL state for node "+id+" ():replica is reachable again.", id) {
		t.Error("the end of a failure is not a failure")
	}
}
