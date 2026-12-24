/*
Copyright 2026 The llm-d Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package epp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/llm-d/llm-d-router/pkg/common"
	"github.com/llm-d/llm-d-router/pkg/epp/controller"
)

// The manager cache holds trimmed Pods; the stored object is untouched.
func TestPodCacheTrimEnvtest(t *testing.T) {
	env := &envtest.Environment{}
	cfg, err := env.Start()
	require.NoError(t, err, "failed to start envtest environment")
	t.Cleanup(func() { _ = env.Stop() })

	namespace := "pod-trim-" + uuid.NewString()[:8]
	gknn := common.GKNN{NamespacedName: types.NamespacedName{Name: "pool", Namespace: namespace}}
	mgr, err := controller.NewDefaultManager(
		controller.NewControllerConfig(false), gknn, cfg,
		metricsserver.Options{BindAddress: "0"}, false)
	require.NoError(t, err, "failed to create manager")

	ctx, cancel := context.WithCancel(t.Context())
	mgrErr := make(chan error, 1)
	go func() { mgrErr <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-mgrErr; err != nil && !strings.Contains(err.Error(), "context canceled") {
			t.Errorf("manager stopped unexpectedly: %v", err)
		}
	})

	direct, err := client.New(cfg, client.Options{Scheme: mgr.GetScheme()})
	require.NoError(t, err, "failed to create direct client")
	require.NoError(t, direct.Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace}}))

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "engine-0", Namespace: namespace,
			Labels: map[string]string{"app": "engine"},
			Annotations: map[string]string{
				"keep.example.com/note":                            "kept",
				"kubectl.kubernetes.io/last-applied-configuration": `{"spec":{"containers":[{"env":[{"name":"SECRET","value":"x"}]}]}}`,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: "node-1",
			Containers: []corev1.Container{{
				Name: "engine", Image: "engine:latest",
				Command: []string{"/bin/engine"}, Args: []string{"--port=8000"},
				Ports: []corev1.ContainerPort{{ContainerPort: 8000}},
				Env:   []corev1.EnvVar{{Name: "SECRET", Value: "x"}},
			}},
		},
	}
	require.NoError(t, direct.Create(ctx, pod), "failed to create pod")
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = "10.0.0.7"
	require.NoError(t, direct.Status().Update(ctx, pod), "failed to set pod status")

	stored := &corev1.Pod{}
	require.NoError(t, direct.Get(ctx, client.ObjectKeyFromObject(pod), stored))
	require.Len(t, stored.Spec.Containers[0].Env, 1, "trim must be cache-only")

	cached := &corev1.Pod{}
	require.Eventually(t, func() bool {
		return mgr.GetClient().Get(ctx, client.ObjectKeyFromObject(pod), cached) == nil &&
			cached.Status.PodIP == "10.0.0.7"
	}, 30*time.Second, 100*time.Millisecond, "trimmed pod never reached the cache")

	require.Empty(t, cached.ManagedFields)
	require.Equal(t, map[string]string{"keep.example.com/note": "kept"}, cached.Annotations)
	require.Equal(t, map[string]string{"app": "engine"}, cached.Labels)
	require.Equal(t, "node-1", cached.Spec.NodeName)
	require.Equal(t, corev1.PodRunning, cached.Status.Phase)
	require.Equal(t, []corev1.Container{{
		Name: "engine", Command: []string{"/bin/engine"},
		Args: []string{"--port=8000"}, Ports: []corev1.ContainerPort{{ContainerPort: 8000, Protocol: corev1.ProtocolTCP}},
	}}, cached.Spec.Containers)

	// The unstructured Pod informer (notification source / list path) is
	// served by the same manager cache and must hold the trimmed form too.
	// Read the cache directly: the manager client may bypass it for
	// unstructured objects.
	unstructuredPod := &unstructured.Unstructured{}
	unstructuredPod.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Pod"))
	require.Eventually(t, func() bool {
		return mgr.GetCache().Get(ctx, client.ObjectKeyFromObject(pod), unstructuredPod) == nil &&
			unstructuredPod.GetAnnotations()["keep.example.com/note"] == "kept"
	}, 30*time.Second, 100*time.Millisecond, "pod never reached the unstructured cache")

	require.Empty(t, unstructuredPod.GetManagedFields())
	require.Equal(t, map[string]string{"keep.example.com/note": "kept"}, unstructuredPod.GetAnnotations())
	require.Equal(t, map[string]string{"app": "engine"}, unstructuredPod.GetLabels())
	containers, found, err := unstructured.NestedSlice(unstructuredPod.Object, "spec", "containers")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, containers, 1)
	container, ok := containers[0].(map[string]any)
	require.True(t, ok)
	require.NotContains(t, container, "env")
	require.NotContains(t, container, "image")
	podIP, found, err := unstructured.NestedString(unstructuredPod.Object, "status", "podIP")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "10.0.0.7", podIP)
}
