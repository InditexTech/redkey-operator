// SPDX-FileCopyrightText: 2027 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

func TestWaitForActiveConfigAppliedWaitsForTheCurrentGeneration(t *testing.T) {
	interval := DefaultPollInterval
	DefaultPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { DefaultPollInterval = interval })

	config := func(name string, sequence int, generation, phase string) *redkeyv1beta1.RedkeyConfig {
		c := &redkeyv1beta1.RedkeyConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "ns", Labels: map[string]string{"redkey.inditex.dev/cluster": "rk"},
			},
			Spec:   redkeyv1beta1.RedkeyConfigSpec{Sequence: sequence},
			Status: redkeyv1beta1.RedkeyConfigStatus{ConfigPhase: phase},
		}
		if generation != "" {
			c.Annotations = map[string]string{clusterGenerationAnnotation: generation}
		}
		return c
	}
	applied := redkeyv1beta1.ConfigPhaseApplied
	for _, tc := range []struct {
		name     string
		observed int64
		configs  []client.Object
		want     string
	}{
		{name: "only the previous config", observed: 1, configs: []client.Object{config("rk-1", 1, "1", applied)}},
		{name: "the new config has no status yet", observed: 1,
			configs: []client.Object{config("rk-1", 1, "1", applied), config("rk-2", 2, "2", "")}},
		{name: "the new config is applied", observed: 2,
			configs: []client.Object{config("rk-1", 1, "1", applied), config("rk-2", 2, "2", applied)}, want: "rk-2"},
		{name: "a config without the annotation, not observed", observed: 1,
			configs: []client.Object{config("rk-1", 1, "", applied)}},
		{name: "a config without the annotation, observed", observed: 2,
			configs: []client.Object{config("rk-1", 1, "", applied)}, want: "rk-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := redkeyv1beta1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			cluster := &redkeyv1beta1.Redkey{
				ObjectMeta: metav1.ObjectMeta{Name: "rk", Namespace: "ns", Generation: 2},
				Status:     redkeyv1beta1.RedkeyStatus{ObservedGeneration: tc.observed},
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(tc.configs, cluster)...).Build()

			got, err := WaitForActiveConfigApplied(context.Background(), c, "rk", "ns", 100*time.Millisecond)

			if tc.want == "" {
				if err == nil {
					t.Fatalf("returned %s, which is not the applied config of the current generation", got.Name)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Name != tc.want {
				t.Errorf("got %s, want %s", got.Name, tc.want)
			}
		})
	}
}
