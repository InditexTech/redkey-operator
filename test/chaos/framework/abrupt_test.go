// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

func TestRestartBackoffActive(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	running := func(restarts int32, startedAgo time.Duration) *corev1.ContainerStatus {
		return &corev1.ContainerStatus{
			RestartCount: restarts,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
				StartedAt: metav1.NewTime(now.Add(-startedAgo)),
			}},
		}
	}

	waiting := &corev1.ContainerStatus{RestartCount: 2, State: corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
	}}
	terminated := &corev1.ContainerStatus{RestartCount: 1, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 139},
	}}

	for name, tc := range map[string]struct {
		status *corev1.ContainerStatus
		want   bool
	}{
		"no status":                 {nil, false},
		"never restarted":           {running(0, 3*time.Hour), false},
		"restarted two minutes ago": {running(1, 2*time.Minute), true},
		"restarted four times in the last minutes":     {running(4, time.Minute), true},
		"restarted just under the reset":               {running(2, RestartBackoffReset-time.Second), true},
		"restarted eleven minutes ago":                 {running(3, 11*time.Minute), false},
		"restarted a long time ago":                    {running(7, 5*time.Hour), false},
		"being restarted now: waiting for the kubelet": {waiting, true},
		"terminated and not restarted yet":             {terminated, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := RestartBackoffActive(tc.status, RestartBackoffReset, now); got != tc.want {
				t.Errorf("RestartBackoffActive = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAvoidRestartBackoff(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	restarted := func(startedAgo time.Duration) *corev1.ContainerStatus {
		return &corev1.ContainerStatus{RestartCount: 2, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
			StartedAt: metav1.NewTime(now.Add(-startedAgo)),
		}}}
	}
	never := &corev1.ContainerStatus{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
		StartedAt: metav1.NewTime(now.Add(-time.Hour)),
	}}}

	for name, tc := range map[string]struct {
		kind   AbruptKind
		status *corev1.ContainerStatus
		want   AbruptKind
	}{
		"a crash of a container that never restarted":             {AbruptCrash, never, AbruptCrash},
		"an OOM kill of a container that never restarted":         {AbruptOOM, never, AbruptOOM},
		"a crash of a container restarted two minutes ago":        {AbruptCrash, restarted(2 * time.Minute), AbruptKill},
		"an OOM kill of a container restarted two minutes ago":    {AbruptOOM, restarted(2 * time.Minute), AbruptKill},
		"a crash of a container restarted eleven minutes ago":     {AbruptCrash, restarted(11 * time.Minute), AbruptCrash},
		"a kill does not depend on the container":                 {AbruptKill, restarted(time.Minute), AbruptKill},
		"a partition does not depend on the container":            {AbruptPartition, restarted(time.Minute), AbruptPartition},
		"a graceful fault does not depend on the container":       {"", restarted(time.Minute), ""},
		"without the status of the container nothing is replaced": {AbruptCrash, nil, AbruptCrash},
	} {
		t.Run(name, func(t *testing.T) {
			if got := AvoidRestartBackoff(tc.kind, tc.status, now); got != tc.want {
				t.Errorf("AvoidRestartBackoff(%q) = %q, want %q", tc.kind, got, tc.want)
			}
		})
	}
}

func TestPartitionScript(t *testing.T) {
	script, err := partitionScript([]string{"10.244.0.5", "10.244.0.6"}, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`peers="10.244.0.5 10.244.0.6"`,
		"$port 16379",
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

func TestWaitRedisRestartCount(t *testing.T) {
	pod := redisPod(2, nil)
	pod.Status.ContainerStatuses[0].Ready = false
	cs := fake.NewSimpleClientset(pod)

	if err := WaitRedisRestartCount(context.Background(), cs, "ns", "redis-cluster-0", 1, 5*time.Second); err != nil {
		t.Errorf("a restarted container that is not Ready yet must be accepted: %v", err)
	}
	if err := WaitRedisRestartCount(context.Background(), cs, "ns", "redis-cluster-0", 2, time.Second); err == nil {
		t.Error("the restart count did not change: it must time out")
	}
}

func TestEndsRedisFirst(t *testing.T) {
	hook := &corev1.Lifecycle{PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{}}}
	redis := corev1.Container{Name: RedisContainer}
	redisWithHook := corev1.Container{Name: RedisContainer, Lifecycle: hook}
	empty := corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	claim := corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}}
	for name, tc := range map[string]struct {
		container corev1.Container
		volume    corev1.VolumeSource
		want      bool
	}{
		"ephemeral without a hook":             {redis, empty, false},
		"ephemeral with a hook":                {redisWithHook, empty, true},
		"persistent without a hook":            {redis, claim, true},
		"ephemeral with a hook of another one": {corev1.Container{Name: "sidecar", Lifecycle: hook}, empty, false},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{
				Containers: []corev1.Container{tc.container},
				Volumes:    []corev1.Volume{{Name: "config"}, {Name: "data", VolumeSource: tc.volume}},
			}}
			if got := endsRedisFirst(pod); got != tc.want {
				t.Errorf("endsRedisFirst = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAddEphemeralContainer(t *testing.T) {
	conflict := apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "redis-cluster-0", errors.New("modified"))
	// run adds a container to a pod whose first update is refused; refused is called then, with the pod in the cluster.
	run := func(t *testing.T, refusal error, refused func(cs *fake.Clientset)) (*corev1.Pod, error) {
		t.Helper()
		pod := redisPod(0, nil)
		pod.UID = "first"
		cs := fake.NewSimpleClientset(pod)
		once := false
		cs.PrependReactor("update", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if once {
				return false, nil, nil
			}
			once = true
			if refused != nil {
				refused(cs)
			}
			return true, nil, refusal
		})
		err := addEphemeralContainer(context.Background(), cs, "ns", "redis-cluster-0", corev1.EphemeralContainer{
			EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "partition"},
		})
		got, getErr := cs.CoreV1().Pods("ns").Get(context.Background(), "redis-cluster-0", metav1.GetOptions{})
		if getErr != nil {
			t.Fatal(getErr)
		}
		return got, err
	}

	t.Run("tries again when the pod changed", func(t *testing.T) {
		pod, err := run(t, conflict, nil)
		if err != nil || len(pod.Spec.EphemeralContainers) != 1 {
			t.Fatalf("got %v with %d containers, want the container added", err, len(pod.Spec.EphemeralContainers))
		}
	})
	t.Run("leaves the pod that replaced it alone", func(t *testing.T) {
		pod, err := run(t, conflict, func(cs *fake.Clientset) {
			replacement := redisPod(0, nil)
			replacement.UID = "second"
			if err := cs.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), replacement, "ns"); err != nil {
				t.Fatal(err)
			}
		})
		if !errors.Is(err, ErrPodReplaced) || len(pod.Spec.EphemeralContainers) != 0 {
			t.Fatalf("got %v with %d containers, want ErrPodReplaced", err, len(pod.Spec.EphemeralContainers))
		}
	})
	t.Run("does not try again after another error", func(t *testing.T) {
		refusal := apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "redis-cluster-0", errors.New("no"))
		if _, err := run(t, refusal, nil); !apierrors.IsForbidden(err) {
			t.Fatalf("got %v, want the error of the update", err)
		}
	})
}

