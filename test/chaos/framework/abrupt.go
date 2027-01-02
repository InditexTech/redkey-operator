// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"

	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// AbruptKind is a fault that gives the Redis node no chance to shut down in an orderly way, unlike
// the deletion of a pod with its grace period, which is what a node drain does.
type AbruptKind string

const (
	// AbruptCrash kills the Redis process with a SIGSEGV (DEBUG SEGFAULT). The kubelet restarts the
	// container in the same pod: same IP, and a node that lost its identity (ephemeral) or reloads
	// its AOF and nodes.conf (persistent).
	AbruptCrash AbruptKind = "crash"
	// AbruptKill force-deletes the pod (grace period 0): Redis ends without handing its shard over (see KillPod), and
	// the StatefulSet creates the pod again with a new IP.
	AbruptKill AbruptKind = "kill"
	// AbruptOOM makes the Redis container exceed its memory limit, so the kernel kills it, and the
	// kubelet restarts it in the same pod.
	AbruptOOM AbruptKind = "oom"
	// AbruptPartition cuts the pod off from the other Redis pods for a while, so it keeps running and
	// serving clients but the cluster cannot reach it, and heals it afterwards.
	AbruptPartition AbruptKind = "partition"
	// AbruptHang blocks the event loop of Redis (DEBUG SLEEP) for longer than its liveness probe allows: the node
	// answers neither clients nor the cluster bus, while its pod stays Running and Ready (the readiness probe is a
	// TCP check, which the kernel answers). The liveness probe restarts the container (redkey-robin#147).
	AbruptHang AbruptKind = "hang"
)

// HangDuration is how long a hang blocks Redis when nothing restarts it: far longer than the liveness probe allows,
// so that a node that comes back before it is because something restarted or replaced it.
const HangDuration = 10 * time.Minute

// ErrPartitionUnsupported means a partition could not be applied: the node does not allow the
// capabilities the fault needs, or the image does not have iptables.
var ErrPartitionUnsupported = errors.New("a network partition cannot be applied to the pods")

// ErrPodReplaced is returned when the pod that a fault was for was recreated before the fault could be applied.
var ErrPodReplaced = errors.New("the pod was replaced")

const (
	// RedisContainer is the name of the Redis container of the pods of a Redkey.
	RedisContainer = "redis"

	partitionApplied      = "PARTITION APPLIED"
	partitionLifted       = "PARTITION LIFTED"
	partitionApplyTimeout = 90 * time.Second
	clusterBusPort        = 16379
	// oomValueSize is the size of the values DEBUG POPULATE writes to fill the memory of a node.
	oomValueSize = 1024
)

// RedisContainerStatus returns the status of the Redis container of a pod.
func RedisContainerStatus(
	ctx context.Context, clientset kubernetes.Interface, namespace, pod string,
) (*corev1.ContainerStatus, error) {
	p, err := clientset.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	for i := range p.Status.ContainerStatuses {
		if p.Status.ContainerStatuses[i].Name == RedisContainer {
			return &p.Status.ContainerStatuses[i], nil
		}
	}
	return nil, fmt.Errorf("pod %s has no status for its %s container", pod, RedisContainer)
}

// RedisRestarts returns how many times the kubelet has restarted the Redis container of a pod.
func RedisRestarts(ctx context.Context, clientset kubernetes.Interface, namespace, pod string) (int32, error) {
	st, err := RedisContainerStatus(ctx, clientset, namespace, pod)
	if err != nil {
		return 0, err
	}
	return st.RestartCount, nil
}

// RestartBackoffReset is how long a container has to run without crashing for the kubelet to forget the back-off of
// its restarts: the delay of each restart of the same container doubles, from 10 s to 5 min, until then.
const RestartBackoffReset = 10 * time.Minute

