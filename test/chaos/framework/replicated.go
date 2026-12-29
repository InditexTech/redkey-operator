// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// The specs for clusters with replicas read the live topology and keys with the helpers of the E2E
// framework (roles come from each node's own view, never from StatefulSet ordinals) and add to it
// the control data, the pod faults and the atomic slot migration (ASM) monitor that chaos needs.

const (
	// ControlKeyPrefix prefixes the control keys: ctl:0..ctl:N-1 with value N, written without TTL
	// before a fault and required to exist, with their value, after the recovery.
	ControlKeyPrefix = "ctl"
	// ControlKeyCount is how many control keys the specs write: enough to hit every shard.
	ControlKeyCount = 300
	// ProbeKeyPrefix prefixes the keys of the client probe pod (see e2e.StartWriterPod).
	ProbeKeyPrefix = "probe"
)

// SeedControlKeys writes ctl:0..ctl:count-1 through a cluster-aware redis-cli on the given pod.
func SeedControlKeys(namespace, pod string, count int) error {
	return e2e.InsertKeysBulk(namespace, pod, ControlKeyPrefix, count)
}

// SeedBallast writes keys random keys of size bytes, without TTL, through a cluster-aware
// redis-benchmark on the given pod, so slot migrations and synchronizations move real data.
func SeedBallast(ctx context.Context, namespace, pod string, keys, size int) error {
	cmd := fmt.Sprintf("redis-benchmark --cluster -h 127.0.0.1 -p 6379 -t set -n %d -r 1000000000 -d %d -P 16 -c 8 -q",
		keys, size)
	if _, stderr, err := e2e.ExecInPodContext(ctx, namespace, pod, "", cmd); err != nil {
		return fmt.Errorf("writing %d ballast keys of %d bytes from %s: %w (stderr: %s)", keys, size, pod, err, stderr)
	}
	return nil
}

// MissingControlKeys returns the control keys that the slot-owning primaries do not serve with
// their value.
func MissingControlKeys(ctx context.Context, c client.Client, namespace, clusterName string) ([]string, error) {
	values, err := e2e.ReadClusterKeys(ctx, c, namespace, clusterName, ControlKeyPrefix+":*")
	if err != nil {
		return nil, err
	}
	indexes := make([]int, ControlKeyCount)
	for i := range indexes {
		indexes[i] = i
	}
	return e2e.MissingKeys(values, ControlKeyPrefix, indexes), nil
}

// controlKeyCount returns how many control keys the Redis node of a pod holds.
func controlKeyCount(ctx context.Context, namespace, pod string) (int, error) {
	stdout, stderr, err := e2e.ExecInPodContext(ctx, namespace, pod, "",
		fmt.Sprintf("redis-cli --scan --pattern '%s:*' | wc -l", ControlKeyPrefix))
	if err != nil {
		return 0, fmt.Errorf("counting control keys on %s: %w (stderr: %s)", pod, err, stderr)
	}
	n, err := strconv.Atoi(strings.TrimSpace(stdout))
	if err != nil {
		return 0, fmt.Errorf("counting control keys on %s: unexpected output %q", pod, stdout)
	}
	return n, nil
}

// ReplicaControlKeyGaps returns a description for every replica that holds fewer control keys than
// its primary: a replica that has not completed its synchronization, or lost its copy.
func ReplicaControlKeyGaps(ctx context.Context, c client.Client, namespace, clusterName string) ([]string, error) {
	t, err := e2e.GetTopology(ctx, c, namespace, clusterName)
	if err != nil {
		return nil, err
	}
	var gaps []string
	for _, owner := range t.SlotOwners() {
		want, err := controlKeyCount(ctx, namespace, owner.Pod)
		if err != nil {
			return nil, err
		}
		for _, replica := range t.ReplicasOf(owner.Myself.ID) {
			got, err := controlKeyCount(ctx, namespace, replica.Pod)
			if err != nil {
				return nil, err
			}
			if got != want {
				gaps = append(gaps, fmt.Sprintf("%s holds %d of the %d control keys of its primary %s",
					replica.Pod, got, want, owner.Pod))
			}
		}
	}
	return gaps, nil
}

