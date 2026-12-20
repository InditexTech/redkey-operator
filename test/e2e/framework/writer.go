// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	writerDir       = "/writer"
	writerStopFile  = writerDir + "/stop"
	writerLogFile   = writerDir + "/log"
	writerDoneLine  = "DONE"
	writerStopLimit = time.Minute
	// writerSampleErrors is how many error lines WriterResult keeps for the logs.
	writerSampleErrors = 10
)

// ErrWriterHistoryIncomplete is returned when the log of a writer does not start at its first write, so a window or the
// check of the acknowledged writes would be computed from part of the history (redkey-operator#206).
var ErrWriterHistoryIncomplete = errors.New("the writer log does not start at write 0")

// writerScript writes prefix:i = i with a cluster-aware redis-cli, one key per invocation, printing
// "ACK i <ms>" when the SET replied OK and "ERR i <ms> <seed> <reply>" otherwise, where <ms> is the
// Unix time in milliseconds at which the SET returned, until the stop file exists.
// It then prints DONE and stays alive so its logs can be read. Like a cluster client, it bootstraps
// from a seed of the cluster's Service that reports cluster_state:ok, and picks another one after
// an error: the headless Service also publishes pods that have not joined the cluster yet, which
// answer every key with CLUSTERDOWN, and redis-cli would otherwise stick to the pod whose IP is
// closest to its own. It also publishes the pods that are being deleted, and once the network of one
// is gone a connection to its address is dropped, not refused, so the search for a seed gives up on an
// address after a connection timeout of 300 ms (-t 0.3, about 0.6 s in all) instead of the 2 s bound
// of the command: with 2 s, every dead address that the shuffle picked added 2 s to the time without an
// acknowledged write, which measured the probe and not the cluster (redkey-operator#239).
//
// Every line also goes to a file of the pod, which is what the results are read from: the kubelet rotates the
// container log at 10 MiB, about 2.6 hours of writes, and the API serves only the current file, so a soak longer
// than that lost the start of its history (redkey-operator#206). The container log stays for the diagnostics.
const writerScript = `set -f
i=0
seed=""
while [ ! -f %[1]s ]; do
  if [ -z "$seed" ]; then
    for ip in $(getent ahostsv4 %[2]s | awk '{print $1}' | sort -u | shuf); do
      if timeout 2 redis-cli -t 0.3 -h "$ip" cluster info 2>/dev/null | grep -q '^cluster_state:ok'; then
        seed=$ip
        break
      fi
    done
  fi
  r=$(timeout 5 redis-cli -c -h "${seed:-%[2]s}" SET %[3]s:$i $i 2>&1)
  t=$(date +%%s%%3N)
  if [ "$r" = "OK" ]; then l="ACK $i $t"; else l="ERR $i $t ${seed:-none} $(echo $r)"; seed=""; fi
  echo "$l"
  echo "$l" >> %[5]s
  i=$((i+1))
  sleep 0.05
done
echo %[4]s
echo %[4]s >> %[5]s
exec sleep 3600
`

// WriterPod is a client pod that writes keys to a cluster continuously, to check that a cluster
// operation does not lose acknowledged writes.
type WriterPod struct {
	Namespace string
	Name      string
	Prefix    string

	// read returns the content of the log file of the pod from the given byte offset; it is the pod itself except in
	// the tests.
	read func(ctx context.Context, offset int) (string, error)

	mu sync.Mutex
	// log holds what has been read of the log file so far, which only grows: each read fetches what was appended.
	log []byte
}

// WriterEvent is one SET of a WriterPod: the index of its key, when it returned and whether it replied OK.
type WriterEvent struct {
	Index int
	Time  time.Time
	OK    bool
}

// WriterResult summarizes the log of a WriterPod.
type WriterResult struct {
	Acked              []int         // indexes of the keys whose SET replied OK
	Errors             int           // SETs that did not reply OK
	LongestErrorStreak int           // longest run of consecutive failed SETs
	SampleErrors       []string      // first error lines
	Events             []WriterEvent // every SET with a timestamp, in log order
}