// AvoidRestartBackoff returns kind, unless it restarts the Redis container in place (a crash or an OOM kill) and the
// kubelet is still backing off the restarts of that container (see RestartBackoffActive): then it returns a kill
// without grace, which recreates the pod and so starts with no back-off (redkey-operator#199).
func AvoidRestartBackoff(kind AbruptKind, st *corev1.ContainerStatus, now time.Time) AbruptKind {
	if (kind == AbruptCrash || kind == AbruptOOM) && RestartBackoffActive(st, RestartBackoffReset, now) {
		return AbruptKill
	}
	return kind
}

// RestartBackoffActive reports whether the kubelet is still backing off the restarts of a container: it was restarted
// before, and either it is not running (it is being restarted) or its current run is younger than reset. The next
// crash of such a container takes the delay that the previous ones built up to be restarted.
func RestartBackoffActive(st *corev1.ContainerStatus, reset time.Duration, now time.Time) bool {
	if st == nil || st.RestartCount == 0 {
		return false
	}
	if running := st.State.Running; running != nil {
		return now.Sub(running.StartedAt.Time) < reset
	}
	return true
}

// Termination is how the previous run of a container ended. Known is false when the kubelet restarted
// the container but did not report how the previous run ended, which it sometimes does not.
type Termination struct {
	Known    bool
	Reason   string
	ExitCode int32
}

// unreportedTerminationGrace is how long WaitRedisRestarted waits, once the container was restarted
// and is Ready, for the kubelet to report how its previous run ended.
var unreportedTerminationGrace = 15 * time.Second

// RestartGuardAnnotation marks the pods of an ephemeral cluster whose Redis container does not start
// again when it is restarted in place: the pod is recreated instead.
const RestartGuardAnnotation = "redkey.inditex.dev/restart-guard"

// RestartGuarded reports whether the pod carries the restart guard.
func RestartGuarded(ctx context.Context, clientset kubernetes.Interface, namespace, pod string) (bool, error) {
	p, err := clientset.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	return p.Annotations[RestartGuardAnnotation] == "true", nil
}

// WaitRedisRestarted waits until the kubelet has restarted the Redis container of a pod more times
// than before, and the pod is Ready again. It returns how the previous run of the container ended,
// which proves how the fault killed it. The kubelet does not always report it (the container status
// has a restart count and no last state): the restart is then taken as the proof, and the Termination
// is not Known.
func WaitRedisRestarted(
	ctx context.Context, clientset kubernetes.Interface, namespace, pod string, before int32, timeout time.Duration,
) (Termination, error) {
	var (
		last       Termination
		restarted  time.Time
		unreported = unreportedTerminationGrace
	)
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		st, err := RedisContainerStatus(ctx, clientset, namespace, pod)
		if err != nil {
			return false, nil
		}
		if st.RestartCount <= before || !st.Ready {
			return false, nil
		}
		if t := st.LastTerminationState.Terminated; t != nil {
			last = Termination{Known: true, Reason: t.Reason, ExitCode: t.ExitCode}
			return true, nil
		}
		if restarted.IsZero() {
			restarted = time.Now()
		}
		return time.Since(restarted) >= unreported, nil
	})
	if err != nil {
		return last, fmt.Errorf("the redis container of %s was not restarted and Ready within %s (restarts before: %d): %w",
			pod, timeout, before, err)
	}
	return last, nil
}

// WaitRedisRestartCount waits until the kubelet has restarted the Redis container of a pod more times than before. It
// does not wait for the pod to be Ready again, as WaitRedisRestarted does: that takes the readiness probe several
// seconds, in which Robin, which only waits for the pod to be up, can go on with the operation (redkey-operator#304).
func WaitRedisRestartCount(
	ctx context.Context, clientset kubernetes.Interface, namespace, pod string, before int32, timeout time.Duration,
) error {
	err := wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, timeout, true, func(ctx context.Context) (bool, error) {
		restarts, err := RedisRestarts(ctx, clientset, namespace, pod)
		return err == nil && restarts > before, nil
	})
	if err != nil {
		return fmt.Errorf("the redis container of %s was not restarted within %s (restarts before: %d): %w",
			pod, timeout, before, err)
	}
	return nil
}

