// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RobinPodLabels returns the labels of the pods of a cluster's Robin Deployment
// (<cluster>-robin, created by the operator).
func RobinPodLabels(clusterName string) map[string]string {
	return map[string]string{
		"redkey.inditex.dev/cluster":   clusterName,
		"redkey.inditex.dev/component": "robin",
	}
}

// UpgradeStateConfigMapName returns the name of the ConfigMap in which Robin persists the step of a
// Rolling N+1 upgrade in progress.
func UpgradeStateConfigMapName(clusterName string) string {
	return clusterName + "-upgrade-state"
}

// UpgradeRecord is the step of a Rolling N+1 upgrade that Robin persists in the "state" key of the
// UpgradeStateConfigMapName ConfigMap.
type UpgradeRecord struct {
	Config      string `json:"config"`
	ConfigUID   string `json:"configUID"`
	Phase       string `json:"phase"`
	Final       bool   `json:"final"`
	Step        int    `json:"step"`
	Source      []int  `json:"source"`
	Destination []int  `json:"destination"`
}

func (r UpgradeRecord) String() string {
	return fmt.Sprintf("config=%s phase=%s final=%t step=%d source=%v destination=%v",
		r.Config, r.Phase, r.Final, r.Step, r.Source, r.Destination)
}

// GetUpgradeRecord returns the upgrade step persisted by Robin, or nil when there is none.
func GetUpgradeRecord(ctx context.Context, c client.Client, namespace, clusterName string) (*UpgradeRecord, error) {
	cm := &corev1.ConfigMap{}
	err := c.Get(ctx, types.NamespacedName{Name: UpgradeStateConfigMapName(clusterName), Namespace: namespace}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("getting upgrade state ConfigMap: %w", err)
	}
	rec := &UpgradeRecord{}
	if err := json.Unmarshal([]byte(cm.Data["state"]), rec); err != nil {
		return nil, fmt.Errorf("decoding upgrade state %q: %w", cm.Data["state"], err)
	}
	return rec, nil
}

// RestartRobin deletes the cluster's Robin pods (with their grace period, as a node drain would) and
// waits until the Deployment runs a new, Ready Robin pod. It returns the name of the new pod.
func RestartRobin(ctx context.Context, c client.Client, namespace, clusterName string, timeout time.Duration) (
	string, error,
) {
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace),
		client.MatchingLabels(RobinPodLabels(clusterName))); err != nil {
		return "", fmt.Errorf("listing Robin pods: %w", err)
	}
	if len(pods.Items) == 0 {
		return "", fmt.Errorf("no Robin pod for cluster %s/%s", namespace, clusterName)
	}
	old := map[types.UID]bool{}
	for i := range pods.Items {
		old[pods.Items[i].UID] = true
		if err := client.IgnoreNotFound(c.Delete(ctx, &pods.Items[i])); err != nil {
			return "", fmt.Errorf("deleting Robin pod %s: %w", pods.Items[i].Name, err)
		}
	}

	var newPod string
	err := wait.PollUntilContextTimeout(ctx, time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		current := &corev1.PodList{}
		if err := c.List(ctx, current, client.InNamespace(namespace),
			client.MatchingLabels(RobinPodLabels(clusterName))); err != nil {
			return false, nil
		}
		for _, pod := range current.Items {
			if !old[pod.UID] && pod.DeletionTimestamp == nil && IsPodReady(&pod) {
				newPod = pod.Name
				return true, nil
			}
		}
		return false, nil
	})
	if err != nil {
		return "", fmt.Errorf("no new Ready Robin pod for cluster %s/%s: %w", namespace, clusterName, err)
	}
	return newPod, nil
}

// IsPodReady returns true if the pod is running and its Ready condition is true.
func IsPodReady(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// UpgradeStep is a status of the active RedkeyConfig observed by an UpgradeRecorder.
type UpgradeStep struct {
	Time      time.Time
	Sequence  int
	Status    string
	Substatus string
	Partition int
}

func (s UpgradeStep) String() string {
	return fmt.Sprintf("%s seq=%d %s/%s partition=%d", s.Time.Format("15:04:05"), s.Sequence, s.Status,
		s.Substatus, s.Partition)
}

// UpgradeRecorder polls the active (highest-sequence) RedkeyConfig of a cluster in the background
// and records every change of its status, substatus or upgrading partition.
type UpgradeRecorder struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu    sync.Mutex
	steps []UpgradeStep
}

// StartUpgradeRecorder starts recording until Stop is called.
func StartUpgradeRecorder(c client.Client, namespace, clusterName string, interval time.Duration) *UpgradeRecorder {
	ctx, cancel := context.WithCancel(context.Background())
	r := &UpgradeRecorder{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		for {
			r.poll(ctx, c, namespace, clusterName)
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval):
			}
		}
	}()
	return r
}

func (r *UpgradeRecorder) poll(ctx context.Context, c client.Client, namespace, clusterName string) {
	configs, err := ListConfigs(ctx, c, clusterName, namespace)
	if err != nil || len(configs) == 0 {
		return
	}
	active := configs[len(configs)-1]
	step := UpgradeStep{
		Time:      time.Now(),
		Sequence:  active.Spec.Sequence,
		Status:    active.Status.Status,
		Substatus: active.Status.Substatus.Status,
		Partition: active.Status.Substatus.UpgradingPartition,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if n := len(r.steps); n > 0 {
		last := r.steps[n-1]
		if last.Sequence == step.Sequence && last.Status == step.Status && last.Substatus == step.Substatus &&
			last.Partition == step.Partition {
			return
		}
	}
	r.steps = append(r.steps, step)
}

// Stop stops the recorder and returns the recorded steps.
func (r *UpgradeRecorder) Stop() []UpgradeStep {
	r.cancel()
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.steps
}