// WriterWindow summarizes what a writer saw in a window of time.
type WriterWindow struct {
	Acked  int           // SETs that replied OK
	Failed int           // SETs that did not
	Streak int           // longest run of consecutive failed SETs
	Gap    time.Duration // longest time without an acknowledged SET
}

// AckTimes returns, for each acknowledged key index, when its SET returned. A SET logged without a
// time is left out.
func (r WriterResult) AckTimes() map[int]time.Time {
	times := make(map[int]time.Time, len(r.Acked))
	for _, e := range r.Events {
		if e.OK && !e.Time.IsZero() {
			times[e.Index] = e.Time
		}
	}
	return times
}

// Window summarizes the SETs that returned in [from, to]: how many were acknowledged and how many
// failed, the longest run of consecutive failures, and the longest time without an acknowledged SET
// (the gap before the first and after the last acknowledgement of the window counts too, so an
// outage that spans the whole window shows up).
func (r WriterResult) Window(from, to time.Time) WriterWindow {
	var w WriterWindow
	last := from
	streak := 0
	for _, e := range r.Events {
		if e.Time.Before(from) || e.Time.After(to) {
			continue
		}
		if !e.OK {
			w.Failed++
			streak++
			w.Streak = max(w.Streak, streak)
			continue
		}
		streak = 0
		w.Acked++
		w.Gap = max(w.Gap, e.Time.Sub(last))
		last = e.Time
	}
	w.Gap = max(w.Gap, to.Sub(last))
	return w
}

// StartWriterPod creates a pod running the Redis image that writes prefix:0, prefix:1, ... to the
// cluster, bootstrapping from its headless Service (named after the cluster), and waits until it is
// running.
func StartWriterPod(
	ctx context.Context, c client.Client, namespace, name, clusterName, prefix string,
) (*WriterPod, error) {
	script := fmt.Sprintf(writerScript, writerStopFile, clusterName, prefix, writerDoneLine, writerLogFile)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			TerminationGracePeriodSeconds: new(int64(1)),
			Containers: []corev1.Container{{
				Name:    "writer",
				Image:   GetRedisImage(),
				Command: []string{"/bin/sh", "-c", script},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("50m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				VolumeMounts: []corev1.VolumeMount{{Name: "writer", MountPath: writerDir}},
			}},
			Volumes: []corev1.Volume{{
				Name: "writer", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			}},
		},
	}
	if err := c.Create(ctx, pod); err != nil {
		return nil, fmt.Errorf("creating writer pod %s/%s: %w", namespace, name, err)
	}
	err := wait.PollUntilContextTimeout(ctx, DefaultPollInterval, CreationTimeout, true,
		func(ctx context.Context) (bool, error) {
			if err := c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
				return false, nil
			}
			return pod.Status.Phase == corev1.PodRunning, nil
		})
	if err != nil {
		return nil, fmt.Errorf("writer pod %s/%s not running (phase %q): %w", namespace, name, pod.Status.Phase, err)
	}
	return &WriterPod{Namespace: namespace, Name: name, Prefix: prefix}, nil
}

// readFile returns the log file of the pod from offset (in bytes), or nothing while the file does not exist yet.
func (w *WriterPod) readFile(ctx context.Context, offset int) (string, error) {
	command := fmt.Sprintf("[ ! -f %[1]s ] || tail -c +%[2]d %[1]s", writerLogFile, offset+1)
	stdout, stderr, err := ExecInPodContext(ctx, w.Namespace, w.Name, "", command)
	if err != nil {
		return "", fmt.Errorf("reading the log of writer %s: %w (stderr: %s)", w.Name, err, stderr)
	}
	return stdout, nil
}

// history reads what the writer appended to its log file since the previous read and returns the complete lines of
// the whole file. A line that is still being written is left for the next read.
func (w *WriterPod) history(ctx context.Context) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	read := w.read
	if read == nil {
		read = w.readFile
	}
	appended, err := read(ctx, len(w.log))
	if err != nil {
		return "", err
	}
	w.log = append(w.log, appended...)
	end := bytes.LastIndexByte(w.log, '\n')
	return string(w.log[:end+1]), nil
}