// abruptReply returns an error when the output of a redis-cli command shows that Redis refused it. A
// command that kills the server leaves no reply, and its exec ends with an error, which is expected.
func abruptReply(command, pod, stdout, stderr string) error {
	for _, out := range []string{stdout, stderr} {
		if strings.Contains(out, "ERR ") || strings.Contains(out, "NOAUTH") {
			return fmt.Errorf("%s on %s was refused: %s", command, pod, strings.TrimSpace(out))
		}
	}
	return nil
}

// CrashRedis kills the Redis process of a pod with a SIGSEGV (DEBUG SEGFAULT, which the Redis
// configuration of the chaos clusters allows).
func CrashRedis(ctx context.Context, namespace, pod string) error {
	stdout, stderr, _ := e2e.ExecInPodContext(ctx, namespace, pod, RedisContainer, "redis-cli debug segfault")
	return abruptReply("DEBUG SEGFAULT", pod, stdout, stderr)
}

// hangScript blocks the event loop of the Redis of the pod for HangDuration. It runs in the background of the
// container, so the exec returns at once and the hang does not depend on the connection of the test.
var hangScript = fmt.Sprintf("nohup redis-cli debug sleep %d >/dev/null 2>&1 &", int(HangDuration.Seconds()))

// HangRedis blocks the event loop of the Redis of a pod (see AbruptHang) and waits until it no longer answers PING.
func HangRedis(ctx context.Context, namespace, pod string) error {
	if _, stderr, err := e2e.ExecInPodContext(ctx, namespace, pod, RedisContainer, hangScript); err != nil {
		return fmt.Errorf("hanging the Redis of %s: %w (%s)", pod, err, strings.TrimSpace(stderr))
	}
	return wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 10*time.Second, true,
		func(ctx context.Context) (bool, error) { return !RedisAnswers(ctx, namespace, pod), nil })
}

// HangRedisWhenReplica arms a hang in the Redis of a pod that is a primary now: a loop in the container checks its
// role every 50 ms and blocks its event loop as soon as it is a replica, that is, right after a coordinated failover
// hands its shard to one of its replicas, as in run 50189908213 (redkey-robin#146). Nothing outside the pod could do
// it as fast: Robin recycles the old primary a second or two after the failover. The loop ends with the pod.
func HangRedisWhenReplica(ctx context.Context, namespace, pod string) error {
	script := fmt.Sprintf(`nohup sh -c 'while [ "$(redis-cli role | head -n 1)" = master ]; do sleep 0.05; done; `+
		`redis-cli debug sleep %d' >/dev/null 2>&1 &`, int(HangDuration.Seconds()))
	if _, stderr, err := e2e.ExecInPodContext(ctx, namespace, pod, RedisContainer, script); err != nil {
		return fmt.Errorf("arming a hang in the Redis of %s: %w (%s)", pod, err, strings.TrimSpace(stderr))
	}
	return nil
}

// AOFRewriteKeyDelay is the rdb-key-save-delay, in microseconds per key, that CrashRedisWhenPromoted sets: it slows the
// AOF rewrite that follows a full sync to a couple of seconds with the dataset of the specs.
const AOFRewriteKeyDelay = 100

