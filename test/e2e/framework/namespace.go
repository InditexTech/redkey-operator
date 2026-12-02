// SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
//
// SPDX-License-Identifier: Apache-2.0

package framework

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	redkeyv1beta1 "github.com/inditextech/redkey-operator/api/v1beta1"
)

const (
	namespacePollInterval = 2 * time.Second
	namespaceWaitTimeout  = 120 * time.Second
)

// CreateNamespace creates a namespace with a generated name and waits for it to be active.
func CreateNamespace(ctx context.Context, c client.Client, prefix string) (*corev1.Namespace, error) {
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: prefix + "-",
			Labels: map[string]string{
				"pod-security.kubernetes.io/enforce": "privileged",
				"pod-security.kubernetes.io/audit":   "privileged",
				"pod-security.kubernetes.io/warn":    "privileged",
			},
		},
	}
	if err := c.Create(ctx, ns); err != nil {
		return nil, fmt.Errorf("creating namespace: %w", err)
	}

	err := wait.PollUntilContextTimeout(ctx, namespacePollInterval, namespaceWaitTimeout, true,
		func(ctx context.Context) (bool, error) {
			var tmp corev1.Namespace
			if err := c.Get(ctx, client.ObjectKey{Name: ns.Name}, &tmp); err != nil {
				return false, nil
			}
			return tmp.Status.Phase == corev1.NamespaceActive, nil
		})
	if err != nil {
		return nil, fmt.Errorf("namespace %s not ready: %w", ns.Name, err)
	}
	return ns, nil
}

// DeleteNamespace finalizes Redkeys normally before deleting their namespace.
func DeleteNamespace(ctx context.Context, c client.Client, ns *corev1.Namespace) error {
	if ns == nil {
		return nil
	}

	var clusterList redkeyv1beta1.RedkeyList
	if err := c.List(ctx, &clusterList, client.InNamespace(ns.Name)); err != nil {
		return fmt.Errorf("listing Redkeys for namespace cleanup: %w", err)
	}
	for _, cluster := range clusterList.Items {
		if err := DeleteRedkey(ctx, c, cluster.Name, ns.Name); err != nil {
			return err
		}
	}

	// Delete namespace
	if err := client.IgnoreNotFound(c.Delete(ctx, ns)); err != nil {
		return fmt.Errorf("deleting namespace %s: %w", ns.Name, err)
	}

	// Wait for namespace to disappear
	err := wait.PollUntilContextTimeout(ctx, namespacePollInterval, namespaceWaitTimeout, true,
		func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, types.NamespacedName{Name: ns.Name}, &corev1.Namespace{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})
	if err != nil {
		return fmt.Errorf("namespace %s still exists after timeout: %w", ns.Name, err)
	}
	return nil
}

// DeleteRedkey deletes a Redkey and waits for its real finalization, without bypassing cleanup.
func DeleteRedkey(ctx context.Context, c client.Client, name, namespace string) error {
	cluster := &redkeyv1beta1.Redkey{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
	if err := client.IgnoreNotFound(c.Delete(ctx, cluster)); err != nil {
		return fmt.Errorf("deleting Redkey %s/%s: %w", namespace, name, err)
	}

	// Wait for the cluster CR to disappear so its pods are released before the next Context starts.
	err := wait.PollUntilContextTimeout(ctx, namespacePollInterval, namespaceWaitTimeout, true,
		func(ctx context.Context) (bool, error) {
			err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &redkeyv1beta1.Redkey{})
			return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
		})
	if err != nil {
		return fmt.Errorf("redkey %s/%s still exists after timeout: %w", namespace, name, err)
	}
	return nil
}
