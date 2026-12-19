// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
	e2e "github.com/inditextech/redkey-operator/test/e2e/framework"
)

// EnvArtifactsDir is the directory where the suite records the logs and events of each namespace while its spec runs,
// and a snapshot of the cluster when the spec fails (redkey-operator#207). Empty records into a temporary directory.
const EnvArtifactsDir = "CHAOS_ARTIFACTS_DIR"

const (
	// recorderPollInterval is how often the recorder looks for new containers and events.
	recorderPollInterval = 2 * time.Second
	// recorderEventsInterval is how often it reads the events, which Kubernetes keeps for an hour.
	recorderEventsInterval = 15 * time.Second
	// recorderMaxFileBytes bounds the log of one container, so a runaway one does not fill the artifact.
	recorderMaxFileBytes = 64 << 20
	// snapshotExecTimeout bounds the commands the snapshot runs in a Redis pod (each redis-cli has its own 5s
	// timeout); a node that hangs must not stop the snapshot.
	snapshotExecTimeout = 30 * time.Second
)

// ArtifactsDir returns the directory of EnvArtifactsDir. When it is not set, it is a temporary directory of the
// process: the end-of-spec invariants read the logs of Robin and Redis from the recording (#211), and the recording of
// a spec that passes is removed anyway. It is "" only when that directory cannot be created.
func ArtifactsDir() string {
	if dir := os.Getenv(EnvArtifactsDir); dir != "" {
		return dir
	}
	tempArtifactsOnce.Do(func() {
		if dir, err := os.MkdirTemp("", "redkey-chaos-"); err == nil {
			tempArtifactsDir = dir
		}
	})
	return tempArtifactsDir
}

var (
	tempArtifactsOnce sync.Once
	tempArtifactsDir  string
)

// RemoveTempArtifactsDirIfEmpty removes the temporary directory of ArtifactsDir when no failed spec left a recording
// in it.
func RemoveTempArtifactsDirIfEmpty() {
	if tempArtifactsDir != "" {
		_ = os.Remove(tempArtifactsDir) // fails, and keeps it, when it is not empty
	}
}

// NamespaceRecorder follows the logs of every container of every pod of a namespace, and its events, into files, from
// the moment it starts. The artifacts of a failed spec used to be collected at the end of the job, from the
// namespace it left: a pod that was deleted or recreated had lost its logs (the Redis container of a node that hung,
// the Robin that a fault restarted), the events had expired, and the state was the one at the end, not at the failure.
type NamespaceRecorder struct {
	namespace string
	dir       string
	clientset kubernetes.Interface
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	mu        sync.Mutex
	following map[string]bool
	events    map[string]string
}

// StartNamespaceRecorder starts recording the namespace under ArtifactsDir()/<namespace>. It returns nil, which
// every method accepts, when there is no directory to record into.
func StartNamespaceRecorder(ctx context.Context, clientset kubernetes.Interface, namespace string) *NamespaceRecorder {
	base := ArtifactsDir()
	if base == "" {
		return nil
	}
	dir := filepath.Join(base, namespace)
	if err := os.MkdirAll(filepath.Join(dir, "logs"), 0o755); err != nil {
		return nil
	}
	rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	r := &NamespaceRecorder{
		namespace: namespace, dir: dir, clientset: clientset, cancel: cancel,
		following: map[string]bool{}, events: map[string]string{},
	}
	r.wg.Add(1)
	go r.run(rctx)
	return r
}

// Dir returns the directory the recorder writes to, or "" for a nil recorder.
func (r *NamespaceRecorder) Dir() string {
	if r == nil {
		return ""
	}
	return r.dir
}

// Stop stops following the logs and the events, and waits for every file to be closed.
func (r *NamespaceRecorder) Stop() {
	if r == nil {
		return
	}
	r.cancel()
	r.wg.Wait()
}

// Discard stops the recorder and removes what it recorded: the spec passed and nobody needs it.
func (r *NamespaceRecorder) Discard() {
	if r == nil {
		return
	}
	r.Stop()
	_ = os.RemoveAll(r.dir)
}

