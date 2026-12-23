/*
Copyright 2022 The Kubernetes Authors.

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

package controllers

import (
	"context"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	conditions "sigs.k8s.io/cluster-api/util/conditions"
	deprecatedv1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
	"github.com/syself/cluster-api-provider-hetzner/pkg/scope"
	secretutil "github.com/syself/cluster-api-provider-hetzner/pkg/secrets"
	hcloudclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client"
	fakehcloud "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client/fake"
	"github.com/syself/cluster-api-provider-hetzner/pkg/utils"
	"github.com/syself/cluster-api-provider-hetzner/test/helpers"
)

func getDefaultHetznerClusterSpec() infrav1.HetznerClusterSpec {
	return infrav1.HetznerClusterSpec{
		ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
			Enabled:   ptr.To(true),
			Algorithm: "round_robin",
			ExtraServices: []infrav1.LoadBalancerServiceSpec{
				{
					DestinationPort: 8132,
					ListenPort:      8132,
					Protocol:        "tcp",
				},
				{
					DestinationPort: 8133,
					ListenPort:      8133,
					Protocol:        "tcp",
				},
			},
			Port:   6443,
			Region: "fsn1",
			Type:   "lb11",
		},
		ControlPlaneEndpoint: infrav1.APIEndpoint{},
		ControlPlaneRegions:  []infrav1.Region{"fsn1"},
		HCloudNetwork: infrav1.HCloudNetworkSpec{
			CIDRBlock:       "10.0.0.0/16",
			Enabled:         ptr.To(true),
			NetworkZone:     "eu-central",
			SubnetCIDRBlock: "10.0.0.0/24",
		},
		HCloudPlacementGroups: []infrav1.HCloudPlacementGroupSpec{
			{
				Name: defaultPlacementGroupName,
				Type: "spread",
			},
			{
				Name: "md-0",
				Type: "spread",
			},
		},
		HetznerSecret: infrav1.HetznerSecretRef{
			Key: infrav1.HetznerSecretKeyRef{
				HCloudToken:          ptr.To("hcloud"),
				HetznerRobotUser:     ptr.To("robot-user"),
				HetznerRobotPassword: ptr.To("robot-password"),
			},
			Name: "hetzner-secret",
		},
		SSHKeys: infrav1.HetznerSSHKeys{
			HCloud: []infrav1.SSHKey{
				{
					Name: "testsshkey",
				},
			},
			RescueSecretRef: &infrav1.SSHSecretRef{
				Name: "rescue-ssh-secret",
				Key: infrav1.SSHSecretKeyRef{
					Name:       "sshkey-name",
					PublicKey:  "public-key",
					PrivateKey: "private-key",
				},
			},
		},
	}
}

func isHetznerClusterProvisioned(hetznerCluster *infrav1.HetznerCluster) bool {
	return ptr.Deref(hetznerCluster.Status.Initialization.Provisioned, false)
}

func TestIgnoreInsignificantClusterStatusUpdates(t *testing.T) {
	logger := klog.Background()
	predicate := IgnoreInsignificantClusterStatusUpdates(logger)

	testCases := []struct {
		name     string
		oldObj   *clusterv1.Cluster
		newObj   *clusterv1.Cluster
		expected bool
	}{
		{
			name: "No significant changes",
			oldObj: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Status: clusterv1.ClusterStatus{
					Phase: "Provisioned",
				},
			},
			newObj: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-cluster",
					Namespace:       "default",
					ResourceVersion: "2",
				},
				Status: clusterv1.ClusterStatus{
					Phase: "Provisioned",
				},
			},
			expected: false,
		},
		{
			name: "Significant changes in spec",
			oldObj: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: clusterv1.ClusterSpec{
					ClusterNetwork: clusterv1.ClusterNetwork{
						Pods: clusterv1.NetworkRanges{
							CIDRBlocks: []string{"192.168.0.0/16"},
						},
					},
				},
			},
			newObj: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Spec: clusterv1.ClusterSpec{
					ClusterNetwork: clusterv1.ClusterNetwork{
						Pods: clusterv1.NetworkRanges{
							CIDRBlocks: []string{"10.0.0.0/16"},
						},
					},
				},
			},
			expected: true,
		},
		{
			name: "Changes only in status",
			oldObj: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Status: clusterv1.ClusterStatus{
					Phase: "Provisioning",
				},
			},
			newObj: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-cluster",
					Namespace: "default",
				},
				Status: clusterv1.ClusterStatus{
					Phase: "Provisioned",
				},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			updateEvent := event.UpdateEvent{
				ObjectOld: tc.oldObj,
				ObjectNew: tc.newObj,
			}
			result := predicate.Update(updateEvent)
			if result != tc.expected {
				t.Errorf("Expected %v, but got %v", tc.expected, result)
			}
		})
	}
}

func TestIgnoreInsignificantHetznerClusterStatusUpdates(t *testing.T) {
	logger := klog.Background()
	predicate := IgnoreInsignificantHetznerClusterStatusUpdates(logger)

	testCases := []struct {
		name     string
		oldObj   *infrav1.HetznerCluster
		newObj   *infrav1.HetznerCluster
		expected bool
	}{
		{
			name: "No significant changes",
			oldObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hetzner-cluster",
					Namespace: "default",
				},
				Status: infrav1.HetznerClusterStatus{
					Initialization: infrav1.HetznerClusterInitializationStatus{
						Provisioned: ptr.To(true),
					},
				},
			},
			newObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "test-hetzner-cluster",
					Namespace:       "default",
					ResourceVersion: "2",
				},
				Status: infrav1.HetznerClusterStatus{
					Initialization: infrav1.HetznerClusterInitializationStatus{
						Provisioned: ptr.To(true),
					},
				},
			},
			expected: false,
		},
		{
			name: "Significant changes in spec",
			oldObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hetzner-cluster",
					Namespace: "default",
				},
				Spec: infrav1.HetznerClusterSpec{
					ControlPlaneRegions: []infrav1.Region{"fsn1"},
				},
			},
			newObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hetzner-cluster",
					Namespace: "default",
				},
				Spec: infrav1.HetznerClusterSpec{
					ControlPlaneRegions: []infrav1.Region{"nbg1"},
				},
			},
			expected: true,
		},
		{
			name: "Empty status in new object",
			oldObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hetzner-cluster",
					Namespace: "default",
				},
				Status: infrav1.HetznerClusterStatus{
					Initialization: infrav1.HetznerClusterInitializationStatus{
						Provisioned: ptr.To(true),
					},
				},
			},
			newObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hetzner-cluster",
					Namespace: "default",
				},
				Status: infrav1.HetznerClusterStatus{},
			},
			expected: true,
		},
		{
			name: "Changes only in status",
			oldObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hetzner-cluster",
					Namespace: "default",
				},
				Status: infrav1.HetznerClusterStatus{
					Initialization: infrav1.HetznerClusterInitializationStatus{
						Provisioned: ptr.To(false),
					},
				},
			},
			newObj: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-hetzner-cluster",
					Namespace: "default",
				},
				Status: infrav1.HetznerClusterStatus{
					Initialization: infrav1.HetznerClusterInitializationStatus{
						Provisioned: ptr.To(true),
					},
				},
			},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			updateEvent := event.UpdateEvent{
				ObjectOld: tc.oldObj,
				ObjectNew: tc.newObj,
			}
			result := predicate.Update(updateEvent)
			if result != tc.expected {
				t.Errorf("Expected %v, but got %v", tc.expected, result)
			}
		})
	}
}

// TestWorkloadClusterSecretNames verifies which workload-cluster secrets CAPH
// reconciles for the configured management-cluster secret name.
func TestControlPlaneMachineToHetznerClusterPredicate(t *testing.T) {
	predicate := controlPlaneMachineToHetznerClusterPredicate()

	withServerAvailable := func(m *infrav1.HCloudMachine, status metav1.ConditionStatus) *infrav1.HCloudMachine {
		conditions.Set(m, metav1.Condition{
			Type:   infrav1.HCloudMachineServerAvailableCondition,
			Status: status,
			Reason: "reason",
		})
		return m
	}

	controlPlaneHCloudMachine := func(name string) *infrav1.HCloudMachine {
		return &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
				Labels:    map[string]string{clusterv1.MachineControlPlaneLabel: ""},
			},
		}
	}

	workerHCloudMachine := func(name string) *infrav1.HCloudMachine {
		return &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "default",
			},
		}
	}

	t.Run("update: control plane machine ServerAvailable transitions to True", func(t *testing.T) {
		oldObj := withServerAvailable(controlPlaneHCloudMachine("cp-0"), metav1.ConditionFalse)
		newObj := withServerAvailable(controlPlaneHCloudMachine("cp-0"), metav1.ConditionTrue)
		require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}))
	})

	t.Run("update: worker machine ServerAvailable transitions to True", func(t *testing.T) {
		oldObj := withServerAvailable(workerHCloudMachine("md-0"), metav1.ConditionFalse)
		newObj := withServerAvailable(workerHCloudMachine("md-0"), metav1.ConditionTrue)
		require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}))
	})

	t.Run("update: control plane machine ServerAvailable stays True", func(t *testing.T) {
		oldObj := withServerAvailable(controlPlaneHCloudMachine("cp-0"), metav1.ConditionTrue)
		newObj := withServerAvailable(controlPlaneHCloudMachine("cp-0"), metav1.ConditionTrue)
		require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}))
	})

	t.Run("delete: control plane machine", func(t *testing.T) {
		require.True(t, predicate.Delete(event.DeleteEvent{Object: controlPlaneHCloudMachine("cp-0")}))
	})

	t.Run("delete: worker machine", func(t *testing.T) {
		require.False(t, predicate.Delete(event.DeleteEvent{Object: workerHCloudMachine("md-0")}))
	})

	t.Run("update: bare metal control plane machine uses its own condition type", func(t *testing.T) {
		oldObj := &infrav1.HetznerBareMetalMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "cp-0",
				Namespace: "default",
				Labels:    map[string]string{clusterv1.MachineControlPlaneLabel: ""},
			},
		}
		newObj := oldObj.DeepCopy()
		conditions.Set(newObj, metav1.Condition{
			Type:   infrav1.HetznerBareMetalMachineServerAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: "reason",
		})
		require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: oldObj, ObjectNew: newObj}))
	})
}

func TestHetznerSecretToHetznerClusters(t *testing.T) {
	ctx := context.Background()

	testScheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(testScheme))
	utilruntime.Must(infrav1.AddToScheme(testScheme))

	const (
		namespace      = "default"
		otherNamespace = "other"
		secretName     = "hetzner"
	)

	newHetznerCluster := func(clusterNamespace, name, referencedSecret string, deleting bool) *infrav1.HetznerCluster {
		cluster := &infrav1.HetznerCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: clusterNamespace},
			Spec: infrav1.HetznerClusterSpec{
				HetznerSecret: infrav1.HetznerSecretRef{Name: referencedSecret},
			},
		}
		if deleting {
			deletionTime := metav1.Now()
			cluster.DeletionTimestamp = &deletionTime
			cluster.Finalizers = []string{"test-finalizer"}
		}
		return cluster
	}

	matchingA := newHetznerCluster(namespace, "cluster-a", secretName, false)
	matchingB := newHetznerCluster(namespace, "cluster-b", secretName, false)
	unrelated := newHetznerCluster(namespace, "unrelated", "other-secret", false)
	deleting := newHetznerCluster(namespace, "deleting", secretName, true)
	crossNamespace := newHetznerCluster(otherNamespace, "cross-namespace", secretName, false)
	externallyManaged := newHetznerCluster(namespace, "externally-managed", secretName, false)
	externallyManaged.Annotations = map[string]string{clusterv1.ManagedByAnnotation: "other-controller"}

	c := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(matchingA, matchingB, unrelated, deleting, crossNamespace, externallyManaged).
		Build()

	r := &HetznerClusterReconciler{Client: c}

	got := r.hetznerSecretToHetznerClusters(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace}})
	require.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: client.ObjectKey{Namespace: namespace, Name: matchingA.Name}},
		{NamespacedName: client.ObjectKey{Namespace: namespace, Name: matchingB.Name}},
		{NamespacedName: client.ObjectKey{Namespace: namespace, Name: deleting.Name}},
	}, got)

	require.Empty(t, r.hetznerSecretToHetznerClusters(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unreferenced", Namespace: namespace}}))
}

func TestHetznerSecretToHetznerClustersRespectsWatchFilter(t *testing.T) {
	ctx := context.Background()

	testScheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(testScheme))
	utilruntime.Must(infrav1.AddToScheme(testScheme))

	const (
		namespace  = "default"
		secretName = "hetzner"
		filterFoo  = "foo"
		filterBar  = "bar"
	)

	newHetznerCluster := func(name, referencedSecret, watchFilterLabel string) *infrav1.HetznerCluster {
		cluster := &infrav1.HetznerCluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: infrav1.HetznerClusterSpec{
				HetznerSecret: infrav1.HetznerSecretRef{Name: referencedSecret},
			},
		}
		if watchFilterLabel != "" {
			cluster.Labels = map[string]string{clusterv1.WatchLabel: watchFilterLabel}
		}
		return cluster
	}

	ownedByFoo := newHetznerCluster("owned-by-foo", secretName, filterFoo)
	ownedByBar := newHetznerCluster("owned-by-bar", secretName, filterBar)
	unlabelled := newHetznerCluster("unlabelled", secretName, "")

	c := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(ownedByFoo, ownedByBar, unlabelled).
		Build()

	fooReconciler := &HetznerClusterReconciler{Client: c, WatchFilterValue: filterFoo}
	got := fooReconciler.hetznerSecretToHetznerClusters(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace}})
	require.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: client.ObjectKey{Namespace: namespace, Name: ownedByFoo.Name}},
	}, got, "a reconciler with --watch-filter=foo must only enqueue HetznerClusters labelled foo")

	emptyFilterReconciler := &HetznerClusterReconciler{Client: c, WatchFilterValue: ""}
	got = emptyFilterReconciler.hetznerSecretToHetznerClusters(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: namespace}})
	require.ElementsMatch(t, []reconcile.Request{
		{NamespacedName: client.ObjectKey{Namespace: namespace, Name: ownedByFoo.Name}},
		{NamespacedName: client.ObjectKey{Namespace: namespace, Name: ownedByBar.Name}},
		{NamespacedName: client.ObjectKey{Namespace: namespace, Name: unlabelled.Name}},
	}, got, "an empty --watch-filter must still enqueue every matching HetznerCluster regardless of label")
}

func TestWorkloadClusterSecretNames(t *testing.T) {
	testCases := []struct {
		name       string
		secretName string
		want       []string
	}{
		{
			name:       "keep hcloud as single secret",
			secretName: "hcloud",
			want:       []string{"hcloud"},
		},
		{
			name:       "add hcloud compatibility secret",
			secretName: "hetzner",
			want:       []string{"hetzner", "hcloud"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := workloadClusterSecretNames(tc.secretName)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestWorkloadClusterHCloudTokenKeys verifies when CAPH adds the upstream
// compatibility key alongside the configured management-cluster key.
func TestWorkloadClusterHCloudTokenKeys(t *testing.T) {
	testCases := []struct {
		name          string
		secretName    string
		configuredKey string
		want          []string
	}{
		{
			name:          "non-hcloud secrets only keep configured key",
			secretName:    "hetzner",
			configuredKey: "custom-token",
			want:          []string{"custom-token"},
		},
		{
			name:          "hcloud secret adds token compatibility key",
			secretName:    "hcloud",
			configuredKey: "custom-token",
			want:          []string{"custom-token", "token"},
		},
		{
			name:          "non-hcloud secrets keep hcloud configured key without duplication",
			secretName:    "hetzner",
			configuredKey: "hcloud",
			want:          []string{"hcloud"},
		},
		{
			name:          "existing token key is not duplicated",
			secretName:    "hcloud",
			configuredKey: "token",
			want:          []string{"token"},
		},
		{
			name:          "other secret names only keep configured key",
			secretName:    "custom-name",
			configuredKey: "custom-token",
			want:          []string{"custom-token"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := keysForWorkloadClusterSecret(tc.secretName, tc.configuredKey, "token")
			require.Equal(t, tc.want, got)
		})
	}
}

// TestReconcileOneWorkloadClusterSecretHetzner verifies that the configured
// workload-cluster secret keeps the configured key names without adding the
// upstream compatibility aliases.
func TestReconcileOneWorkloadClusterSecretHetzner(t *testing.T) {
	ctx := context.Background()

	testScheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(testScheme))
	utilruntime.Must(infrav1.AddToScheme(testScheme))

	hetznerCluster := &infrav1.HetznerCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-ns",
			UID:       "test-cluster-uid",
		},
		Spec: getDefaultHetznerClusterSpec(),
	}
	hetznerCluster.Spec.HetznerSecret.Name = "hetzner"
	hetznerCluster.Spec.HetznerSecret.Key.HCloudToken = ptr.To("custom-token")
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotUser = ptr.To("custom-robot-user")
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotPassword = ptr.To("custom-robot-password")
	hetznerCluster.Spec.HCloudNetwork.Enabled = ptr.To(false)
	hetznerCluster.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
		Host: "198.51.100.10",
		Port: 6443,
	}

	mgtSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hetznerCluster.Spec.HetznerSecret.Name,
			Namespace: hetznerCluster.Namespace,
		},
		Data: map[string][]byte{
			"custom-token":          []byte("my-token"),
			"custom-robot-user":     []byte("my-user"),
			"custom-robot-password": []byte("my-password"),
		},
	}

	mgtClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(hetznerCluster.DeepCopy(), mgtSecret.DeepCopy()).
		Build()
	wlClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		Build()

	clusterScope := &scope.ClusterScope{
		Logger:         klog.Background(),
		Client:         mgtClient,
		APIReader:      mgtClient,
		HetznerCluster: hetznerCluster,
	}

	require.NoError(t, reconcileOneWorkloadClusterSecret(ctx, clusterScope, wlClient, "hetzner"))

	secret := &corev1.Secret{}
	require.NoError(t, wlClient.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: "hetzner"}, secret))
	require.Equal(t, "my-token", string(secret.Data["custom-token"]))
	require.NotContains(t, secret.Data, "hcloud")
	require.NotContains(t, secret.Data, "token")
	require.Equal(t, "my-user", string(secret.Data["custom-robot-user"]))
	require.Equal(t, "my-password", string(secret.Data["custom-robot-password"]))
	require.NotContains(t, secret.Data, "robot-user")
	require.NotContains(t, secret.Data, "robot-password")
	require.Equal(t, "198.51.100.10", string(secret.Data["apiserver-host"]))
	require.Equal(t, "6443", string(secret.Data["apiserver-port"]))

	require.NotContains(t, secret.Data, "note")
}

// TestReconcileOneWorkloadClusterSecretHCloud verifies that the "hcloud"
// compatibility secret exposes both the configured keys and the upstream alias
// keys expected by external consumers.
func TestReconcileOneWorkloadClusterSecretHCloud(t *testing.T) {
	ctx := context.Background()

	testScheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(testScheme))
	utilruntime.Must(infrav1.AddToScheme(testScheme))

	hetznerCluster := &infrav1.HetznerCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-ns",
			UID:       "test-cluster-uid",
		},
		Spec: getDefaultHetznerClusterSpec(),
	}
	hetznerCluster.Spec.HetznerSecret.Name = "hetzner"
	hetznerCluster.Spec.HetznerSecret.Key.HCloudToken = ptr.To("custom-token")
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotUser = ptr.To("custom-robot-user")
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotPassword = ptr.To("custom-robot-password")
	hetznerCluster.Spec.HCloudNetwork.Enabled = ptr.To(false)
	hetznerCluster.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
		Host: "198.51.100.10",
		Port: 6443,
	}

	mgtSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hetznerCluster.Spec.HetznerSecret.Name,
			Namespace: hetznerCluster.Namespace,
		},
		Data: map[string][]byte{
			"custom-token":          []byte("my-token"),
			"custom-robot-user":     []byte("my-user"),
			"custom-robot-password": []byte("my-password"),
		},
	}

	mgtClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(hetznerCluster.DeepCopy(), mgtSecret.DeepCopy()).
		Build()
	wlClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		Build()

	clusterScope := &scope.ClusterScope{
		Logger:         klog.Background(),
		Client:         mgtClient,
		APIReader:      mgtClient,
		HetznerCluster: hetznerCluster,
	}

	require.NoError(t, reconcileOneWorkloadClusterSecret(ctx, clusterScope, wlClient, "hcloud"))

	secret := &corev1.Secret{}
	require.NoError(t, wlClient.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: "hcloud"}, secret))
	require.Equal(t, "my-token", string(secret.Data["custom-token"]))
	require.Equal(t, "my-token", string(secret.Data["token"]))
	require.NotContains(t, secret.Data, "hcloud")
	require.Equal(t, "my-user", string(secret.Data["custom-robot-user"]))
	require.Equal(t, "my-password", string(secret.Data["custom-robot-password"]))
	require.Equal(t, "my-user", string(secret.Data["robot-user"]))
	require.Equal(t, "my-password", string(secret.Data["robot-password"]))
	require.Equal(t, "198.51.100.10", string(secret.Data["apiserver-host"]))
	require.Equal(t, "6443", string(secret.Data["apiserver-port"]))

	require.NotContains(t, secret.Data, "note")
}

// TestReconcileAllWorkloadClusterSecretsCreatesCompatibilitySecret verifies
// that reconciling a non-default management secret creates both workload
// secrets with the expected per-secret data.
func TestReconcileAllWorkloadClusterSecretsCreatesCompatibilitySecret(t *testing.T) {
	ctx := context.Background()

	testScheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(testScheme))
	utilruntime.Must(infrav1.AddToScheme(testScheme))

	hetznerCluster := &infrav1.HetznerCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-ns",
			UID:       "test-cluster-uid",
		},
		Spec: getDefaultHetznerClusterSpec(),
	}
	hetznerCluster.Spec.HetznerSecret.Name = "hetzner"
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotUser = ptr.To("custom-robot-user")
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotPassword = ptr.To("custom-robot-password")
	hetznerCluster.Spec.HCloudNetwork.Enabled = ptr.To(false)
	hetznerCluster.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
		Host: "198.51.100.10",
		Port: 6443,
	}

	mgtSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hetznerCluster.Spec.HetznerSecret.Name,
			Namespace: hetznerCluster.Namespace,
		},
		Data: map[string][]byte{
			"hcloud":                []byte("my-token"),
			"custom-robot-user":     []byte("my-user"),
			"custom-robot-password": []byte("my-password"),
		},
	}

	mgtClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(hetznerCluster.DeepCopy(), mgtSecret.DeepCopy()).
		Build()
	wlClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		Build()

	clusterScope := &scope.ClusterScope{
		Logger:         klog.Background(),
		Client:         mgtClient,
		APIReader:      mgtClient,
		HetznerCluster: hetznerCluster,
	}

	require.NoError(t, reconcileAllWorkloadClusterSecrets(ctx, clusterScope, wlClient))

	for _, name := range []string{"hetzner", "hcloud"} {
		secret := &corev1.Secret{}
		require.NoError(t, wlClient.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: name}, secret))
		switch name {
		case "hetzner":
			require.Equal(t, "my-token", string(secret.Data["hcloud"]))
			require.NotContains(t, secret.Data, "token")
			require.Equal(t, "my-user", string(secret.Data["custom-robot-user"]))
			require.Equal(t, "my-password", string(secret.Data["custom-robot-password"]))
			require.NotContains(t, secret.Data, "robot-user")
			require.NotContains(t, secret.Data, "robot-password")
		case "hcloud":
			require.Equal(t, "my-token", string(secret.Data["hcloud"]))
			require.Equal(t, "my-token", string(secret.Data["token"]))
			require.Equal(t, "my-user", string(secret.Data["custom-robot-user"]))
			require.Equal(t, "my-password", string(secret.Data["custom-robot-password"]))
			require.Equal(t, "my-user", string(secret.Data["robot-user"]))
			require.Equal(t, "my-password", string(secret.Data["robot-password"]))
		}
	}
}

func TestReconcileAllWorkloadClusterSecretsUpdatesRotatedCredentials(t *testing.T) {
	ctx := context.Background()

	testScheme := runtime.NewScheme()
	utilruntime.Must(corev1.AddToScheme(testScheme))
	utilruntime.Must(infrav1.AddToScheme(testScheme))

	hetznerCluster := &infrav1.HetznerCluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-cluster",
			Namespace: "test-ns",
			UID:       "test-cluster-uid",
		},
		Spec: getDefaultHetznerClusterSpec(),
	}
	hetznerCluster.Spec.HetznerSecret.Name = "hetzner"
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotUser = ptr.To("custom-robot-user")
	hetznerCluster.Spec.HetznerSecret.Key.HetznerRobotPassword = ptr.To("custom-robot-password")
	hetznerCluster.Spec.HCloudNetwork.Enabled = ptr.To(false)
	hetznerCluster.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
		Host: "198.51.100.10",
		Port: 6443,
	}

	mgtSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hetznerCluster.Spec.HetznerSecret.Name,
			Namespace: hetznerCluster.Namespace,
		},
		Data: map[string][]byte{
			"hcloud":                []byte("my-token"),
			"custom-robot-user":     []byte("my-user"),
			"custom-robot-password": []byte("my-password"),
		},
	}

	mgtClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		WithObjects(hetznerCluster.DeepCopy(), mgtSecret.DeepCopy()).
		Build()
	wlClient := fakeclient.NewClientBuilder().
		WithScheme(testScheme).
		Build()

	clusterScope := &scope.ClusterScope{
		Logger:         klog.Background(),
		Client:         mgtClient,
		APIReader:      mgtClient,
		HetznerCluster: hetznerCluster,
	}

	require.NoError(t, reconcileAllWorkloadClusterSecrets(ctx, clusterScope, wlClient))

	require.NoError(t, mgtClient.Get(ctx, client.ObjectKeyFromObject(mgtSecret), mgtSecret))
	mgtSecret.Data["hcloud"] = []byte("rotated-token")
	mgtSecret.Data["custom-robot-user"] = []byte("rotated-user")
	mgtSecret.Data["custom-robot-password"] = []byte("rotated-password")
	require.NoError(t, mgtClient.Update(ctx, mgtSecret))
	require.NoError(t, reconcileAllWorkloadClusterSecrets(ctx, clusterScope, wlClient))

	for _, name := range []string{"hetzner", "hcloud"} {
		secret := &corev1.Secret{}
		require.NoError(t, wlClient.Get(ctx, client.ObjectKey{Namespace: metav1.NamespaceSystem, Name: name}, secret))
		require.Equal(t, "rotated-token", string(secret.Data["hcloud"]))
		require.Equal(t, "rotated-user", string(secret.Data["custom-robot-user"]))
		require.Equal(t, "rotated-password", string(secret.Data["custom-robot-password"]))
		if name == "hcloud" {
			require.Equal(t, "rotated-token", string(secret.Data["token"]))
			require.Equal(t, "rotated-user", string(secret.Data["robot-user"]))
			require.Equal(t, "rotated-password", string(secret.Data["robot-password"]))
		}
	}
}

var _ = Describe("Hetzner ClusterReconciler", func() {
	Context("cluster tests", func() {
		var (
			err       error
			namespace string
			testNs    *corev1.Namespace

			instance    *infrav1.HetznerCluster
			capiCluster *clusterv1.Cluster

			hetznerSecret *corev1.Secret

			key                client.ObjectKey
			lbName             string
			hetznerClusterName string
			hcloudClient       hcloudclient.Client
		)
		BeforeEach(func() {
			var finish func()
			testNs, finish, err = testEnv.ResetAndCreateNamespace(ctx, "cluster-tests")
			defer finish()
			Expect(err).NotTo(HaveOccurred())
			hcloudClient = testEnv.HCloudClientFactory.NewClient("fake-token")

			namespace = testNs.Name

			lbName = utils.GenerateName(nil, "myloadbalancer")

			hetznerClusterName = utils.GenerateName(nil, "hetzner-test1")
			// Create capi cluster
			capiCluster = &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "test1-",
					Namespace:    namespace,
					Finalizers:   []string{clusterv1.ClusterFinalizer},
				},
				Spec: clusterv1.ClusterSpec{
					InfrastructureRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: infrav1.GroupVersion.Group,
						Kind:     "HetznerCluster",
						Name:     hetznerClusterName,
					},
				},
			}
			Expect(testEnv.Create(ctx, capiCluster)).To(Succeed())

			// Create the HetznerCluster object
			instance = &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      hetznerClusterName,
					Namespace: namespace,
					OwnerReferences: []metav1.OwnerReference{
						{
							APIVersion: clusterv1.GroupVersion.String(),
							Kind:       "Cluster",
							Name:       capiCluster.Name,
							UID:        capiCluster.UID,
						},
					},
				},
				Spec: getDefaultHetznerClusterSpec(),
			}

			hetznerSecret = getDefaultHetznerSecret(namespace)
			Expect(testEnv.Create(ctx, hetznerSecret)).To(Succeed())

			key = client.ObjectKey{Namespace: namespace, Name: hetznerClusterName}
		})

		AfterEach(func() {
			Expect(testEnv.Cleanup(ctx, testNs, capiCluster, instance, hetznerSecret)).To(Succeed())
		})

		It("should set the finalizer", func() {
			Expect(testEnv.Create(ctx, instance)).To(Succeed())

			Eventually(func() bool {
				if err := testEnv.Get(ctx, key, instance); err != nil {
					return false
				}
				return len(instance.Finalizers) > 0
			}, timeout, time.Second).Should(BeTrue())
		})

		It("should set the Deleting condition when the HetznerCluster is being deleted", func() {
			// Add a blocking finalizer so the object is not immediately garbage-collected
			// after the controller removes its own finalizer. This gives us a stable window
			// to observe the Deleting condition.
			const testFinalizer = "test.caph.syself.com/block-deletion"
			instance.Finalizers = append(instance.Finalizers, testFinalizer)
			Expect(testEnv.Create(ctx, instance)).To(Succeed())

			// Wait for the controller to reconcile and add the CAPH finalizer.
			Eventually(func() bool {
				if err := testEnv.Get(ctx, key, instance); err != nil {
					return false
				}
				for _, f := range instance.Finalizers {
					if f == infrav1.HetznerClusterFinalizer {
						return true
					}
				}
				return false
			}, timeout, time.Second).Should(BeTrue())

			// Trigger deletion. The DeletionTimestamp is set but the object is not removed
			// because testFinalizer is still present.
			Expect(testEnv.Delete(ctx, instance)).To(Succeed())

			// The controller should set the Deleting condition to True once it
			// processes the deletion request.
			Eventually(func() bool {
				return isPresentAndTrueWithReason(key, instance, infrav1.HetznerClusterDeletingCondition, infrav1.HetznerClusterDeletingReason)
			}, timeout, time.Second).Should(BeTrue())

			// Remove the blocking finalizer so the object can be fully cleaned up.
			Eventually(func() error {
				if err := testEnv.Get(ctx, key, instance); err != nil {
					return err
				}
				newFinalizers := make([]string, 0, len(instance.Finalizers))
				for _, f := range instance.Finalizers {
					if f != testFinalizer {
						newFinalizers = append(newFinalizers, f)
					}
				}
				instance.Finalizers = newFinalizers
				return testEnv.Update(ctx, instance)
			}, timeout).Should(Succeed())
		})

		Context("load balancer", func() {
			It("should create load balancer and update it accordingly", func() {
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					return isPresentAndTrueDeprecatedV1Beta1(key, instance, infrav1.LoadBalancerReadyV1Beta1Condition) &&
						isPresentAndTrueWithReason(key, instance, infrav1.HetznerClusterLoadBalancerReadyCondition, string(infrav1.HetznerClusterLoadBalancerReadyReason))
				}, timeout, time.Second).Should(BeTrue())

				newLBName := "new-lb-name"
				newLBType := "lb31"

				By("updating load balancer type")

				ph, err := patch.NewHelper(instance, testEnv)
				Expect(err).ShouldNot(HaveOccurred())

				instance.Spec.ControlPlaneLoadBalancer.Type = newLBType

				Eventually(func() error {
					return ph.Patch(ctx, instance, patch.WithStatusObservedGeneration{})
				}, timeout).Should(BeNil())

				By("updating load balancer name")

				ph, err = patch.NewHelper(instance, testEnv)
				Expect(err).ShouldNot(HaveOccurred())

				instance.Spec.ControlPlaneLoadBalancer.Name = &newLBName

				Eventually(func() error {
					return ph.Patch(ctx, instance, patch.WithStatusObservedGeneration{})
				}, timeout).Should(BeNil())

				By("listing load balancers and checking spec")

				// Check in hetzner API
				Eventually(func() bool {
					loadBalancers, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{
						ListOpts: hcloud.ListOpts{
							LabelSelector: utils.LabelsToLabelSelector(map[string]string{instance.ClusterTagKey(): "owned"}),
						},
					})
					if err != nil {
						testEnv.GetLogger().Info("failed to list load balancers", "err", err)
						return false
					}
					if len(loadBalancers) > 1 {
						testEnv.GetLogger().Info("there are multiple load balancers found", "number of load balancers", loadBalancers)
						return false
					}
					if len(loadBalancers) == 0 {
						testEnv.GetLogger().Info("no load balancer found")
						return false
					}

					lb := loadBalancers[0]

					if lb.Name != newLBName {
						testEnv.GetLogger().Info("wrong name", "want", newLBName, "got", lb.Name)
						return false
					}
					if lb.LoadBalancerType.Name != newLBType {
						testEnv.GetLogger().Info("wrong type", "want", newLBType, "got", lb.LoadBalancerType.Name)
						return false
					}

					return true
				}, 2*timeout, 1*time.Second).Should(BeTrue())
			})

			It("should update extra targets", func() {
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					return isPresentAndTrueDeprecatedV1Beta1(key, instance, infrav1.LoadBalancerReadyV1Beta1Condition) &&
						isPresentAndTrueWithReason(key, instance, infrav1.HetznerClusterLoadBalancerReadyCondition, string(infrav1.HetznerClusterLoadBalancerReadyReason))
				}, timeout).Should(BeTrue())

				By("adding additional extra services")

				ph, err := patch.NewHelper(instance, testEnv)
				Expect(err).ShouldNot(HaveOccurred())

				instance.Spec.ControlPlaneLoadBalancer.ExtraServices = append(instance.Spec.ControlPlaneLoadBalancer.ExtraServices,
					infrav1.LoadBalancerServiceSpec{
						DestinationPort: 8134,
						ListenPort:      8134,
						Protocol:        "tcp",
					})

				Eventually(func() error {
					return ph.Patch(ctx, instance, patch.WithStatusObservedGeneration{})
				}, timeout).Should(BeNil())

				Eventually(func() int {
					loadBalancers, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{
						ListOpts: hcloud.ListOpts{
							LabelSelector: utils.LabelsToLabelSelector(map[string]string{instance.ClusterTagKey(): "owned"}),
						},
					})
					if err != nil {
						return -1
					}
					if len(loadBalancers) > 1 {
						return -2
					}
					if len(loadBalancers) == 0 {
						return -3
					}
					lb := loadBalancers[0]

					return len(lb.Services)
				}, timeout).Should(Equal(len(instance.Spec.ControlPlaneLoadBalancer.ExtraServices) + 1))

				By("reducing extra targets")

				ph, err = patch.NewHelper(instance, testEnv)
				Expect(err).ShouldNot(HaveOccurred())
				instance.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
					{
						DestinationPort: 8134,
						ListenPort:      8134,
						Protocol:        "tcp",
					},
				}

				Eventually(func() error {
					return ph.Patch(ctx, instance, patch.WithStatusObservedGeneration{})
				}, timeout).Should(BeNil())

				Eventually(func() int {
					loadBalancers, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{
						ListOpts: hcloud.ListOpts{
							LabelSelector: utils.LabelsToLabelSelector(map[string]string{instance.ClusterTagKey(): "owned"}),
						},
					})
					if err != nil {
						return -1
					}
					if len(loadBalancers) > 1 {
						return -2
					}
					if len(loadBalancers) == 0 {
						return -3
					}
					lb := loadBalancers[0]

					return len(lb.Services)
				}, timeout).Should(Equal(len(instance.Spec.ControlPlaneLoadBalancer.ExtraServices) + 1))

				By("removing extra targets")

				ph, err = patch.NewHelper(instance, testEnv)
				Expect(err).ShouldNot(HaveOccurred())
				instance.Spec.ControlPlaneLoadBalancer.ExtraServices = nil

				Eventually(func() error {
					return ph.Patch(ctx, instance, patch.WithStatusObservedGeneration{})
				}, timeout).Should(BeNil())

				Eventually(func() int {
					loadBalancers, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{
						ListOpts: hcloud.ListOpts{
							LabelSelector: utils.LabelsToLabelSelector(map[string]string{instance.ClusterTagKey(): "owned"}),
						},
					})
					if err != nil {
						return -1
					}
					if len(loadBalancers) > 1 {
						return -2
					}
					if len(loadBalancers) == 0 {
						return -3
					}
					lb := loadBalancers[0]

					return len(lb.Services)
				}, timeout).Should(Equal(len(instance.Spec.ControlPlaneLoadBalancer.ExtraServices) + 1))
			})

			It("should not create load balancer if disabled and the cluster should get ready", func() {
				instance.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(false)
				instance.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
					Host: "my.test.host",
					Port: 6443,
				}
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					if err := testEnv.Get(ctx, key, instance); err != nil {
						return false
					}

					return instance.Status.ControlPlaneLoadBalancer == nil &&
						instance.Status.Initialization.Provisioned != nil &&
						*instance.Status.Initialization.Provisioned
				}, timeout, time.Second).Should(BeTrue())

				By("making sure LoadBalancerReady condition is not set")
				Expect(isAbsent(key, instance, infrav1.HetznerClusterLoadBalancerReadyCondition)).To(BeTrue())
				Expect(deprecatedv1beta1conditions.Has(instance, infrav1.LoadBalancerReadyV1Beta1Condition)).To(BeFalse())
			})

			It("should not use the public IPv4 of an existing load balancer whose public interface is off", func() {
				_, err := hcloudClient.CreateLoadBalancer(ctx, hcloud.LoadBalancerCreateOpts{
					Name:             lbName,
					Algorithm:        &hcloud.LoadBalancerAlgorithm{Type: hcloud.LoadBalancerAlgorithmTypeLeastConnections},
					LoadBalancerType: &hcloud.LoadBalancerType{Name: "mytype"},
					PublicInterface:  ptr.To(false),
				})
				Expect(err).To(BeNil())

				instance.Spec.ControlPlaneLoadBalancer.Name = &lbName
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				By("checking that the endpoint is not set and the condition says why")
				Eventually(func(g Gomega) {
					g.Expect(testEnv.Get(ctx, key, instance)).To(Succeed())
					condition := conditions.Get(instance, infrav1.HetznerClusterControlPlaneEndpointSetCondition)
					g.Expect(condition).ToNot(BeNil())
					g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(condition.Message).To(ContainSubstring("public interface turned off"))
				}, timeout, time.Second).Should(Succeed())
				Expect(instance.Spec.ControlPlaneEndpoint.Host).To(BeEmpty())

				By("setting only the host")
				patchHelper, err := patch.NewHelper(instance, testEnv)
				Expect(err).To(BeNil())
				instance.Spec.ControlPlaneEndpoint.Host = "10.0.0.2"
				Expect(patchHelper.Patch(ctx, instance)).To(Succeed())

				Eventually(func(g Gomega) {
					g.Expect(testEnv.Get(ctx, key, instance)).To(Succeed())
					g.Expect(conditions.IsTrue(instance, infrav1.HetznerClusterControlPlaneEndpointSetCondition)).To(BeTrue())
					g.Expect(instance.Spec.ControlPlaneEndpoint).To(Equal(infrav1.APIEndpoint{
						Host: "10.0.0.2",
						Port: instance.Spec.ControlPlaneLoadBalancer.Port,
					}))
				}, timeout, time.Second).Should(Succeed())
			})

			It("should take over an existing load balancer with correct name", func() {
				By("creating load balancer manually")

				opts := hcloud.LoadBalancerCreateOpts{
					Name:             lbName,
					Algorithm:        &hcloud.LoadBalancerAlgorithm{Type: hcloud.LoadBalancerAlgorithmTypeLeastConnections},
					LoadBalancerType: &hcloud.LoadBalancerType{Name: "mytype"},
				}

				_, err := hcloudClient.CreateLoadBalancer(ctx, opts)
				Expect(err).To(BeNil())

				By("making sure that there is no label set")
				loadBalancers, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{Name: lbName})
				Expect(err).To(BeNil())
				Expect(loadBalancers).To(HaveLen(1))

				_, found := loadBalancers[0].Labels[instance.ClusterTagKey()]
				Expect(found).To(BeFalse())

				By("creating cluster object")

				instance.Spec.ControlPlaneLoadBalancer.Name = &lbName
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				By("checking that cluster is ready")

				Eventually(func() bool {
					err := testEnv.Get(ctx, client.ObjectKeyFromObject(instance), instance)
					if err != nil {
						return false
					}
					c := deprecatedv1beta1conditions.Get(instance, infrav1.LoadBalancerReadyV1Beta1Condition)
					if c == nil {
						GinkgoLogr.Info("LoadBalancerReadyCondition is nil")
						return false
					}
					if c.Status == corev1.ConditionTrue {
						GinkgoLogr.Info("LoadBalancerReadyCondition is True now")
						return conditions.IsTrue(instance, infrav1.HetznerClusterLoadBalancerReadyCondition)
					}
					GinkgoLogr.Info("LoadBalancerReadyCondition is not True yet.",
						"reason", c.Reason,
						"message", c.Message,
					)
					return false
				}, 2*timeout, time.Second).Should(BeTrue())

				By("checking that load balancer has label set")

				loadBalancers, err = hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{Name: lbName})
				Expect(err).To(BeNil())
				Expect(loadBalancers).To(HaveLen(1))

				value, found := loadBalancers[0].Labels[instance.ClusterTagKey()]
				Expect(found).To(BeTrue())
				Expect(value).To(Equal(string(infrav1.ResourceLifecycleOwned)))

				By("checking that kubeapi service is set on load balancer")

				var foundHetznerCluster infrav1.HetznerCluster

				Eventually(func() bool {
					if err := testEnv.Get(ctx, key, &foundHetznerCluster); err != nil {
						testEnv.GetLogger().Error(err, "failed to fetch HetznerCluster")
						return false
					}

					// fetch load balancer again as reconcilement of additional services happens after the load balancer has been created
					loadBalancers, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{Name: lbName})
					if err != nil {
						testEnv.GetLogger().Error(err, "failed to list load balancers")
						return false
					}

					if len(loadBalancers) != 1 {
						testEnv.GetLogger().Info("expect 1 load balancer - but did not get it", "got", len(loadBalancers))
						return false
					}

					lb := loadBalancers[0]
					for _, service := range lb.Services {
						if service.ListenPort == int(foundHetznerCluster.Spec.ControlPlaneEndpoint.Port) {
							return true
						}
					}

					testEnv.GetLogger().Info(
						"Could not find listenPort of kubeapiserver in load balancer services",
						"load balancer services", lb.Services,
						"listenPort of kubeAPI service", foundHetznerCluster.Spec.ControlPlaneEndpoint.Port,
					)
					return false
				}, timeout, time.Second).Should(BeTrue())

				By("deleting the cluster and load balancer and testing that owned label is gone")

				Expect(testEnv.Delete(ctx, instance))

				Eventually(func() bool {
					loadBalancers, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{Name: lbName})
					// there should always be one load balancer, if not, then this is a problem where we can immediately return
					Expect(err).To(BeNil())
					Expect(loadBalancers).To(HaveLen(1))

					_, found := loadBalancers[0].Labels[instance.ClusterTagKey()]
					return found
				}, timeout, time.Second).Should(BeFalse())
			})

			It("should set the appropriate condition if a named load balancer is taken by another cluster", func() {
				By("creating load balancer manually")
				labelsOwnedByOtherCluster := map[string]string{instance.ClusterTagKey() + "s": string(infrav1.ResourceLifecycleOwned)}
				opts := hcloud.LoadBalancerCreateOpts{
					Name:             lbName,
					Algorithm:        &hcloud.LoadBalancerAlgorithm{Type: hcloud.LoadBalancerAlgorithmTypeLeastConnections},
					LoadBalancerType: &hcloud.LoadBalancerType{Name: "mytype"},
					Labels:           labelsOwnedByOtherCluster,
				}

				_, err := hcloudClient.CreateLoadBalancer(ctx, opts)
				Expect(err).To(BeNil())

				By("creating cluster object")

				instance.Spec.ControlPlaneLoadBalancer.Name = &lbName
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				By("checking that cluster is ready")

				Eventually(func() bool {
					return isPresentAndFalseWithReasonDeprecatedV1Beta1(key, instance, infrav1.LoadBalancerReadyV1Beta1Condition, infrav1.LoadBalancerFailedToOwnV1Beta1Reason) &&
						isPresentAndFalseWithReason(key, instance, infrav1.HetznerClusterLoadBalancerReadyCondition, infrav1.HetznerClusterLoadBalancerOwningFailedReason)
				}, timeout, time.Second).Should(BeTrue())
			})

			It("should set the appropriate condition if a named load balancer is not found", func() {
				By("creating cluster object")

				instance.Spec.ControlPlaneLoadBalancer.Name = &lbName
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				By("checking that cluster has condition set")

				Eventually(func() bool {
					return isPresentAndFalseWithReasonDeprecatedV1Beta1(key, instance, infrav1.LoadBalancerReadyV1Beta1Condition, infrav1.LoadBalancerFailedToOwnV1Beta1Reason) &&
						isPresentAndFalseWithReason(key, instance, infrav1.HetznerClusterLoadBalancerReadyCondition, infrav1.HetznerClusterLoadBalancerOwningFailedReason)
				}, timeout, time.Second).Should(BeTrue())
			})

			It("should work with capi.syself.com/allow-empty-control-plane-address annotation error condition", func() {
				instance.Annotations = make(map[string]string)
				instance.Annotations[infrav1.AllowEmptyControlPlaneAddressAnnotation] = "true"
				instance.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(false)
				instance.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{}
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					if err := testEnv.Get(ctx, key, instance); err != nil {
						return false
					}

					return isPresentAndFalseWithReasonDeprecatedV1Beta1(key, instance, infrav1.ControlPlaneEndpointSetV1Beta1Condition, infrav1.ControlPlaneEndpointNotSetV1Beta1Reason) &&
						isPresentAndFalseWithReason(key, instance, infrav1.HetznerClusterControlPlaneEndpointSetCondition, infrav1.HetznerClusterControlPlaneEndpointNotSetReason)
				}, timeout, time.Second).Should(BeTrue())
			})

			It("should work with capi.syself.com/allow-empty-control-plane-address annotation error condition custom port", func() {
				instance.Annotations = make(map[string]string)
				instance.Annotations[infrav1.AllowEmptyControlPlaneAddressAnnotation] = "true"
				instance.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(false)
				instance.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
					Host: "",
					Port: 1234,
				}
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					if err := testEnv.Get(ctx, key, instance); err != nil {
						return false
					}

					return isPresentAndFalseWithReasonDeprecatedV1Beta1(key, instance, infrav1.ControlPlaneEndpointSetV1Beta1Condition, infrav1.ControlPlaneEndpointNotSetV1Beta1Reason) &&
						isPresentAndFalseWithReason(key, instance, infrav1.HetznerClusterControlPlaneEndpointSetCondition, infrav1.HetznerClusterControlPlaneEndpointNotSetReason)
				}, timeout, time.Second).Should(BeTrue())
			})

			It("should work with capi.syself.com/allow-empty-control-plane-address annotation success condition", func() {
				instance.Annotations = make(map[string]string)
				instance.Annotations[infrav1.AllowEmptyControlPlaneAddressAnnotation] = "true"
				instance.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(false)
				instance.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
					Host: "localhost",
					Port: 6443,
				}
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					if err := testEnv.Get(ctx, key, instance); err != nil {
						return false
					}

					return isPresentAndTrueDeprecatedV1Beta1(key, instance, infrav1.ControlPlaneEndpointSetV1Beta1Condition) &&
						isPresentAndTrueWithReason(key, instance, infrav1.HetznerClusterControlPlaneEndpointSetCondition, infrav1.HetznerClusterControlPlaneEndpointSetReason)
				}, timeout, time.Second).Should(BeTrue())
			})

			It("should work with enabled load balancer success", func() {
				instance.Annotations = make(map[string]string)
				instance.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(true)
				instance.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
					Host: "localhost",
					Port: 6443,
				}
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					if err := testEnv.Get(ctx, key, instance); err != nil {
						return false
					}

					return isPresentAndTrueDeprecatedV1Beta1(key, instance, infrav1.ControlPlaneEndpointSetV1Beta1Condition) &&
						isPresentAndTrueWithReason(key, instance, infrav1.HetznerClusterControlPlaneEndpointSetCondition, infrav1.HetznerClusterControlPlaneEndpointSetReason)
				}, timeout, time.Second).Should(BeTrue())
			})

			It("should run the target cluster manager step while the load balancer waits to enable proxy protocol", func() {
				By("creating a load balancer whose kube-API service does not have proxy protocol yet")
				lb, err := hcloudClient.CreateLoadBalancer(ctx, hcloud.LoadBalancerCreateOpts{
					Name:             lbName,
					Algorithm:        &hcloud.LoadBalancerAlgorithm{Type: hcloud.LoadBalancerAlgorithmTypeLeastConnections},
					LoadBalancerType: &hcloud.LoadBalancerType{Name: "mytype"},
				})
				Expect(err).NotTo(HaveOccurred())

				Expect(hcloudClient.AddServiceToLoadBalancer(ctx, lb, hcloud.LoadBalancerAddServiceOpts{
					Protocol:        hcloud.LoadBalancerServiceProtocolTCP,
					ListenPort:      ptr.To(6443),
					DestinationPort: ptr.To(6443),
					Proxyprotocol:   ptr.To(false),
				})).To(Succeed())

				By("creating a control plane HCloudMachine without the proxy protocol annotation")
				// With no control plane machines the load balancer does not wait, because no API
				// server runs behind it. This machine makes it wait for the annotation.
				cpMachine := &infrav1.HCloudMachine{
					ObjectMeta: metav1.ObjectMeta{
						GenerateName: "control-plane-",
						Namespace:    namespace,
						Labels: map[string]string{
							clusterv1.ClusterNameLabel:         capiCluster.Name,
							clusterv1.MachineControlPlaneLabel: "",
						},
					},
					Spec: infrav1.HCloudMachineSpec{ImageName: "my-control-plane", Type: "cpx32"},
				}
				Expect(testEnv.Create(ctx, cpMachine)).To(Succeed())
				DeferCleanup(func() { Expect(testEnv.Cleanup(ctx, cpMachine)).To(Succeed()) })

				By("creating a HetznerCluster that enables proxy protocol on this load balancer")
				instance.Spec.ControlPlaneLoadBalancer.Name = &lbName
				instance.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol = ptr.To(true)
				instance.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{
					Host: "localhost",
					Port: 6443,
				}
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				By("checking that the load balancer step waits and asks for a requeue")
				Eventually(func() bool {
					return isPresentAndFalseWithReason(key, instance, infrav1.HetznerClusterLoadBalancerReadyCondition, infrav1.HetznerClusterLoadBalancerWaitingToActivateProxyProtocolReason)
				}, timeout, time.Second).Should(BeTrue())

				By("checking that the target cluster manager step ran anyway")
				// The target cluster manager step should set TargetClusterReady to False, because the
				// kubeconfig secret does not exist.
				Eventually(func() bool {
					return isPresentAndFalseWithReason(key, instance, infrav1.HetznerClusterTargetClusterReadyCondition, infrav1.HetznerClusterTargetClusterCreationFailedReason)
				}, timeout, time.Second).Should(BeTrue())
			})
		})

		Context("HetznerMachines belonging to the cluster", func() {
			var bootstrapSecret *corev1.Secret
			BeforeEach(func() {
				bootstrapSecret = getDefaultBootstrapSecret(namespace)
				Expect(testEnv.Create(ctx, bootstrapSecret)).To(Succeed())
			})

			AfterEach(func() {
				Expect(testEnv.Cleanup(ctx, bootstrapSecret)).To(Succeed())
			})

			It("sets owner references to those machines", func() {
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				By("creating hcloudmachine objects")

				machineCount := 3
				for i := 0; i < machineCount; i++ {
					Expect(createCapiAndHcloudMachines(ctx, testEnv, namespace, capiCluster.Name)).To(Succeed())
				}

				By("checking labels of HCloudMachine objects")

				Eventually(func() int {
					servers, err := hcloudClient.ListServers(ctx, hcloud.ServerListOpts{
						ListOpts: hcloud.ListOpts{
							LabelSelector: utils.LabelsToLabelSelector(map[string]string{instance.ClusterTagKey(): "owned"}),
						},
					})
					if err != nil {
						return -1
					}
					return len(servers)
				}, timeout).Should(Equal(machineCount))
			})
		})

		Context("Placement groups", func() {
			var bootstrapSecret *corev1.Secret

			BeforeEach(func() {
				// Create the bootstrap secret
				bootstrapSecret = getDefaultBootstrapSecret(namespace)
				Expect(testEnv.Create(ctx, bootstrapSecret)).To(Succeed())
			})

			AfterEach(func() {
				Expect(testEnv.Cleanup(ctx, bootstrapSecret)).To(Succeed())
			})

			DescribeTable("create and delete placement groups without error",
				func(placementGroups []infrav1.HCloudPlacementGroupSpec) {
					instance.Spec.HCloudPlacementGroups = placementGroups
					Expect(testEnv.Create(ctx, instance)).To(Succeed())

					Eventually(func() bool {
						return isPresentAndTrueDeprecatedV1Beta1(key, instance, infrav1.PlacementGroupsSyncedV1Beta1Condition) &&
							isPresentAndTrueWithReason(key, instance, infrav1.HetznerClusterPlacementGroupsSyncedCondition, infrav1.HetznerClusterPlacementGroupsSyncedReason)
					}, timeout).Should(BeTrue())

					By("checking for presence of HCloudPlacementGroup objects")

					Eventually(func() int {
						pgs, err := hcloudClient.ListPlacementGroups(ctx, hcloud.PlacementGroupListOpts{
							ListOpts: hcloud.ListOpts{
								LabelSelector: utils.LabelsToLabelSelector(map[string]string{instance.ClusterTagKey(): "owned"}),
							},
						})
						if err != nil {
							return -1
						}
						return len(pgs)
					}, timeout).Should(Equal(len(placementGroups)))
				},
				Entry("placement groups", []infrav1.HCloudPlacementGroupSpec{
					{
						Name: defaultPlacementGroupName,
						Type: "spread",
					},
					{
						Name: "md-0",
						Type: "spread",
					},
				}),
				Entry("no placement groups", []infrav1.HCloudPlacementGroupSpec{}),
			)

			Context("update placement groups", func() {
				BeforeEach(func() {
					Expect(testEnv.Create(ctx, instance)).To(Succeed())
				})

				DescribeTable("update placement groups",
					func(newPlacementGroupSpec []infrav1.HCloudPlacementGroupSpec) {
						ph, err := patch.NewHelper(instance, testEnv)
						Expect(err).ShouldNot(HaveOccurred())

						instance.Spec.HCloudPlacementGroups = newPlacementGroupSpec

						Eventually(func() error {
							return ph.Patch(ctx, instance, patch.WithStatusObservedGeneration{})
						}, timeout).Should(BeNil())

						Eventually(func() int {
							pgs, err := hcloudClient.ListPlacementGroups(ctx, hcloud.PlacementGroupListOpts{
								ListOpts: hcloud.ListOpts{
									LabelSelector: utils.LabelsToLabelSelector(map[string]string{instance.ClusterTagKey(): "owned"}),
								},
							})
							if err != nil {
								return -1
							}
							return len(pgs)
						}, timeout, time.Second).Should(Equal(len(newPlacementGroupSpec)))
					},
					Entry("one pg", []infrav1.HCloudPlacementGroupSpec{{Name: "md-0", Type: "spread"}}),
					Entry("no pgs", []infrav1.HCloudPlacementGroupSpec{}),
					Entry("three pgs", []infrav1.HCloudPlacementGroupSpec{
						{Name: "md-0", Type: "spread"},
						{Name: "md-1", Type: "spread"},
						{Name: "md-2", Type: "spread"},
					}),
				)
			})
		})

		Context("network", func() {
			var bootstrapSecret *corev1.Secret

			BeforeEach(func() {
				bootstrapSecret = getDefaultBootstrapSecret(namespace)
				Expect(testEnv.Create(ctx, bootstrapSecret)).To(Succeed())
			})

			AfterEach(func() {
				Expect(testEnv.Delete(ctx, bootstrapSecret)).To(Succeed())
			})

			It("creates a cluster with network and gets ready", func() {
				Expect(testEnv.Create(ctx, instance)).To(Succeed())

				Eventually(func() bool {
					return isPresentAndTrueDeprecatedV1Beta1(key, instance, infrav1.NetworkReadyV1Beta1Condition) &&
						isPresentAndTrueWithReason(key, instance, infrav1.HetznerClusterNetworkReadyCondition, string(infrav1.HetznerClusterNetworkReadyReason))
				}, timeout).Should(BeTrue())
			},
			)
		})
	})
})

func createCapiAndHcloudMachines(ctx context.Context, env *helpers.TestEnvironment, namespace, clusterName string) error {
	hcloudMachineName := utils.GenerateName(nil, "hcloud-machine")
	capiMachine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "capi-machine-",
			Namespace:    namespace,
			Finalizers:   []string{clusterv1.MachineFinalizer},
			Labels: map[string]string{
				clusterv1.ClusterNameLabel: clusterName,
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: clusterName,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: "infrastructure.cluster.x-k8s.io",
				Kind:     "HCloudMachine",
				Name:     hcloudMachineName,
			},
			FailureDomain: defaultFailureDomain,
			Bootstrap: clusterv1.Bootstrap{
				DataSecretName: ptr.To("bootstrap-secret"),
			},
		},
	}
	if err := env.Create(ctx, capiMachine); err != nil {
		return err
	}

	hcloudMachine := &infrav1.HCloudMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hcloudMachineName,
			Namespace: namespace,
			Labels:    map[string]string{clusterv1.ClusterNameLabel: clusterName},
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: clusterv1.GroupVersion.String(),
					Kind:       "Machine",
					Name:       capiMachine.Name,
					UID:        capiMachine.UID,
				},
			},
		},
		Spec: infrav1.HCloudMachineSpec{
			ImageName: "my-control-plane",
			Type:      "cpx32",
		},
	}
	return env.Create(ctx, hcloudMachine)
}

var _ = Describe("Hetzner secret", func() {
	var (
		testNs         *corev1.Namespace
		hetznerCluster *infrav1.HetznerCluster
		capiCluster    *clusterv1.Cluster

		hetznerSecret *corev1.Secret

		key                client.ObjectKey
		hetznerClusterName string
	)

	BeforeEach(func() {
		var err error
		var finish func()
		testNs, finish, err = testEnv.ResetAndCreateNamespace(ctx, "hetzner-secret")
		defer finish()
		Expect(err).NotTo(HaveOccurred())

		hetznerClusterName = utils.GenerateName(nil, "hetzner-cluster-test")
		capiCluster = &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test1-",
				Namespace:    testNs.Name,
				Finalizers:   []string{clusterv1.ClusterFinalizer},
			},
			Spec: clusterv1.ClusterSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group,
					Kind:     "HetznerCluster",
					Name:     hetznerClusterName,
				},
			},
		}
		Expect(testEnv.Create(ctx, capiCluster)).To(Succeed())

		hetznerCluster = &infrav1.HetznerCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hetznerClusterName,
				Namespace: testNs.Name,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: clusterv1.GroupVersion.String(),
						Kind:       "Cluster",
						Name:       capiCluster.Name,
						UID:        capiCluster.UID,
					},
				},
			},
			Spec: getDefaultHetznerClusterSpec(),
		}
		Expect(testEnv.Create(ctx, hetznerCluster)).To(Succeed())

		key = client.ObjectKey{Namespace: hetznerCluster.Namespace, Name: hetznerCluster.Name}
	})

	AfterEach(func() {
		Expect(testEnv.Cleanup(ctx, hetznerCluster, capiCluster, hetznerSecret)).To(Succeed())
	})

	DescribeTable("test different hetzner secret",
		func(secretFunc func() *corev1.Secret, expectedV1Beta1Reason string, expectedReason string) {
			hetznerSecret = secretFunc()
			Expect(testEnv.Create(ctx, hetznerSecret)).To(Succeed())

			Eventually(func() bool {
				return isPresentAndFalseWithReasonDeprecatedV1Beta1(key, hetznerCluster, infrav1.HCloudTokenAvailableV1Beta1Condition, expectedV1Beta1Reason) &&
					isPresentAndFalseWithReason(key, hetznerCluster, infrav1.HCloudTokenAvailableCondition, expectedReason)
			}, timeout, time.Second).Should(BeTrue())
			Expect(testEnv.Cleanup(ctx, hetznerSecret)).To(Succeed())
		},
		Entry("no Hetzner secret/wrong reference", func() *corev1.Secret {
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "wrong-name",
					Namespace: testNs.Name,
				},
				Data: map[string][]byte{
					"hcloud": []byte("my-token"),
				},
			}
		}, infrav1.HetznerSecretUnreachableV1Beta1Reason, infrav1.HCloudTokenSecretUnreachableReason),
		Entry("empty hcloud token", func() *corev1.Secret {
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hetzner-secret",
					Namespace: testNs.Name,
				},
				Data: map[string][]byte{
					"hcloud": []byte(""),
				},
			}
		}, infrav1.HCloudCredentialsInvalidV1Beta1Reason, infrav1.HCloudTokenInvalidReason),
		Entry("wrong key in secret", func() *corev1.Secret {
			return &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hetzner-secret",
					Namespace: testNs.Name,
				},
				Data: map[string][]byte{
					"wrongkey": []byte("my-token"),
				},
			}
		}, infrav1.HCloudCredentialsInvalidV1Beta1Reason, infrav1.HCloudTokenInvalidReason),
	)
})

var _ = Describe("Hetzner secret watch with a non-empty watch filter", func() {
	It("reconciles Secret creation and credential rotation without a watch-filter label on the Secret", func() {
		const watchFilterValue = "hetznercluster-secret-watch-filter-test"

		// Move the suite's shared reconcilers to an unused namespace, so that only
		// the manager configured below handles this test's objects.
		_, finish, err := testEnv.ResetAndCreateNamespace(ctx, "watch-filter-unused")
		defer finish()
		Expect(err).NotTo(HaveOccurred())
		testNs := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "watch-filter-secret-"}}
		Expect(testEnv.Create(ctx, testNs)).To(Succeed())

		// Prevent retries from masking whether Secret events trigger reconciliation.
		originalSecretErrorRetryDelay := secretErrorRetryDelay
		secretErrorRetryDelay = time.Hour
		DeferCleanup(func() { secretErrorRetryDelay = originalSecretErrorRetryDelay })

		mgr, err := ctrl.NewManager(testEnv.Config, ctrl.Options{
			Scheme: testEnv.GetScheme(),
			Cache: cache.Options{
				DefaultNamespaces: map[string]cache.Config{testNs.Name: {}},
				ByObject:          secretutil.AddSecretSelector(),
			},
			Metrics: metricsserver.Options{BindAddress: "0"},
		})
		Expect(err).NotTo(HaveOccurred())
		filteredReconciler := &HetznerClusterReconciler{
			Client:              mgr.GetClient(),
			APIReader:           mgr.GetAPIReader(),
			WatchFilterValue:    watchFilterValue,
			Namespace:           testNs.Name,
			HCloudClientFactory: testEnv.HCloudClientFactory,
		}
		Expect(filteredReconciler.SetupWithManager(ctx, mgr, controller.Options{
			SkipNameValidation: ptr.To(true),
			// Prevent error retries from masking the Secret event.
			RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Hour, time.Hour),
		})).To(Succeed())

		hetznerSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "hetzner-secret",
				Namespace: testNs.Name,
			},
		}

		hetznerClusterName := utils.GenerateName(nil, "hetzner-cluster-test")
		capiCluster := &clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test1-",
				Namespace:    testNs.Name,
				Finalizers:   []string{clusterv1.ClusterFinalizer},
			},
			Spec: clusterv1.ClusterSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group,
					Kind:     "HetznerCluster",
					Name:     hetznerClusterName,
				},
			},
		}
		Expect(testEnv.Create(ctx, capiCluster)).To(Succeed())

		hetznerCluster := &infrav1.HetznerCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      hetznerClusterName,
				Namespace: testNs.Name,
				Labels:    map[string]string{clusterv1.WatchLabel: watchFilterValue},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: clusterv1.GroupVersion.String(),
						Kind:       "Cluster",
						Name:       capiCluster.Name,
						UID:        capiCluster.UID,
					},
				},
			},
			Spec: getDefaultHetznerClusterSpec(),
		}
		Expect(testEnv.Create(ctx, hetznerCluster)).To(Succeed())
		DeferCleanup(func() {
			Expect(testEnv.Cleanup(ctx, hetznerCluster, capiCluster, hetznerSecret)).To(Succeed())
		})
		managerCtx, cancelManager := context.WithCancel(ctx)
		managerDone := make(chan error, 1)
		go func() { managerDone <- mgr.Start(managerCtx) }()
		DeferCleanup(func() {
			cancelManager()
			Eventually(managerDone, timeout).Should(Receive(Succeed()))
		})
		key := client.ObjectKeyFromObject(hetznerCluster)

		By("establishing a stable baseline failure from the missing Secret, via the HetznerCluster's own (labelled) create event")
		Eventually(func() bool {
			return isPresentAndFalseWithReason(key, hetznerCluster, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudTokenSecretUnreachableReason)
		}, timeout, interval).Should(BeTrue())

		By("creating the Secret without ever adding the watch-filter label")
		// Add the label normally applied by AcquireSecret so the filtered cache can observe this
		// event; retries are disabled, so no reconcile can add it first.
		hetznerSecret.Labels = map[string]string{secretutil.LabelEnvironmentName: secretutil.LabelEnvironmentValue}
		hetznerSecret.Data = map[string][]byte{"hcloud": []byte("")}
		Expect(testEnv.Create(ctx, hetznerSecret)).To(Succeed())

		By("expecting the HetznerCluster to be reconciled again as a result of that Secret event")
		Eventually(func() bool {
			return isPresentAndFalseWithReason(key, hetznerCluster, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudTokenInvalidReason)
		}, timeout, interval).Should(BeTrue())

		By("updating the credential data on the existing Secret")
		Expect(testEnv.Get(ctx, client.ObjectKeyFromObject(hetznerSecret), hetznerSecret)).To(Succeed())
		hetznerSecret.Data["hcloud"] = []byte("rotated-token")
		Expect(testEnv.Update(ctx, hetznerSecret)).To(Succeed())

		By("reconciling the rotated credentials before the error retry is due")
		Eventually(func() bool {
			return isPresentAndTrueWithReason(key, hetznerCluster, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudTokenAvailableReason)
		}, timeout, interval).Should(BeTrue())
	})
})

var _ = Describe("HetznerCluster validation", func() {
	var (
		hetznerCluster *infrav1.HetznerCluster
		testNs         *corev1.Namespace
	)
	BeforeEach(func() {
		var err error
		var finish func()
		testNs, finish, err = testEnv.ResetAndCreateNamespace(ctx, "hcloudmachine-validation")
		defer finish()
		Expect(err).NotTo(HaveOccurred())
	})
	AfterEach(func() {
		Expect(testEnv.Cleanup(ctx, testNs, hetznerCluster)).To(Succeed())
	})

	Context("validate create", func() {
		BeforeEach(func() {
			hetznerCluster = &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hcloud-validation-machine",
					Namespace: testNs.Name,
				},
				Spec: getDefaultHetznerClusterSpec(),
			}
		})

		It("should succeed with valid spec", func() {
			Expect(testEnv.Create(ctx, hetznerCluster)).To(Succeed())
		})

		It("should succeed with capi.syself.com/allow-empty-control-plane-address annotation", func() {
			hetznerCluster.Annotations = make(map[string]string)
			hetznerCluster.Annotations[infrav1.AllowEmptyControlPlaneAddressAnnotation] = "true"
			hetznerCluster.Spec.ControlPlaneRegions = []infrav1.Region{}
			hetznerCluster.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(false)
			hetznerCluster.Spec.ControlPlaneEndpoint.Port = 443
			hetznerCluster.Spec.ControlPlaneEndpoint.Host = "localhost"
			Expect(testEnv.Create(ctx, hetznerCluster)).To(Succeed())
		})

		It("should succeed with capi.syself.com/allow-empty-control-plane-address annotation empty host", func() {
			hetznerCluster.Annotations = make(map[string]string)
			hetznerCluster.Annotations[infrav1.AllowEmptyControlPlaneAddressAnnotation] = "true"
			hetznerCluster.Spec.ControlPlaneRegions = []infrav1.Region{}
			hetznerCluster.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(false)
			hetznerCluster.Spec.ControlPlaneEndpoint.Port = 443
			hetznerCluster.Spec.ControlPlaneEndpoint.Host = ""
			Expect(testEnv.Create(ctx, hetznerCluster)).To(Succeed())
		})

		It("should succeed with capi.syself.com/allow-empty-control-plane-address annotation empty ControlPlaneEndpoint", func() {
			hetznerCluster.Annotations = make(map[string]string)
			hetznerCluster.Annotations[infrav1.AllowEmptyControlPlaneAddressAnnotation] = "true"
			hetznerCluster.Spec.ControlPlaneRegions = []infrav1.Region{}
			hetznerCluster.Spec.ControlPlaneLoadBalancer.Enabled = ptr.To(false)
			hetznerCluster.Spec.ControlPlaneEndpoint = infrav1.APIEndpoint{}
			Expect(testEnv.Create(ctx, hetznerCluster)).To(Succeed())
		})

		It("should fail without a wrong controlPlaneRegion name", func() {
			hetznerCluster.Spec.ControlPlaneRegions = append(hetznerCluster.Spec.ControlPlaneRegions, infrav1.Region("wrong-region"))
			Expect(testEnv.Create(ctx, hetznerCluster)).ToNot(Succeed())
		})

		It("should fail with an SSHKey without name", func() {
			hetznerCluster.Spec.SSHKeys.HCloud = append(hetznerCluster.Spec.SSHKeys.HCloud, infrav1.SSHKey{})
			Expect(testEnv.Create(ctx, hetznerCluster)).ToNot(Succeed())
		})

		It("should fail with an empty controlPlaneLoadBalancer region", func() {
			hetznerCluster.Spec.ControlPlaneLoadBalancer.Region = ""
			Expect(testEnv.Create(ctx, hetznerCluster)).ToNot(Succeed())
		})

		It("should fail with an empty placementGroup name", func() {
			hetznerCluster.Spec.HCloudPlacementGroups = append(hetznerCluster.Spec.HCloudPlacementGroups, infrav1.HCloudPlacementGroupSpec{})
			Expect(testEnv.Create(ctx, hetznerCluster)).ToNot(Succeed())
		})

		It("should fail with a wrong placementGroup type", func() {
			hetznerCluster.Spec.HCloudPlacementGroups = append(hetznerCluster.Spec.HCloudPlacementGroups, infrav1.HCloudPlacementGroupSpec{
				Name: "newName",
				Type: "wrong-type",
			})
			Expect(testEnv.Create(ctx, hetznerCluster)).ToNot(Succeed())
		})
	})
})

var _ = Describe("HetznerCluster stored without controlPlaneLoadBalancer and hcloudNetwork", func() {
	It("accepts a v1beta2 patch", func() {
		testNs, finish, err := testEnv.ResetAndCreateNamespace(ctx, "hetznercluster-without-blocks")
		finish()
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			Expect(testEnv.Cleanup(ctx, testNs)).To(Succeed())
		}()

		// The typed v1beta1 client always sends both blocks, so the object is created as unstructured.
		v1beta1Cluster := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1",
			"kind":       "HetznerCluster",
			"metadata": map[string]interface{}{
				"name":        "without-blocks",
				"namespace":   testNs.Name,
				"annotations": map[string]interface{}{infrav1.AllowEmptyControlPlaneAddressAnnotation: "true"},
			},
			"spec": map[string]interface{}{
				"controlPlaneRegions": []interface{}{"fsn1"},
				"sshKeys":             map[string]interface{}{},
				"hetznerSecretRef": map[string]interface{}{
					"name": "hetzner-secret",
					"key":  map[string]interface{}{"hcloudToken": "hcloud"},
				},
			},
		}}
		Expect(testEnv.Create(ctx, v1beta1Cluster)).To(Succeed())

		hetznerCluster := &infrav1.HetznerCluster{}
		key := client.ObjectKey{Namespace: testNs.Name, Name: "without-blocks"}
		Eventually(func() error {
			return testEnv.Get(ctx, key, hetznerCluster)
		}, timeout).Should(Succeed())

		patchBase := client.MergeFrom(hetznerCluster.DeepCopy())
		hetznerCluster.Finalizers = append(hetznerCluster.Finalizers, "test.syself.com/finalizer")
		Expect(testEnv.Patch(ctx, hetznerCluster, patchBase)).To(Succeed())

		patchBase = client.MergeFrom(hetznerCluster.DeepCopy())
		hetznerCluster.Finalizers = nil
		Expect(testEnv.Patch(ctx, hetznerCluster, patchBase)).To(Succeed())
	})
})

var _ = Describe("reconcileRateLimit", func() {
	var hetznerCluster *infrav1.HetznerCluster
	BeforeEach(func() {
		hetznerCluster = &infrav1.HetznerCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rate-limit-cluster",
				Namespace: "default",
			},
			Spec: getDefaultHetznerClusterSpec(),
		}
	})

	It("returns wait==false if rate limit condition is present but not exceeded", func() {
		conditions.Set(hetznerCluster, metav1.Condition{
			Type:               infrav1.HCloudRateLimitExceededCondition,
			Status:             metav1.ConditionFalse,
			Reason:             "NotExceeded",
			LastTransitionTime: metav1.Now(),
		})
		Expect(reconcileRateLimit(hetznerCluster, testEnv.RateLimitWaitTime)).To(BeFalse())
		Expect(conditions.IsFalse(hetznerCluster, infrav1.HCloudRateLimitExceededCondition)).To(BeTrue())
		Expect(deprecatedv1beta1conditions.Get(hetznerCluster, infrav1.HetznerAPIReachableV1Beta1Condition)).To(BeNil())
	})

	It("returns wait==false if rate limit condition is not set", func() {
		Expect(reconcileRateLimit(hetznerCluster, testEnv.RateLimitWaitTime)).To(BeFalse())
		Expect(conditions.Has(hetznerCluster, infrav1.HCloudRateLimitExceededCondition)).To(BeFalse())
		Expect(deprecatedv1beta1conditions.Get(hetznerCluster, infrav1.HetznerAPIReachableV1Beta1Condition)).To(BeNil())
	})

	It("returns wait==true if HCloudRateLimitExceeded condition is True and time is not over", func() {
		deprecatedv1beta1conditions.MarkFalse(hetznerCluster, infrav1.HetznerAPIReachableV1Beta1Condition, infrav1.RateLimitExceededV1Beta1Reason, clusterv1.ConditionSeverityWarning, "")
		conditions.Set(hetznerCluster, metav1.Condition{
			Type:               infrav1.HCloudRateLimitExceededCondition,
			Status:             metav1.ConditionTrue,
			Reason:             infrav1.HCloudRateLimitExceededReason,
			LastTransitionTime: metav1.Now(),
		})
		Expect(reconcileRateLimit(hetznerCluster, testEnv.RateLimitWaitTime)).To(BeTrue())
		rateLimitCond := conditions.Get(hetznerCluster, infrav1.HCloudRateLimitExceededCondition)
		Expect(rateLimitCond).NotTo(BeNil())
		Expect(rateLimitCond.Status).To(Equal(metav1.ConditionTrue))
		Expect(rateLimitCond.Reason).To(Equal(infrav1.HCloudRateLimitExceededReason))
		Expect(deprecatedv1beta1conditions.IsFalse(hetznerCluster, infrav1.HetznerAPIReachableV1Beta1Condition)).To(BeTrue())
	})

	It("removes HCloudRateLimitExceeded condition and returns wait==false when wait time is over", func() {
		deprecatedv1beta1conditions.MarkFalse(hetznerCluster, infrav1.HetznerAPIReachableV1Beta1Condition, infrav1.RateLimitExceededV1Beta1Reason, clusterv1.ConditionSeverityWarning, "")
		conditions.Set(hetznerCluster, metav1.Condition{
			Type:               infrav1.HCloudRateLimitExceededCondition,
			Status:             metav1.ConditionTrue,
			Reason:             infrav1.HCloudRateLimitExceededReason,
			LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		})
		Expect(reconcileRateLimit(hetznerCluster, testEnv.RateLimitWaitTime)).To(BeFalse())
		// Condition must be deleted (not just set to False) so the next API call
		// determines the real rate-limit status instead of assuming it is gone.
		Expect(conditions.Has(hetznerCluster, infrav1.HCloudRateLimitExceededCondition)).To(BeFalse())
		Expect(deprecatedv1beta1conditions.IsTrue(hetznerCluster, infrav1.HetznerAPIReachableV1Beta1Condition)).To(BeTrue())
	})
})

func TestSetControlPlaneEndpoint(t *testing.T) {
	t.Run("return false and don't make changes to ControlPlaneEndpoint if load balancer is not enabled and ControlPlaneEndpoint is nil", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(false),
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint != (infrav1.APIEndpoint{}) {
			t.Fatalf("ControlPlaneEndpoint must be nil")
		}

		if isHetznerClusterProvisioned(hetznerCluster) != false {
			t.Fatal("return value should be false")
		}
	})

	t.Run("return true and don't make changes to ControlPlaneEndpoint if load balancer is not enabled and ControlPlaneEndpoint is not nil", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(false),
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{
					Host: "xyz",
					Port: 1234,
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint == (infrav1.APIEndpoint{}) {
			t.Fatalf("ControlPlaneEndpoint must not be nil")
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint.Host != "xyz" {
			t.Fatalf("Wrong input for host. Got: %s, Want: 'xyz'", hetznerCluster.Spec.ControlPlaneEndpoint.Host)
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint.Port != 1234 {
			t.Fatalf("Value of Port should not change. Got: %d, Want: 1234", hetznerCluster.Spec.ControlPlaneEndpoint.Port)
		}

		if isHetznerClusterProvisioned(hetznerCluster) != true {
			t.Fatalf("return value should be true")
		}
	})

	t.Run("return false if load balancer is enabled and IPv4 is empty. ControlPlaneEndpoint should not change", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(true),
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{},
			},
			Status: infrav1.HetznerClusterStatus{
				ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{
					IPv4: "",
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint != (infrav1.APIEndpoint{}) {
			t.Fatalf("ControlPlaneEndpoint should not change. It should remain nil")
		}

		if isHetznerClusterProvisioned(hetznerCluster) != false {
			t.Fatalf("return value should be false")
		}

		if !deprecatedv1beta1conditions.Has(hetznerCluster, infrav1.ControlPlaneEndpointSetV1Beta1Condition) {
			t.Fatalf("ControlPlaneEndpointSetCondition should exist")
		}

		condition := deprecatedv1beta1conditions.Get(hetznerCluster, infrav1.ControlPlaneEndpointSetV1Beta1Condition)
		if condition.Status != corev1.ConditionFalse {
			t.Fatalf("condition status should be false")
		}

		if !conditions.IsFalse(hetznerCluster, infrav1.HetznerClusterControlPlaneEndpointSetCondition) ||
			conditions.GetReason(hetznerCluster, infrav1.HetznerClusterControlPlaneEndpointSetCondition) != infrav1.HetznerClusterControlPlaneEndpointNotSetReason {
			t.Fatalf("ControlPlaneEndpointSet should be False with reason %s", infrav1.HetznerClusterControlPlaneEndpointNotSetReason)
		}
	})

	t.Run("does not panic if load balancer is enabled but Status.ControlPlaneLoadBalancer itself is nil (load balancer not reconciled yet)", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(true),
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint.Host != "" || hetznerCluster.Spec.ControlPlaneEndpoint.Port != 0 {
			t.Fatalf("ControlPlaneEndpoint should not be set when the load balancer is not reconciled yet")
		}
	})

	t.Run("return true if load balancer is enabled, IPv4 is not nil, and ControlPlaneEndpoint is nil. Values of ControlPlaneEndpoint.Host and ControlPlaneEndpoint.Port will get updated", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(true),
					Port:    11,
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{},
			},
			Status: infrav1.HetznerClusterStatus{
				ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{
					IPv4: "xyz",
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4 != "xyz" {
			t.Fatalf("Wrong input for hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4. Got: %s, Want: 'xyz'", hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4)
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint == (infrav1.APIEndpoint{}) {
			t.Fatal("Value of ControlPlaneEndpoint should have been changed. It should not remain nil")
		}

		// Values of hetznerCluster.Spec.ControlPlaneEndpoint.Host and hetznerCluster.Spec.ControlPlaneEndpoint.Port should change after execution of the function SetControlPlaneEndpoint()
		// They should be the same as hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4 for Host (Spec.ControlPlaneEndpoint.Host) and hetznerCluster.Spec.ControlPlaneLoadBalancer.Port for Port (Spec.ControlPlaneEndpoint.Port)
		if hetznerCluster.Spec.ControlPlaneEndpoint.Host != hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4 {
			t.Fatalf("Wrong value for Host set. Got: %s, Want: %s", hetznerCluster.Spec.ControlPlaneEndpoint.Host, hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4)
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint.Port != hetznerCluster.Spec.ControlPlaneLoadBalancer.Port {
			t.Fatalf("Wrong value for Port set. Got: %d, Want: %d", hetznerCluster.Spec.ControlPlaneEndpoint.Port, hetznerCluster.Spec.ControlPlaneLoadBalancer.Port)
		}

		if isHetznerClusterProvisioned(hetznerCluster) != true {
			t.Fatalf("return value should be true")
		}
	})

	t.Run("return true if load balancer is enabled and IPv4 is not nil, ControlPlaneEndpoint.Host is an empty string and ControlPlaneEndpoint.Port is 0. Values of ControlPlaneEndpoint.Host and ControlPlaneEndpoint.Port should update", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(true),
					Port:    21,
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{
					Host: "",
					Port: 0,
				},
			},
			Status: infrav1.HetznerClusterStatus{
				ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{
					IPv4: "xyz",
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint.Host != hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4 {
			t.Fatalf("Wrong value for Host set. Got: %s, Want: %s", hetznerCluster.Spec.ControlPlaneEndpoint.Host, hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4)
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint.Port != hetznerCluster.Spec.ControlPlaneLoadBalancer.Port {
			t.Fatalf("Wrong value for Port set. Got: %d, Want: %d", hetznerCluster.Spec.ControlPlaneEndpoint.Port, hetznerCluster.Spec.ControlPlaneLoadBalancer.Port)
		}

		if isHetznerClusterProvisioned(hetznerCluster) != true {
			t.Fatalf("return value should be true")
		}
	})

	t.Run("return true if load balancer is enabled and IPv4 is not nil, ControlPlaneEndpoint.Host is 'xyz' and ControlPlaneEndpoint.Port is 0. Value of ControlPlaneEndpoint.Host will not change and ControlPlaneEndpoint.Port should update", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(true),
					Port:    21,
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{
					Host: "xyz",
					Port: 0,
				},
			},
			Status: infrav1.HetznerClusterStatus{
				ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{
					IPv4: "xyz",
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint.Host != "xyz" {
			t.Fatalf("Wrong value for Host set. Got: %s, Want: 'xyz'", hetznerCluster.Spec.ControlPlaneEndpoint.Host)
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint.Port != hetznerCluster.Spec.ControlPlaneLoadBalancer.Port {
			t.Fatalf("Wrong value for Port set. Got: %d, Want: %d", hetznerCluster.Spec.ControlPlaneEndpoint.Port, hetznerCluster.Spec.ControlPlaneLoadBalancer.Port)
		}

		if isHetznerClusterProvisioned(hetznerCluster) != true {
			t.Fatalf("return value should be true")
		}
	})

	t.Run("return true if load balancer is enabled and IPv4 is not nil, ControlPlaneEndpoint.Host is an empty string and ControlPlaneEndpoint.Port is 21. Value of ControlPlaneEndpoint.Host will change and ControlPlaneEndpoint.Port should remain same", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(true),
					Port:    21,
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{
					Host: "",
					Port: 21,
				},
			},
			Status: infrav1.HetznerClusterStatus{
				ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{
					IPv4: "xyz",
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint.Host != hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4 {
			t.Fatalf("Wrong value for Host set. Got: %s, Want: %s", hetznerCluster.Spec.ControlPlaneEndpoint.Host, hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4)
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint.Port != 21 {
			t.Fatalf("Wrong value for Port set. Got: %d, Want: 21", hetznerCluster.Spec.ControlPlaneEndpoint.Port)
		}

		if isHetznerClusterProvisioned(hetznerCluster) != true {
			t.Fatalf("return value should be true")
		}
	})

	t.Run("return true if load balancer is enabled and IPv4 is not nil, ControlPlaneEndpoint.Host is 'xyz' and ControlPlaneEndpoint.Port is 21. Value of ControlPlaneEndpoint.Host and ControlPlaneEndpoint.Port should remain unchanged", func(t *testing.T) {
		hetznerCluster := &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
					Enabled: ptr.To(true),
					Port:    21,
				},
				ControlPlaneEndpoint: infrav1.APIEndpoint{
					Host: "xyz",
					Port: 21,
				},
			},
			Status: infrav1.HetznerClusterStatus{
				ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{
					IPv4: "xyz",
				},
			},
		}

		processControlPlaneEndpoint(hetznerCluster, nil)

		if hetznerCluster.Spec.ControlPlaneEndpoint.Host != "xyz" {
			t.Fatalf("Wrong value for Host set. Got: %s, Want: 'xyz'", hetznerCluster.Spec.ControlPlaneEndpoint.Host)
		}

		if hetznerCluster.Spec.ControlPlaneEndpoint.Port != 21 {
			t.Fatalf("Wrong value for Port set. Got: %d, Want: 21", hetznerCluster.Spec.ControlPlaneEndpoint.Port)
		}

		if isHetznerClusterProvisioned(hetznerCluster) != true {
			t.Fatalf("return value should be true")
		}
	})
}

func TestSetControlPlaneEndpointPublicInterface(t *testing.T) {
	const lbIPv4 = "203.0.113.10"

	tests := []struct {
		name            string
		publicInterface bool
		endpoint        infrav1.APIEndpoint
		wantEndpoint    infrav1.APIEndpoint
		wantSet         bool
	}{
		{
			name:            "public interface on, host empty: use the public IPv4",
			publicInterface: true,
			wantEndpoint:    infrav1.APIEndpoint{Host: lbIPv4, Port: 6443},
			wantSet:         true,
		},
		{
			name:         "public interface off, host empty: do not use the public IPv4",
			wantEndpoint: infrav1.APIEndpoint{},
		},
		{
			name:         "public interface off, host set: keep the host and fill the port",
			endpoint:     infrav1.APIEndpoint{Host: "10.0.0.2"},
			wantEndpoint: infrav1.APIEndpoint{Host: "10.0.0.2", Port: 6443},
			wantSet:      true,
		},
		{
			name:         "public interface off, host and port set: keep both",
			endpoint:     infrav1.APIEndpoint{Host: "10.0.0.2", Port: 443},
			wantEndpoint: infrav1.APIEndpoint{Host: "10.0.0.2", Port: 443},
			wantSet:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hetznerCluster := &infrav1.HetznerCluster{
				Spec: infrav1.HetznerClusterSpec{
					ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{Enabled: ptr.To(true), Port: 6443},
					ControlPlaneEndpoint:     tt.endpoint,
				},
				Status: infrav1.HetznerClusterStatus{
					ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{IPv4: lbIPv4},
				},
			}
			lb := &hcloud.LoadBalancer{Name: "my-lb", PublicNet: hcloud.LoadBalancerPublicNet{Enabled: tt.publicInterface}}

			processControlPlaneEndpoint(hetznerCluster, lb)

			require.Equal(t, tt.wantEndpoint, hetznerCluster.Spec.ControlPlaneEndpoint)
			require.Equal(t, tt.wantSet, isHetznerClusterProvisioned(hetznerCluster))
			require.Equal(t, lbIPv4, hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4)

			condition := conditions.Get(hetznerCluster, infrav1.HetznerClusterControlPlaneEndpointSetCondition)
			require.NotNil(t, condition)
			v1beta1Condition := deprecatedv1beta1conditions.Get(hetznerCluster, infrav1.ControlPlaneEndpointSetV1Beta1Condition)
			require.NotNil(t, v1beta1Condition)
			if tt.wantSet {
				require.Equal(t, metav1.ConditionTrue, condition.Status)
				require.Equal(t, corev1.ConditionTrue, v1beta1Condition.Status)
				return
			}
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, infrav1.HetznerClusterControlPlaneEndpointNotSetReason, condition.Reason)
			require.Contains(t, condition.Message, `load balancer "my-lb" has its public interface turned off`)
			require.Equal(t, corev1.ConditionFalse, v1beta1Condition.Status)
			require.Equal(t, condition.Message, v1beta1Condition.Message)
		})
	}
}

// lockedLoadBalancerClient fails to delete load balancers while locked is true.
type lockedLoadBalancerClient struct {
	hcloudclient.Client
	locked bool
}

func (c *lockedLoadBalancerClient) NewClient(string) hcloudclient.Client { return c }

func (c *lockedLoadBalancerClient) DeleteLoadBalancer(ctx context.Context, id int64) error {
	if c.locked {
		return hcloud.Error{Code: hcloud.ErrorCodeLocked, Message: "load balancer is locked"}
	}
	return c.Client.DeleteLoadBalancer(ctx, id)
}

func TestReconcileDeleteKeepsSecretsUntilHCloudResourcesAreDeleted(t *testing.T) {
	for _, tt := range []struct {
		name      string
		rescueRef string
	}{
		{name: "separate rescue secret", rescueRef: "rescue-ssh-secret"},
		{name: "rescue secret is the Hetzner secret", rescueRef: "hetzner-secret"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()

			scheme := runtime.NewScheme()
			utilruntime.Must(corev1.AddToScheme(scheme))
			utilruntime.Must(infrav1.AddToScheme(scheme))
			utilruntime.Must(clusterv1.AddToScheme(scheme))

			hcloudClient := &lockedLoadBalancerClient{Client: fakehcloud.NewHCloudClientFactory().NewClient(""), locked: true}
			lb, err := hcloudClient.CreateLoadBalancer(ctx, hcloud.LoadBalancerCreateOpts{
				Name:      "lb",
				Algorithm: &hcloud.LoadBalancerAlgorithm{Type: hcloud.LoadBalancerAlgorithmTypeRoundRobin},
			})
			require.NoError(t, err)
			network, err := hcloudClient.CreateNetwork(ctx, hcloud.NetworkCreateOpts{Name: "network"})
			require.NoError(t, err)

			cluster := &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster", Namespace: "default", UID: "cluster-uid"},
				Spec: clusterv1.ClusterSpec{InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group, Kind: "HetznerCluster", Name: "cluster",
				}},
			}
			hetznerCluster := &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:       "cluster",
					Namespace:  "default",
					Finalizers: []string{infrav1.HetznerClusterFinalizer},
					OwnerReferences: []metav1.OwnerReference{{
						APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: "cluster", UID: "cluster-uid",
					}},
				},
				Spec: helpers.GetDefaultHetznerClusterSpec(),
				Status: infrav1.HetznerClusterStatus{
					ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{ID: lb.ID},
					Network:                  &infrav1.NetworkStatus{ID: network.ID},
				},
			}
			hetznerCluster.Spec.SSHKeys.RescueSecretRef.Name = tt.rescueRef

			hetznerSecret := getDefaultHetznerSecret("default")
			hetznerSecret.Finalizers = []string{secretutil.SecretFinalizer}
			secrets := []*corev1.Secret{hetznerSecret}
			if tt.rescueRef != hetznerSecret.Name {
				secrets = append(secrets, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
					Name: tt.rescueRef, Namespace: "default", Finalizers: []string{secretutil.SecretFinalizer},
				}})
			}

			builder := fakeclient.NewClientBuilder().WithScheme(scheme).
				WithObjects(cluster, hetznerCluster).WithStatusSubresource(hetznerCluster).
				WithInterceptorFuncs(interceptor.Funcs{
					// Like the client of the manager, set the kind of objects that are read.
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if err := c.Get(ctx, key, obj, opts...); err != nil {
							return err
						}
						gvk, err := c.GroupVersionKindFor(obj)
						if err != nil {
							return err
						}
						obj.GetObjectKind().SetGroupVersionKind(gvk)
						return nil
					},
				})
			for _, secret := range secrets {
				builder = builder.WithObjects(secret)
			}
			c := builder.Build()

			// Everything is deleted at once, as "kubectl delete namespace" does.
			require.NoError(t, c.Delete(ctx, hetznerCluster))
			for _, secret := range secrets {
				require.NoError(t, c.Delete(ctx, secret))
			}

			r := &HetznerClusterReconciler{Client: c, APIReader: c, HCloudClientFactory: hcloudClient, EventRecorder: record.NewFakeRecorder(10)}
			req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hetznerCluster)}

			_, err = r.Reconcile(ctx, req)
			require.ErrorContains(t, err, "load balancer is locked")
			for _, secret := range secrets {
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{}), "secret %s must be kept", secret.Name)
			}

			hcloudClient.locked = false
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)

			lbs, err := hcloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{})
			require.NoError(t, err)
			require.Empty(t, lbs)
			networks, err := hcloudClient.ListNetworks(ctx, hcloud.NetworkListOpts{})
			require.NoError(t, err)
			require.Empty(t, networks)
			for _, secret := range secrets {
				require.True(t, apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(secret), &corev1.Secret{})), "secret %s must be gone", secret.Name)
			}
			require.True(t, apierrors.IsNotFound(c.Get(ctx, req.NamespacedName, &infrav1.HetznerCluster{})))
		})
	}
}