// CrashRedisWhenPromoted arms a crash in the Redis of a pod that is about to take a shard over: a loop in the
// container waits until the pod is a replica and then until it is a primary, which is right after a coordinated
// failover promotes it, and kills Redis with a SIGSEGV at once, as in run 50564347445 (redkey-robin#187). A persistent
// pod restarts in place, faster than the cluster flags it as failed, with its slots and what its AOF holds. After a
// full sync the AOF only holds the shard once the rewrite that Redis starts then ends, so a failover before that
// brings the pod back with the data from before the sync: the rewrite is slowed with a key save delay (see
// AOFRewriteKeyDelay), because the dataset of the specs is too small to keep it in progress for long. Nothing outside
// the pod could crash it that fast. The loop gives up after two minutes if the pod never takes a shard over, and ends
// with the pod.
func CrashRedisWhenPromoted(ctx context.Context, namespace, pod string, keyDelay int) error {
	script := crashWhenPromotedScript(keyDelay)
	if _, stderr, err := e2e.ExecInPodContext(ctx, namespace, pod, RedisContainer, script); err != nil {
		return fmt.Errorf("arming a crash in the Redis of %s: %w (%s)", pod, err, strings.TrimSpace(stderr))
	}
	return nil
}

// crashWhenPromotedScript is the script that CrashRedisWhenPromoted runs in the container.
func crashWhenPromotedScript(keyDelay int) string {
	// waitFor loops until the role is the given one, for at most two minutes.
	waitFor := `n=0; while [ "$(redis-cli role | head -n 1)" != %s ]; do n=$((n+1)); [ $n -gt 2400 ] && exit 0; ` +
		`sleep 0.05; done; `
	return fmt.Sprintf(`nohup sh -c 'redis-cli config set rdb-key-save-delay %d >/dev/null; `+waitFor+waitFor+
		`redis-cli debug segfault' >/dev/null 2>&1 &`, keyDelay, "slave", "master")
}

// RedisAnswers reports whether the Redis of a pod answers PING within two seconds.
func RedisAnswers(ctx context.Context, namespace, pod string) bool {
	execCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _, err := e2e.ExecInPodContext(execCtx, namespace, pod, RedisContainer, "timeout 2 redis-cli ping")
	return err == nil && strings.TrimSpace(out) != ""
}

// LivenessFailed reports whether the kubelet recorded a failed liveness probe of a pod since a time.
func LivenessFailed(ctx context.Context, clientset kubernetes.Interface, namespace, pod string, since time.Time) bool {
	events, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + pod,
	})
	if err != nil {
		return false
	}
	for _, e := range events.Items {
		last := e.LastTimestamp.Time
		if last.IsZero() {
			last = e.EventTime.Time
		}
		if e.Reason == "Unhealthy" && strings.HasPrefix(e.Message, "Liveness probe failed") &&
			!last.Before(since.Truncate(time.Second)) {
			return true
		}
	}
	return false
}

// KillPod force-deletes a pod (grace period 0), so its container is killed without any chance to shut
// down, and returns the UID the pod had so WaitPodReplaced can tell its replacement apart. When
// endsRedisFirst requires it, Redis is shut down before, which closes its connections as a kill does.
func KillPod(ctx context.Context, clientset kubernetes.Interface, namespace, pod string) (types.UID, error) {
	p, err := clientset.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("getting pod %s before killing it: %w", pod, err)
	}
	uid := p.UID
	if endsRedisFirst(p) {
		// The exec ends with an error when the server is gone before it replies, which is expected.
		const shutdown = "redis-cli shutdown nosave now force"
		stdout, stderr, _ := e2e.ExecInPodContext(ctx, namespace, pod, RedisContainer, shutdown)
		if err := abruptReply("SHUTDOWN", pod, stdout, stderr); err != nil {
			return "", err
		}
	}
	err = clientset.CoreV1().Pods(namespace).Delete(ctx, pod, metav1.DeleteOptions{
		GracePeriodSeconds: ptr.To(int64(0)),
		Preconditions:      &metav1.Preconditions{UID: &uid},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("killing pod %s: %w", pod, err)
	}
	return uid, nil
}

