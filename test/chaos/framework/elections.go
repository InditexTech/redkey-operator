// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Failovers are the failovers that the Redis nodes logged in a window (#208): how many elections a replica won (an
// automatic failover of a lost primary, or the coordinated failover of an upgrade step), how many expired, and how
// many replicas took over with CLUSTER FAILOVER TAKEOVER (Robin's promotion of the replica of a dead primary,
// redkey-robin#164).
//
// An election that expires is a failover that takes longer than the limits of the window expect: a replica that lost
// it (a vote denied because, to that primary, its master is still up) retries only after twice the node timeout, and
// the slots of the shard stay unavailable meanwhile. In run 50177348049 a partition during a scale-up of the soak
// failed 123 writes with an allowance of 104 for that reason.
type Failovers struct {
	Won       int
	Expired   int
	Takeovers int
}

// Any reports whether the window had a failover or an election that expired.
func (f Failovers) Any() bool { return f.Won+f.Expired+f.Takeovers > 0 }

func (f Failovers) String() string {
	return fmt.Sprintf("%d elections won, %d expired, %d takeovers", f.Won, f.Expired, f.Takeovers)
}

// The lines of a Redis log about a failover.
const (
	electionWonLine     = "Failover election won"
	electionExpiredLine = "Failover attempt expired"
	takeoverLine        = "Taking over the master"
)

// ParseFailovers counts the failovers of a Redis log.
func ParseFailovers(log string) Failovers {
	var f Failovers
	for line := range strings.SplitSeq(log, "\n") {
		switch {
		case strings.Contains(line, electionWonLine):
			f.Won++
		case strings.Contains(line, electionExpiredLine):
			f.Expired++
		case strings.Contains(line, takeoverLine):
			f.Takeovers++
		}
	}
	return f
}

// FailoversSince counts the failovers that the Redis pods of the cluster logged since the given time. A pod that was
// deleted took its log with it; the replica that won an election is usually still there.
func FailoversSince(
	ctx context.Context, clientset kubernetes.Interface, namespace, clusterName string, since time.Time,
) Failovers {
	var f Failovers
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx,
		metav1.ListOptions{LabelSelector: RedisPodsSelector(clusterName)})
	if err != nil {
		return f
	}
	sinceTime := metav1.NewTime(since)
	for i := range pods.Items {
		raw, err := clientset.CoreV1().Pods(namespace).GetLogs(pods.Items[i].Name,
			&corev1.PodLogOptions{Container: RedisContainer, SinceTime: &sinceTime}).DoRaw(ctx)
		if err != nil {
			continue
		}
		p := ParseFailovers(string(raw))
		f.Won, f.Expired, f.Takeovers = f.Won+p.Won, f.Expired+p.Expired, f.Takeovers+p.Takeovers
	}
	return f
}