func (r *NamespaceRecorder) run(ctx context.Context) {
	defer r.wg.Done()
	nextEvents := time.Time{}
	ticker := time.NewTicker(recorderPollInterval)
	defer ticker.Stop()
	for {
		r.followNewContainers(ctx)
		if time.Now().After(nextEvents) {
			r.recordEvents(ctx)
			nextEvents = time.Now().Add(recorderEventsInterval)
		}
		select {
		case <-ctx.Done():
			// The events of the last seconds are the ones closest to a failure.
			r.recordEvents(context.WithoutCancel(ctx))
			return
		case <-ticker.C:
		}
	}
}

// containerTarget is one run of a container: a pod, by UID, a container and its restart count.
type containerTarget struct {
	pod, uid, container string
	restarts            int32
}

func (t containerTarget) key() string {
	return fmt.Sprintf("%s/%s/%d", t.uid, t.container, t.restarts)
}

// file is the name of the log of the target: a pod that is recreated with the same name has another UID, and a
// container that restarts has another restart count, so neither overwrites the log of the one before.
func (t containerTarget) file() string {
	uid := t.uid
	if len(uid) > 8 {
		uid = uid[:8]
	}
	return fmt.Sprintf("%s_%s_%s_r%d.log", t.pod, uid, t.container, t.restarts)
}

// containerTargets returns the runs of containers that have started in the pods: running, or terminated.
func containerTargets(pods []corev1.Pod) []containerTarget {
	var targets []containerTarget
	for i := range pods {
		pod := &pods[i]
		for _, cs := range slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses,
			pod.Status.EphemeralContainerStatuses) {
			if cs.State.Running == nil && cs.State.Terminated == nil {
				continue
			}
			targets = append(targets, containerTarget{
				pod: pod.Name, uid: string(pod.UID), container: cs.Name, restarts: cs.RestartCount,
			})
		}
	}
	return targets
}

func (r *NamespaceRecorder) followNewContainers(ctx context.Context) {
	pods, err := r.clientset.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	for _, t := range containerTargets(pods.Items) {
		r.mu.Lock()
		started := r.following[t.key()]
		r.following[t.key()] = true
		r.mu.Unlock()
		if started {
			continue
		}
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.follow(ctx, t)
		}()
	}
}

// follow writes the log of one run of a container, from its start, until the container stops or the recorder does.
func (r *NamespaceRecorder) follow(ctx context.Context, t containerTarget) {
	stream, err := r.clientset.CoreV1().Pods(r.namespace).GetLogs(t.pod, &corev1.PodLogOptions{
		Container: t.container, Follow: true, Timestamps: true,
	}).Stream(ctx)
	if err != nil {
		return
	}
	defer func() { _ = stream.Close() }()
	f, err := os.Create(filepath.Join(r.dir, "logs", t.file()))
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = copyBounded(f, stream, recorderMaxFileBytes)
}

// copyBounded copies src to dst up to limit bytes, and then writes a line that says the rest was dropped.
func copyBounded(dst io.Writer, src io.Reader, limit int64) (int64, error) {
	n, err := io.Copy(dst, io.LimitReader(src, limit))
	if err == nil && n == limit {
		_, _ = fmt.Fprintf(dst, "\n[chaos recorder: the log was cut at %d bytes]\n", limit)
	}
	return n, err
}