// parseHistory parses the history of a writer and fails with ErrWriterHistoryIncomplete when it does not start at its
// first write.
func parseHistory(logs string) (WriterResult, error) {
	res := ParseWriterLog(logs)
	if len(res.Events) > 0 && res.Events[0].Index != 0 {
		return res, fmt.Errorf("%w: it starts at write %d", ErrWriterHistoryIncomplete, res.Events[0].Index)
	}
	return res, nil
}

// Result parses the history of the writer so far.
func (w *WriterPod) Result(ctx context.Context) (WriterResult, error) {
	logs, err := w.history(ctx)
	if err != nil {
		return WriterResult{}, err
	}
	return parseHistory(logs)
}

// Stop makes the writer finish its current SET and stop, and returns its result.
func (w *WriterPod) Stop(ctx context.Context) (WriterResult, error) {
	if _, _, err := ExecInPod(w.Namespace, w.Name, "touch "+writerStopFile); err != nil {
		return WriterResult{}, fmt.Errorf("stopping writer %s: %w", w.Name, err)
	}
	var logs string
	err := wait.PollUntilContextTimeout(ctx, time.Second, writerStopLimit, true,
		func(ctx context.Context) (bool, error) {
			var err error
			if logs, err = w.history(ctx); err != nil {
				return false, nil
			}
			return slices.Contains(strings.Split(logs, "\n"), writerDoneLine), nil
		})
	if err != nil {
		return WriterResult{}, fmt.Errorf("writer %s did not stop: %w", w.Name, err)
	}
	return parseHistory(logs)
}

// Delete deletes the writer pod.
func (w *WriterPod) Delete(ctx context.Context, c client.Client) error {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: w.Name, Namespace: w.Namespace}}
	return client.IgnoreNotFound(c.Delete(ctx, pod, client.GracePeriodSeconds(0)))
}

// RoundTrip writes a key and reads it back from the writer pod, the way a cluster client would: it
// tries the addresses of the cluster's Service until one that is part of the cluster serves both
// commands. It fails when none does, so it proves a client can use the cluster right now.
func (w *WriterPod) RoundTrip(ctx context.Context, clusterName, key string) error {
	script := fmt.Sprintf(`for ip in $(getent ahostsv4 %[1]s | awk '{print $1}' | sort -u | shuf); do
  set_reply=$(timeout 5 redis-cli -c -h "$ip" SET %[2]s ok 2>&1)
  get_reply=$(timeout 5 redis-cli -c -h "$ip" GET %[2]s 2>&1)
  if [ "$set_reply" = OK ] && [ "$get_reply" = ok ]; then
    echo ROUNDTRIP-OK
    exit 0
  fi
done
echo ROUNDTRIP-FAILED`, clusterName, key)
	stdout, stderr, err := ExecInPodContext(ctx, w.Namespace, w.Name, "", script)
	if err != nil {
		return fmt.Errorf("round trip of %s in %s: %w (stderr: %s)", key, w.Name, err, stderr)
	}
	if !strings.Contains(stdout, "ROUNDTRIP-OK") {
		return fmt.Errorf("no address of Service %s served SET and GET of %s: %s", clusterName, key, stdout)
	}
	return nil
}

// ParseWriterLog parses the "ACK i <ms>" and "ERR i <ms> ..." lines of a writer log.
func ParseWriterLog(logs string) WriterResult {
	var res WriterResult
	streak := 0
	for line := range strings.SplitSeq(logs, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		i, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		var at time.Time
		if len(fields) > 2 {
			if ms, perr := strconv.ParseInt(fields[2], 10, 64); perr == nil {
				at = time.UnixMilli(ms)
			}
		}
		switch fields[0] {
		case "ACK":
			res.Events = append(res.Events, WriterEvent{Index: i, Time: at, OK: true})
		case "ERR":
			res.Events = append(res.Events, WriterEvent{Index: i, Time: at})
		}
		switch fields[0] {
		case "ACK":
			res.Acked = append(res.Acked, i)
			streak = 0
		case "ERR":
			res.Errors++
			streak++
			res.LongestErrorStreak = max(res.LongestErrorStreak, streak)
			if len(res.SampleErrors) < writerSampleErrors {
				res.SampleErrors = append(res.SampleErrors, line)
			}
		}
	}
	return res
}