func TestPartitionShown(t *testing.T) {
	const victim, peerA, peerB = "victim-id", "peer-a", "peer-b"
	view := func(entries ...e2e.ClusterNode) []e2e.ClusterNode { return entries }
	node := func(id, flags string) e2e.ClusterNode { return e2e.ClusterNode{ID: id, Flags: flags} }

	healthyA := view(node(peerA, "myself,master"), node(peerB, "master"), node(victim, "slave"))
	healthyB := view(node(peerB, "myself,master"), node(peerA, "master"), node(victim, "slave"))
	healthyVictim := view(node(victim, "myself,slave"), node(peerA, "master"), node(peerB, "master"))

	if PartitionShown(victim, [][]e2e.ClusterNode{healthyA, healthyB}, healthyVictim) != "" {
		t.Fatal("a cluster that sees itself fine shows no partition")
	}

	suspected := view(node(peerA, "myself,master"), node(peerB, "master"), node(victim, "slave,fail?"))
	byPeer := PartitionShown(victim, [][]e2e.ClusterNode{suspected, healthyB}, healthyVictim)
	if byPeer != PartitionFlaggedByPeer {
		t.Errorf("a peer that lists the node as failing shows the partition, got %q", byPeer)
	}
	cutOff := view(node(victim, "myself,slave"), node(peerA, "master,fail?"), node(peerB, "master"))
	if got := PartitionShown(victim, [][]e2e.ClusterNode{healthyA, healthyB}, cutOff); got != PartitionFlaggedByVictim {
		t.Errorf("the node listing a peer as failing shows the partition, from its own side, got %q", got)
	}
	// An entry that is not a peer, for instance a ghost of a node that is gone, proves nothing.
	ghost := view(node(victim, "myself,slave"), node(peerA, "master"), node("ghost-id", "master,fail"))
	if got := PartitionShown(victim, [][]e2e.ClusterNode{healthyA, healthyB}, ghost); got != "" {
		t.Errorf("a failing entry that is not a peer is not the partition, got %q", got)
	}
	// A node that carries nofailover is not failing (redkey-operator#282).
	kept := view(node(peerA, "myself,master"), node(peerB, "master,nofailover"), node(victim, "slave,nofailover"))
	keptVictim := view(node(victim, "myself,slave,nofailover"), node(peerA, "master"), node(peerB, "master,nofailover"))
	if got := PartitionShown(victim, [][]e2e.ClusterNode{kept, healthyB}, keptVictim); got != "" {
		t.Errorf("nofailover is not a failure flag, got %q", got)
	}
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

// The script runs in the container, where a quoting mistake would only show as a spec that never crashes anything:
// it has to be valid for a shell, wait for the pod to be a replica and then a primary, and only then crash Redis.
func TestCrashWhenPromotedScript(t *testing.T) {
	script := crashWhenPromotedScript(100)

	if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("the script is not valid for a shell: %v\n%s\n%s", err, out, script)
	}
	asReplica := strings.Index(script, "!= slave")
	asPrimary := strings.Index(script, "!= master")
	crash := strings.Index(script, "debug segfault")
	if asReplica < 0 || asPrimary < asReplica || crash < asPrimary {
		t.Errorf("the script must wait for a replica, then for a primary, then crash Redis:\n%s", script)
	}
	if !strings.Contains(script, "rdb-key-save-delay 100") {
		t.Errorf("the script does not slow the AOF rewrite:\n%s", script)
	}
}