// endsRedisFirst reports whether the Redis of a pod has to end before the pod is force-deleted:
//   - with a preStop hook, which the kubelet runs even on a force delete: the failover hook would hand the shard over;
//   - with a persistent volume: the delete removes the pod before its container has stopped, so its replacement could
//     read the append-only file while the previous Redis still acknowledges writes, which would be lost
//     (redkey-operator#317).
func endsRedisFirst(p *corev1.Pod) bool {
	return slices.ContainsFunc(p.Spec.Containers, func(c corev1.Container) bool {
		return c.Name == RedisContainer && c.Lifecycle != nil && c.Lifecycle.PreStop != nil
	}) || slices.ContainsFunc(p.Spec.Volumes, func(v corev1.Volume) bool { return v.PersistentVolumeClaim != nil })
}

// oomKeys returns how many values of oomValueSize bytes fill twice the memory limit.
func oomKeys(limitBytes int64) int64 {
	return limitBytes*2/oomValueSize + 1
}

// OOMKillRedis makes the Redis container of a pod exceed its memory limit: it lifts maxmemory (so
// Redis does not evict) and fills the memory with DEBUG POPULATE until the kernel kills it. It
// refuses to run on a pod without a memory limit, which would fill the memory of the node.
func OOMKillRedis(ctx context.Context, clientset kubernetes.Interface, namespace, pod string) error {
	p, err := clientset.CoreV1().Pods(namespace).Get(ctx, pod, metav1.GetOptions{})
	if err != nil {
		return err
	}
	var limit int64
	for _, c := range p.Spec.Containers {
		if c.Name == RedisContainer {
			limit = c.Resources.Limits.Memory().Value()
		}
	}
	if limit <= 0 {
		return fmt.Errorf("the %s container of %s has no memory limit: filling its memory would not stop at one",
			RedisContainer, pod)
	}
	cmd := fmt.Sprintf("redis-cli config set maxmemory 0 && redis-cli debug populate %d oom %d",
		oomKeys(limit), oomValueSize)
	stdout, stderr, _ := e2e.ExecInPodContext(ctx, namespace, pod, RedisContainer, cmd)
	return abruptReply("DEBUG POPULATE", pod, stdout, stderr)
}

// RedisPeerIPs returns the IPs of the Running Redis pods of a cluster other than the given one.
func RedisPeerIPs(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName, except string,
) ([]string, error) {
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: RedisPodsSelector(clusterName),
	})
	if err != nil {
		return nil, fmt.Errorf("listing the redis pods: %w", err)
	}
	var ips []string
	for _, p := range pods.Items {
		if p.Name != except && p.DeletionTimestamp == nil && p.Status.PodIP != "" {
			ips = append(ips, p.Status.PodIP)
		}
	}
	return ips, nil
}

// partitionScript is the shell script of the ephemeral container that partitions a pod: it drops all
// the traffic between the pod and the peers, and the one of the cluster bus with any address, which cuts it off from
// the pods created meanwhile too, waits and lifts it. The rules live in the network
// namespace of the pod and are lifted on any exit of the script, so a spec that dies does not leave
// the pod cut off, and they vanish with the pod anyway. The peers are IPs read from the pod status.
func partitionScript(peers []string, duration time.Duration) (string, error) {
	for _, ip := range peers {
		if net.ParseIP(ip) == nil {
			return "", fmt.Errorf("%q is not an IP address", ip)
		}
	}
	return fmt.Sprintf(`ipt=iptables
$ipt -S >/dev/null 2>&1 || ipt=iptables-legacy
peers="%s"
rules() {
  for ip in $peers; do
    $ipt $1 INPUT -s $ip -j DROP && $ipt $1 OUTPUT -d $ip -j DROP || return 1
  done
  for chain in INPUT OUTPUT; do
    for port in --dport --sport; do
      $ipt $1 $chain -p tcp $port %d -j DROP || return 1
    done
  done
}
lift() {
  rules -D 2>/dev/null
}
trap lift EXIT
rules -I || exit 1
echo %s
sleep %d
lift
trap - EXIT
echo %s
`, strings.Join(peers, " "), clusterBusPort, partitionApplied, int(duration.Seconds()), partitionLifted), nil
}