// PodUID returns the UID of a pod, or an error if it does not exist.
func PodUID(ctx context.Context, clientset kubernetes.Interface, namespace, name string) (types.UID, error) {
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return pod.UID, nil
}

// PodServing reports whether a pod is there to be hit by a fault: it exists, it is not being deleted and it is
// running. A pod that an upgrade is recycling or a scale is removing is none of those, and a fault chosen from a
// topology read a moment before cannot be injected on it (redkey-operator#265).
func PodServing(ctx context.Context, clientset kubernetes.Interface, namespace, name string) (bool, error) {
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return pod.DeletionTimestamp.IsZero() && pod.Status.Phase == corev1.PodRunning, nil
}

// DeletePodNamed deletes a pod with its normal grace period, as a drain or a deletion would, and
// returns the UID it had so WaitPodReplaced can tell the replacement apart.
func DeletePodNamed(ctx context.Context, clientset kubernetes.Interface, namespace, name string) (types.UID, error) {
	uid, err := PodUID(ctx, clientset, namespace, name)
	if err != nil {
		return "", fmt.Errorf("getting pod %s before deleting it: %w", name, err)
	}
	if err := clientset.CoreV1().Pods(namespace).Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	}); err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("deleting pod %s: %w", name, err)
	}
	return uid, nil
}

// holdFinalizer keeps a pod that HoldPodTerminating deletes in the API.
const holdFinalizer = "chaos.redkey.inditex.dev/hold"

// HoldPodTerminating deletes a pod with its grace period and keeps it Terminating, by a finalizer, until release is
// called: its containers stop, as in a node drain whose pod takes long to go, and the StatefulSet does not create it
// again meanwhile. It returns the UID the pod had and release, which removes the finalizer (and is safe to call
// twice, also from a cleanup).
func HoldPodTerminating(
	ctx context.Context, clientset kubernetes.Interface, namespace, name string,
) (types.UID, func() error, error) {
	patch := []byte(fmt.Sprintf(`{"metadata":{"finalizers":[%q]}}`, holdFinalizer))
	if _, err := clientset.CoreV1().Pods(namespace).Patch(ctx, name, types.MergePatchType, patch,
		metav1.PatchOptions{}); err != nil {
		return "", nil, fmt.Errorf("adding a finalizer to pod %s: %w", name, err)
	}
	release := func() error {
		_, err := clientset.CoreV1().Pods(namespace).Patch(context.WithoutCancel(ctx), name, types.MergePatchType,
			[]byte(`{"metadata":{"finalizers":null}}`), metav1.PatchOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	uid, err := DeletePodNamed(ctx, clientset, namespace, name)
	if err != nil {
		return "", release, err
	}
	return uid, release, nil
}

// WaitPodReplaced waits until a pod with the given name exists with a UID other than old and its Redis answers: the
// StatefulSet recreated it. It does not wait for Ready: with spec.availability.readiness no pod is Ready while a shard
// is degraded, which specs keep it on purpose.
func WaitPodReplaced(
	ctx context.Context, clientset kubernetes.Interface, namespace, name string, old types.UID, timeout time.Duration,
) error {
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return pod.UID != old && pod.DeletionTimestamp == nil && redisAnswers(ctx, namespace, name), nil
	})
	if err != nil {
		return fmt.Errorf("pod %s was not replaced by a pod whose Redis answers (old UID %s): %w", name, old, err)
	}
	return nil
}

// WaitPodReady waits until Kubernetes considers a pod Ready.
func WaitPodReady(
	ctx context.Context, clientset kubernetes.Interface, namespace, name string, timeout time.Duration,
) error {
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		}), nil
	})
	if err != nil {
		return fmt.Errorf("pod %s did not become Ready: %w", name, err)
	}
	return nil
}

// ReplicaSynced returns an error unless the Redis of the pod is a replica with its link up and no sync in progress.
func ReplicaSynced(ctx context.Context, namespace, pod string) error {
	stdout, _, err := e2e.ExecInPodContext(ctx, namespace, pod, "", "redis-cli info replication")
	if err != nil {
		return fmt.Errorf("reading the replication of pod %s: %w", pod, err)
	}
	for _, want := range []string{"role:slave", "master_link_status:up", "master_sync_in_progress:0"} {
		if !strings.Contains(stdout, want) {
			return fmt.Errorf("pod %s is not a synced replica: missing %s", pod, want)
		}
	}
	return nil
}

