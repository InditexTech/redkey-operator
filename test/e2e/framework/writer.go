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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	writerDir       = "/writer"
	writerStopFile  = writerDir + "/stop"
	writerDoneLine  = "DONE"
	writerStopLimit = time.Minute
	// writerSampleErrors is how many error lines WriterResult keeps for the logs.
	writerSampleErrors = 10
)

// writerScript writes prefix:i = i with a cluster-aware redis-cli, one key per invocation, printing
// "ACK i" when the SET replied OK and "ERR i <seed> <reply>" otherwise, until the stop file exists.
// It then prints DONE and stays alive so its logs can be read. Like a cluster client, it bootstraps
// from a seed of the cluster's Service that reports cluster_state:ok, and picks another one after
// an error: the headless Service also publishes pods that have not joined the cluster yet, which
// answer every key with CLUSTERDOWN, and redis-cli would otherwise stick to the pod whose IP is
// closest to its own.
const writerScript = `set -f
i=0
seed=""
while [ ! -f %[1]s ]; do
  if [ -z "$seed" ]; then
    for ip in $(getent ahostsv4 %[2]s | awk '{print $1}' | sort -u | shuf); do
      if timeout 2 redis-cli -h "$ip" cluster info 2>/dev/null | grep -q '^cluster_state:ok'; then
        seed=$ip
        break
      fi
    done
  fi
  r=$(timeout 5 redis-cli -c -h "${seed:-%[2]s}" SET %[3]s:$i $i 2>&1)
  if [ "$r" = "OK" ]; then echo "ACK $i"; else echo "ERR $i ${seed:-none}" $r; seed=""; fi
  i=$((i+1))
  sleep 0.05
done
echo %[4]s
exec sleep 3600
`

// WriterPod is a client pod that writes keys to a cluster continuously, to check that a cluster
// operation does not lose acknowledged writes.
type WriterPod struct {
	Namespace string
	Name      string
	Prefix    string
}

// WriterResult summarizes the log of a WriterPod.
type WriterResult struct {
	Acked              []int    // indexes of the keys whose SET replied OK
	Errors             int      // SETs that did not reply OK
	LongestErrorStreak int      // longest run of consecutive failed SETs
	SampleErrors       []string // first error lines
}

// StartWriterPod creates a pod running the Redis image that writes prefix:0, prefix:1, ... to the
// cluster, bootstrapping from its headless Service (named after the cluster), and waits until it is
// running.
func StartWriterPod(
	ctx context.Context, c client.Client, namespace, name, clusterName, prefix string,
) (*WriterPod, error) {
	script := fmt.Sprintf(writerScript, writerStopFile, clusterName, prefix, writerDoneLine)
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

// Result parses the current log of the writer.
func (w *WriterPod) Result(ctx context.Context) (WriterResult, error) {
	logs, err := GetPodLogs(ctx, w.Namespace, w.Name, "")
	if err != nil {
		return WriterResult{}, err
	}
	return ParseWriterLog(logs), nil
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
			if logs, err = GetPodLogs(ctx, w.Namespace, w.Name, ""); err != nil {
				return false, nil
			}
			return slices.Contains(strings.Split(logs, "\n"), writerDoneLine), nil
		})
	if err != nil {
		return WriterResult{}, fmt.Errorf("writer %s did not stop: %w", w.Name, err)
	}
	return ParseWriterLog(logs), nil
}

// Delete deletes the writer pod.
func (w *WriterPod) Delete(ctx context.Context, c client.Client) error {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: w.Name, Namespace: w.Namespace}}
	return client.IgnoreNotFound(c.Delete(ctx, pod, client.GracePeriodSeconds(0)))
}

// ParseWriterLog parses the "ACK i" and "ERR i ..." lines of a writer log.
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