// recordEvents appends to events.log the events of the namespace that are new or changed since the previous read.
func (r *NamespaceRecorder) recordEvents(ctx context.Context) {
	list, err := r.clientset.CoreV1().Events(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return
	}
	lines := r.newEventLines(list.Items)
	if len(lines) == 0 {
		return
	}
	f, err := os.OpenFile(filepath.Join(r.dir, "events.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	w := bufio.NewWriter(f)
	for _, l := range lines {
		_, _ = w.WriteString(l + "\n")
	}
	_ = w.Flush()
}

// newEventLines formats the events that the recorder has not written yet, or that changed (an event that repeats
// keeps its UID and raises its count), oldest first.
func (r *NamespaceRecorder) newEventLines(events []corev1.Event) []string {
	sort.SliceStable(events, func(i, j int) bool { return eventTime(events[i]).Before(eventTime(events[j])) })
	r.mu.Lock()
	defer r.mu.Unlock()
	var lines []string
	for _, e := range events {
		if version, seen := r.events[string(e.UID)]; seen && version == e.ResourceVersion {
			continue
		}
		r.events[string(e.UID)] = e.ResourceVersion
		lines = append(lines, fmt.Sprintf("%s %s %s %s/%s count=%d %s", eventTime(e).UTC().Format(time.RFC3339),
			e.Type, e.Reason, strings.ToLower(e.InvolvedObject.Kind), e.InvolvedObject.Name, max(e.Count, 1),
			strings.TrimSpace(e.Message)))
	}
	return lines
}

func eventTime(e corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.CreationTimestamp.Time
}

// WriteFailureSnapshot writes, under dir/snapshot, the state of the namespace at the moment a spec failed: the Redkey
// and its RedkeyConfigs, the pods and the events, and, for every Redis pod, CLUSTER INFO, CLUSTER NODES and CLUSTER
// MIGRATION STATUS ALL, or, when its Redis does not answer, the state and the wait channel of its redis-server
// process, which tell a process that is blocked from one that is busy. Every part is best effort.
func WriteFailureSnapshot(
	ctx context.Context, c client.Client, clientset kubernetes.Interface, namespace, clusterName, dir string,
) {
	if dir == "" {
		return
	}
	snap := filepath.Join(dir, "snapshot")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		return
	}
	writeFile := func(name, content string) {
		_ = os.WriteFile(filepath.Join(snap, name), []byte(content), 0o644)
	}
	writeJSON := func(name string, v any) {
		if obj, ok := v.(metav1.Object); ok {
			obj.SetManagedFields(nil)
		}
		if raw, err := json.MarshalIndent(v, "", "  "); err == nil {
			writeFile(name, string(raw))
		}
	}
	writeFile("time.txt", time.Now().UTC().Format(time.RFC3339Nano)+"\n")

	rk := &redkeyv1beta1.Redkey{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: clusterName}, rk); err == nil {
		writeJSON("redkey.json", rk)
	}
	configs := &redkeyv1beta1.RedkeyConfigList{}
	if err := c.List(ctx, configs, client.InNamespace(namespace)); err == nil {
		for i := range configs.Items {
			configs.Items[i].ManagedFields = nil
		}
		writeJSON("redkeyconfigs.json", configs)
	}
	if pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		for i := range pods.Items {
			pods.Items[i].ManagedFields = nil
		}
		writeJSON("pods.json", pods)
	}
	if events, err := clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{}); err == nil {
		writeJSON("events.json", events)
	}

	redis, err := clientset.CoreV1().Pods(namespace).List(ctx,
		metav1.ListOptions{LabelSelector: RedisPodsSelector(clusterName)})
	if err != nil {
		return
	}
	for i := range redis.Items {
		pod := &redis.Items[i]
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		writeFile("redis-"+pod.Name+".txt", redisSnapshot(ctx, namespace, pod.Name))
	}
}

// redisSnapshotScript prints what a Redis node says about the cluster, or, when it does not answer, the state of its
// redis-server process.
const redisSnapshotScript = `if [ "$(timeout 5 redis-cli ping 2>&1)" = PONG ]; then
  for c in "cluster info" "cluster nodes" "cluster migration status all" "info replication"; do
    echo "### $c"; timeout 5 redis-cli $c 2>&1; echo
  done
else
  echo "### redis does not answer PING"
  for p in /proc/[0-9]*; do
    [ "$(cat "$p/comm" 2>/dev/null)" = redis-server ] || continue
    echo "### $p: $(tr '\0' ' ' < "$p/cmdline" 2>/dev/null)"
    grep -E '^(State|VmRSS|Threads|voluntary_ctxt_switches|nonvoluntary_ctxt_switches)' "$p/status"
    echo "wchan: $(cat "$p/wchan" 2>/dev/null)"
  done
fi`

func redisSnapshot(ctx context.Context, namespace, pod string) string {
	execCtx, cancel := context.WithTimeout(ctx, snapshotExecTimeout)
	defer cancel()
	stdout, stderr, err := e2e.ExecInPodContext(execCtx, namespace, pod, RedisContainer, redisSnapshotScript)
	if err != nil {
		return fmt.Sprintf("%s\n### exec failed: %v\n%s", stdout, err, stderr)
	}
	return stdout
}