// PartitionHandle is a partition in progress on a pod.
type PartitionHandle struct {
	Namespace string
	Pod       string
	Container string
	clientset kubernetes.Interface
}

func (h *PartitionHandle) logs(ctx context.Context) string {
	raw, err := h.clientset.CoreV1().Pods(h.Namespace).GetLogs(h.Pod, &corev1.PodLogOptions{Container: h.Container}).
		DoRaw(ctx)
	if err != nil {
		return fmt.Sprintf("(no logs: %v)", err)
	}
	return strings.TrimSpace(string(raw))
}

func (h *PartitionHandle) status(ctx context.Context) (*corev1.ContainerStatus, error) {
	p, err := h.clientset.CoreV1().Pods(h.Namespace).Get(ctx, h.Pod, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	for i := range p.Status.EphemeralContainerStatuses {
		if p.Status.EphemeralContainerStatuses[i].Name == h.Container {
			return &p.Status.EphemeralContainerStatuses[i], nil
		}
	}
	return nil, nil
}

// FailureLogged reports whether a Redis log says that the node with the given ID was found to be
// failing: the node marked it itself (quorum reached) or got a FAIL message about it.
func FailureLogged(log, nodeID string) bool {
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "Marking node "+nodeID) || strings.Contains(line, "about "+nodeID) {
			return true
		}
	}
	return false
}

// The evidence that PartitionShown finds of a partition.
const (
	PartitionFlaggedByPeer   = "a peer lists the node as failing"
	PartitionFlaggedByVictim = "the node lists a peer as failing"
)

// PartitionShown tells how the views of the nodes show that the node with victimID is cut off from the
// others, or returns "" when they do not: one of the others lists it as failing (PartitionFlaggedByPeer), or it
// lists as failing one of the others (PartitionFlaggedByVictim; a node that is cut off flags its peers from its
// own side as soon as the traffic is dropped, which does not wait for the majority that a failure needs, and
// a replica may be flagged by none of the primaries for a good while). others are the views of the peers; the
// entry of each one in its own view says who it is. victim is the view of the node.
func PartitionShown(victimID string, others [][]e2e.ClusterNode, victim []e2e.ClusterNode) string {
	peers := map[string]bool{}
	for _, view := range others {
		for _, n := range view {
			if strings.Contains(n.Flags, "myself") {
				peers[n.ID] = true
			}
			if n.ID == victimID && n.IsFailing() {
				return PartitionFlaggedByPeer
			}
		}
	}
	for _, n := range victim {
		if peers[n.ID] && n.IsFailing() {
			return PartitionFlaggedByVictim
		}
	}
	return ""
}

// NodeMarkedFailing reports whether any of the Redis pods logged, since the given time, that the node
// with the given ID is failing. The log keeps what the views of the cluster do not: Robin forgets a
// failed ephemeral node within a second of it being flagged, so the flag may be gone before anyone
// looks for it.
func NodeMarkedFailing(
	ctx context.Context, clientset kubernetes.Interface, namespace string, pods []string, since time.Time, nodeID string,
) bool {
	sinceTime := metav1.NewTime(since)
	for _, pod := range pods {
		raw, err := clientset.CoreV1().Pods(namespace).GetLogs(pod,
			&corev1.PodLogOptions{Container: RedisContainer, SinceTime: &sinceTime}).DoRaw(ctx)
		if err == nil && FailureLogged(string(raw), nodeID) {
			return true
		}
	}
	return false
}

// addEphemeralContainer adds an ephemeral container to a pod. It tries again when the pod changed after it was read,
// which the kubelet does at any time with its status, and returns ErrPodReplaced when it is another pod by then.
func addEphemeralContainer(
	ctx context.Context, clientset kubernetes.Interface, namespace, pod string, container corev1.EphemeralContainer,
) error {
	pods := clientset.CoreV1().Pods(namespace)
	var uid types.UID
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		p, err := pods.Get(ctx, pod, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if uid == "" {
			uid = p.UID
		}
		if p.UID != uid {
			return ErrPodReplaced
		}
		p.Spec.EphemeralContainers = append(p.Spec.EphemeralContainers, container)
		_, err = pods.UpdateEphemeralContainers(ctx, pod, p, metav1.UpdateOptions{})
		return err
	})
}

