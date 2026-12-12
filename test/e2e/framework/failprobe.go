// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive,staticcheck
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// failProbeExecTimeout bounds each CLUSTER NODES exec of the fail probe.
const failProbeExecTimeout = 5 * time.Second

// FailEvent is a slot-owning node that another node sees flagged fail or fail?, or whose pod is
// terminating or gone.
type FailEvent struct {
	Time     time.Time
	Observer string // pod whose CLUSTER NODES reported the node
	NodePod  string // pod of the node, when it was seen as "myself" by an earlier poll
	Reason   string
	Node     ClusterNode
}

func (e FailEvent) String() string {
	return fmt.Sprintf("%s: %s sees %s (%s %s:%d) %s, flags=%s slots=%s", e.Time.Format(time.RFC3339),
		e.Observer, e.NodePod, e.Node.ID, e.Node.IP, e.Node.Port, e.Reason, e.Node.Flags,
		strings.Join(e.Node.OwnedSlots(), ","))
}

// FailProbe polls CLUSTER NODES on every live Redis pod of a cluster in the background and records
// every node that owns slots while it is flagged fail or fail?, or while its pod is terminating or
// no pod has its address. Clients lose a shard while its owner is down, so a planned operation must
// move the slots or fail over the shard before deleting a pod. Checking the pods also catches a
// slot owner deleted and replaced by a forced takeover before any node flags it.
type FailProbe struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	events   []FailEvent
	rounds   int
	podByID  map[string]string
	lastErr  error
	failures int
}

// StartFailProbe starts polling the cluster every interval until Stop is called.
func StartFailProbe(c client.Client, namespace, clusterName string, interval time.Duration) *FailProbe {
	ctx, cancel := context.WithCancel(context.Background())
	p := &FailProbe{cancel: cancel, done: make(chan struct{}), podByID: map[string]string{}}
	go func() {
		defer close(p.done)
		for {
			p.poll(ctx, c, namespace, clusterName)
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
	return p
}

func (p *FailProbe) poll(ctx context.Context, c client.Client, namespace, clusterName string) {
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabels(RedisPodLabels(clusterName))); err != nil {
		p.recordError(err)
		return
	}
	podIPs := map[string]bool{}
	terminating := map[string]bool{}
	for _, pod := range pods.Items {
		if pod.Status.PodIP == "" {
			continue
		}
		podIPs[pod.Status.PodIP] = true
		if pod.DeletionTimestamp != nil {
			terminating[pod.Status.PodIP] = true
		}
	}
	var wg sync.WaitGroup
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			continue
		}
		wg.Go(func() {
			execCtx, cancel := context.WithTimeout(ctx, failProbeExecTimeout)
			defer cancel()
			stdout, _, err := ExecInPodContext(execCtx, namespace, pod.Name, "", RedisCliClusterNodes)
			if err != nil {
				p.recordError(err)
				return
			}
			p.record(pod.Name, ParseClusterNodes(stdout), podIPs, terminating)
		})
	}
	wg.Wait()
	p.mu.Lock()
	p.rounds++
	p.mu.Unlock()
}

func (p *FailProbe) record(observer string, nodes []ClusterNode, podIPs, terminating map[string]bool) {
	now := time.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range nodes {
		if strings.Contains(n.Flags, "myself") {
			p.podByID[n.ID] = observer
		}
	}
	for _, n := range nodes {
		if len(n.OwnedSlots()) == 0 || strings.Contains(n.Flags, "myself") {
			continue
		}
		var reason string
		switch {
		case n.IsFailing():
			reason = "flagged failing"
		case terminating[n.IP]:
			reason = "its pod is terminating"
		case !podIPs[n.IP]:
			reason = "no pod has its address"
		default:
			continue
		}
		p.events = append(p.events, FailEvent{
			Time: now, Observer: observer, NodePod: p.podByID[n.ID], Reason: reason, Node: n,
		})
	}
}

func (p *FailProbe) recordError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures++
	p.lastErr = err
}

// Stop stops the probe and returns the recorded events. It logs how many polling rounds ran and how
// many execs failed (pods being deleted make some of them fail).
func (p *FailProbe) Stop() []FailEvent {
	p.cancel()
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	_, _ = fmt.Fprintf(GinkgoWriter, "Fail probe: %d rounds, %d failed reads (last: %v), %d fail events\n",
		p.rounds, p.failures, p.lastErr, len(p.events))
	return p.events
}

// SummarizeFailEvents counts the events by node and reason, with the first and last time seen.
func SummarizeFailEvents(events []FailEvent) string {
	type key struct{ node, reason string }
	type span struct {
		count       int
		first, last time.Time
	}
	spans := map[key]*span{}
	var order []key
	for _, e := range events {
		k := key{fmt.Sprintf("%s (%s:%d, slots %s)", e.NodePod, e.Node.IP, e.Node.Port,
			strings.Join(e.Node.OwnedSlots(), ",")), e.Reason}
		if spans[k] == nil {
			spans[k] = &span{first: e.Time}
			order = append(order, k)
		}
		spans[k].count++
		spans[k].last = e.Time
	}
	lines := make([]string, 0, len(order))
	for _, k := range order {
		sp := spans[k]
		lines = append(lines, fmt.Sprintf("%s %s: %d observations from %s to %s", k.node, k.reason, sp.count,
			sp.first.Format("15:04:05"), sp.last.Format("15:04:05")))
	}
	return strings.Join(lines, "; ")
}

// Rounds returns the number of completed polling rounds.
func (p *FailProbe) Rounds() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rounds
}