func redisAnswers(ctx context.Context, namespace, pod string) bool {
	execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stdout, _, err := e2e.ExecInPodContext(execCtx, namespace, pod, "", "redis-cli ping")
	return err == nil && strings.TrimSpace(stdout) == "PONG"
}

// PVCUID returns the UID of the PersistentVolumeClaim the StatefulSet created for a pod.
func PVCUID(ctx context.Context, clientset kubernetes.Interface, namespace, podName string) (types.UID, error) {
	pvc, err := clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx, "data-"+podName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("getting the PVC of pod %s: %w", podName, err)
	}
	return pvc.UID, nil
}

// PodNode returns the name of the node a pod is scheduled on.
func PodNode(ctx context.Context, clientset kubernetes.Interface, namespace, name string) (string, error) {
	pod, err := clientset.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	return pod.Spec.NodeName, nil
}

// MigrationTask is an atomic slot migration task as reported by CLUSTER MIGRATION STATUS ALL.
type MigrationTask struct {
	Pod         string // pod that reported the task
	ID          string
	State       string
	Operation   string
	Source      string // node ID
	Destination string // node ID
	Slots       string
}

func (m MigrationTask) String() string {
	return fmt.Sprintf("%s: task %s %s state=%s slots=%s source=%s destination=%s",
		m.Pod, m.ID, m.Operation, m.State, m.Slots, m.Source, m.Destination)
}

// Done reports whether the task no longer moves data: it completed, was canceled or failed.
func (m MigrationTask) Done() bool { return migrationDone(m.State) }

// migrationDone lists the states of a task that no longer moves data.
func migrationDone(state string) bool {
	switch strings.ToLower(state) {
	case "completed", "canceled", "cancelled", "failed":
		return true
	}
	return false
}

// ParseMigrationStatus parses the output of redis-cli CLUSTER MIGRATION STATUS ALL run without a
// terminal: a flat list of lines alternating field names and values, one run of fields per task.
func ParseMigrationStatus(pod, output string) []MigrationTask {
	var tasks []MigrationTask
	lines := strings.Split(strings.TrimSpace(output), "\n")
	for i := 0; i+1 < len(lines); i++ {
		field := strings.TrimSpace(lines[i])
		value := strings.TrimSpace(lines[i+1])
		switch field {
		case "id":
			tasks = append(tasks, MigrationTask{Pod: pod, ID: value})
		case "state", "operation", "source", "destination", "slots":
			if len(tasks) == 0 {
				continue
			}
			t := &tasks[len(tasks)-1]
			switch field {
			case "state":
				t.State = value
			case "operation":
				t.Operation = value
			case "source":
				t.Source = value
			case "destination":
				t.Destination = value
			case "slots":
				t.Slots = value
			}
		}
	}
	return tasks
}

// ActiveMigrationTasks returns the atomic slot migration tasks that are still moving data on the
// live Redis pods of the cluster. Pods that cannot be queried are skipped.
func ActiveMigrationTasks(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string,
) ([]MigrationTask, error) {
	tasks, err := MigrationTasks(ctx, clientset, namespace, clusterName)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(tasks, func(t MigrationTask) bool { return migrationDone(t.State) }), nil
}

// MigrationTasks returns every atomic slot migration task that the live Redis pods of the cluster list, finished ones
// included: a node keeps the tasks that it ran, so they tell whether an operation moved slots. Pods that cannot be
// queried are skipped.
func MigrationTasks(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string,
) ([]MigrationTask, error) {
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: RedisPodsSelector(clusterName),
	})
	if err != nil {
		return nil, err
	}
	var tasks []MigrationTask
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		stdout, _, err := e2e.ExecInPodContext(execCtx, namespace, pod.Name, "", "redis-cli cluster migration status all")
		cancel()
		if err != nil {
			continue
		}
		tasks = append(tasks, ParseMigrationStatus(pod.Name, stdout)...)
	}
	return tasks, nil
}