// PartitionPod cuts a pod off from the peers for the duration, from an ephemeral container of the
// given image (it needs iptables) that shares the network namespace of the pod and has NET_ADMIN.
// It returns once the traffic is being dropped. The ephemeral container lifts the partition by
// itself when the duration ends; Wait waits for that.
//
// It returns ErrPartitionUnsupported, with what the container printed, when the rules cannot be
// applied: the specs skip the partition then instead of failing.
func PartitionPod(
	ctx context.Context, clientset kubernetes.Interface, namespace, pod, image string, peers []string,
	duration time.Duration,
) (*PartitionHandle, error) {
	script, err := partitionScript(peers, duration)
	if err != nil {
		return nil, err
	}
	name := fmt.Sprintf("partition-%x", time.Now().UnixNano()&0xffffff)
	if err := addEphemeralContainer(ctx, clientset, namespace, pod, corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name:            name,
			Image:           image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Command:         []string{"sh", "-c", script},
			SecurityContext: &corev1.SecurityContext{
				RunAsUser:    ptr.To(int64(0)),
				Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN", "NET_RAW"}},
			},
		},
	}); err != nil {
		return nil, fmt.Errorf("adding the ephemeral container to %s: %w", pod, err)
	}

	h := &PartitionHandle{Namespace: namespace, Pod: pod, Container: name, clientset: clientset}
	var failure error
	err = wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, partitionApplyTimeout, true,
		func(ctx context.Context) (bool, error) {
			st, err := h.status(ctx)
			if err != nil || st == nil {
				return false, nil
			}
			if w := st.State.Waiting; w != nil && (w.Reason == "ErrImagePull" || w.Reason == "ImagePullBackOff" ||
				w.Reason == "InvalidImageName" || w.Reason == "CreateContainerError") {
				failure = fmt.Errorf("the ephemeral container cannot start: %s: %s", w.Reason, w.Message)
				return true, nil
			}
			if st.State.Running == nil && st.State.Terminated == nil {
				return false, nil
			}
			out := h.logs(ctx)
			if strings.Contains(out, partitionApplied) {
				return true, nil
			}
			if st.State.Terminated != nil {
				failure = fmt.Errorf("the rules were not applied (exit code %d): %s", st.State.Terminated.ExitCode, out)
				return true, nil
			}
			return false, nil
		})
	if err != nil {
		return nil, fmt.Errorf("the partition of %s was not applied within %s: %w", pod, partitionApplyTimeout, err)
	}
	if failure != nil {
		return nil, fmt.Errorf("%w: %w", ErrPartitionUnsupported, failure)
	}
	return h, nil
}

// Wait waits until the partition has been lifted, and fails if the ephemeral container did not end
// cleanly. A pod that was deleted meanwhile (a scale-down removes it) has no partition left.
func (h *PartitionHandle) Wait(ctx context.Context, timeout time.Duration) error {
	var exit int32
	gone := false
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		st, err := h.status(ctx)
		if apierrors.IsNotFound(err) {
			gone = true
			return true, nil
		}
		if err != nil || st == nil || st.State.Terminated == nil {
			return false, nil
		}
		exit = st.State.Terminated.ExitCode
		return true, nil
	})
	if err != nil {
		return fmt.Errorf("the partition of %s did not end within %s: %w", h.Pod, timeout, err)
	}
	if gone {
		return nil
	}
	if out := h.logs(ctx); exit != 0 || !strings.Contains(out, partitionLifted) {
		return fmt.Errorf("the partition of %s did not end cleanly (exit code %d): %s", h.Pod, exit, out)
	}
	return nil
}
