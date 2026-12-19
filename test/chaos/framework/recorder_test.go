// SPDX-FileCopyrightText: 2026 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestContainerTargetsNameEveryRunOfAContainer(t *testing.T) {
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	pods := []corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "redis-cluster-0", UID: types.UID("0123456789abcdef")},
			Status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{},
				}}},
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "redis", RestartCount: 2, State: running},
					{Name: "robin", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{}}},
				},
			},
		},
		{ObjectMeta: metav1.ObjectMeta{Name: "pending", UID: "u2"}},
	}

	targets := containerTargets(pods)
	files := make([]string, 0, len(targets))
	for _, t := range targets {
		files = append(files, t.file())
	}
	want := []string{"redis-cluster-0_01234567_init_r0.log", "redis-cluster-0_01234567_redis_r2.log"}
	if strings.Join(files, ",") != strings.Join(want, ",") {
		t.Fatalf("files = %v, want %v", files, want)
	}
}

func TestNewEventLinesWritesNewAndChangedEventsOnce(t *testing.T) {
	r := &NamespaceRecorder{events: map[string]string{}}
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	event := func(uid, version, reason string, ts time.Time, count int32) corev1.Event {
		return corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{UID: types.UID(uid), ResourceVersion: version},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "redis-cluster-1"},
			Type:           corev1.EventTypeWarning, Reason: reason, Message: " probe failed ",
			LastTimestamp: metav1.NewTime(ts), Count: count,
		}
	}

	first := r.newEventLines([]corev1.Event{
		event("b", "1", "Killing", at.Add(time.Minute), 1),
		event("a", "1", "Unhealthy", at, 0),
	})
	want := []string{
		"2026-12-18T10:00:00Z Warning Unhealthy pod/redis-cluster-1 count=1 probe failed",
		"2026-12-18T10:01:00Z Warning Killing pod/redis-cluster-1 count=1 probe failed",
	}
	if strings.Join(first, "\n") != strings.Join(want, "\n") {
		t.Fatalf("first read:\n%s\nwant:\n%s", strings.Join(first, "\n"), strings.Join(want, "\n"))
	}

	second := r.newEventLines([]corev1.Event{
		event("a", "2", "Unhealthy", at.Add(2*time.Minute), 3),
		event("b", "1", "Killing", at.Add(time.Minute), 1),
	})
	if len(second) != 1 || !strings.Contains(second[0], "Unhealthy pod/redis-cluster-1 count=3") {
		t.Fatalf("second read = %v, want only the repeated Unhealthy event", second)
	}
}

func TestCopyBoundedCutsTheLog(t *testing.T) {
	var out bytes.Buffer
	if _, err := copyBounded(&out, strings.NewReader("0123456789"), 4); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "0123\n[chaos recorder: the log was cut at 4 bytes]") {
		t.Fatalf("out = %q", out.String())
	}

	out.Reset()
	if _, err := copyBounded(&out, strings.NewReader("0123"), 10); err != nil {
		t.Fatal(err)
	}
	if out.String() != "0123" {
		t.Fatalf("out = %q, want the whole log", out.String())
	}
}

func TestNamespaceRecorderRecordsIntoATemporaryDirWithoutArtifactsDir(t *testing.T) {
	t.Setenv(EnvArtifactsDir, "")
	r := StartNamespaceRecorder(context.Background(), fake.NewClientset(), "ns")
	if r == nil {
		t.Fatal("no recorder without CHAOS_ARTIFACTS_DIR: the end-of-spec invariants read its logs")
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(r.Dir())) })
	if filepath.Base(r.Dir()) != "ns" || !strings.HasPrefix(r.Dir(), os.TempDir()) {
		t.Fatalf("dir = %q, want <temporary dir>/ns", r.Dir())
	}
	r.Discard()
	if _, err := os.Stat(r.Dir()); !os.IsNotExist(err) {
		t.Fatalf("the recording of a spec that passed was kept: %v", err)
	}
}

func TestNamespaceRecorderRecordsLogsAndEvents(t *testing.T) {
	base := t.TempDir()
	t.Setenv(EnvArtifactsDir, base)
	clientset := fake.NewClientset(
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "robin", UID: "uid-robin"},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: "robin", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}},
		},
		&corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Namespace: "ns", Name: "e1", UID: "e1"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "robin"},
			Type:           corev1.EventTypeNormal, Reason: "Started", Message: "started",
		},
	)

	r := StartNamespaceRecorder(context.Background(), clientset, "ns")
	if r == nil {
		t.Fatal("recorder did not start")
	}
	logFile := filepath.Join(base, "ns", "logs", "robin_uid-robi_robin_r0.log")
	deadline := time.Now().Add(5 * time.Second)
	for {
		// The fake clientset answers every log request with "fake logs".
		if raw, err := os.ReadFile(logFile); err == nil && strings.Contains(string(raw), "fake logs") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log recorded in %s", logFile)
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.Stop()
	events, err := os.ReadFile(filepath.Join(base, "ns", "events.log"))
	if err != nil || !strings.Contains(string(events), "Normal Started pod/robin count=1 started") {
		t.Fatalf("events.log = %q, %v", events, err)
	}

	r.Discard()
	if _, err := os.Stat(filepath.Join(base, "ns")); !os.IsNotExist(err) {
		t.Fatalf("the recording of a passing spec was kept: %v", err)
	}
}
