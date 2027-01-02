/*
Copyright 2025 The Kubernetes Authors.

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

package loadbalancer

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	conditions "sigs.k8s.io/cluster-api/util/conditions"
	deprecatedv1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
	"github.com/syself/cluster-api-provider-hetzner/pkg/scope"
	"github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client/mocks"
)

const (
	testKubeAPIListenPort = 443
	testLBDestPort        = 6443
)

func newTestService(t *testing.T, hetznerCluster *infrav1.HetznerCluster, mockClient *mocks.Client) *Service {
	t.Helper()
	return &Service{scope: &scope.ClusterScope{
		HetznerCluster: hetznerCluster,
		HCloudClient:   mockClient,
	}}
}

func newTestHetznerCluster() *infrav1.HetznerCluster {
	return &infrav1.HetznerCluster{
		Spec: infrav1.HetznerClusterSpec{
			ControlPlaneLoadBalancer: infrav1.LoadBalancerSpec{
				Port: testLBDestPort,
			},
			ControlPlaneEndpoint: infrav1.APIEndpoint{Port: testKubeAPIListenPort},
		},
		Status: infrav1.HetznerClusterStatus{
			// reconcileServices is always called after Reconcile has already populated this
			// from statusFromHCloudLB, so mirror that invariant here.
			ControlPlaneLoadBalancer: &infrav1.LoadBalancerStatus{},
		},
	}
}

func TestReconcileServices_KubeAPIPortZero_NoChanges(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneEndpoint.Port = 0

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)

	_, err := svc.reconcileServices(context.Background(), &hcloud.LoadBalancer{})
	require.NoError(t, err)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_NewCluster_AddsKubeAPIServiceWithoutProxyProtocol(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{}

	var capturedOpts hcloud.LoadBalancerAddServiceOpts
	mockClient.On("AddServiceToLoadBalancer", mock.Anything, hcloudLB, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(2).(hcloud.LoadBalancerAddServiceOpts)
		}).
		Return(nil)

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Equal(t, testKubeAPIListenPort, *capturedOpts.ListenPort)
	require.Equal(t, testLBDestPort, *capturedOpts.DestinationPort)
	require.False(t, *capturedOpts.Proxyprotocol)
	require.Equal(t, hcloud.LoadBalancerServiceProtocol("tcp"), capturedOpts.Protocol)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_NewCluster_EnableProxyProtocol_AddsServiceWithProxyProtocol(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol = ptr.To(true)

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{}

	var capturedOpts hcloud.LoadBalancerAddServiceOpts
	mockClient.On("AddServiceToLoadBalancer", mock.Anything, hcloudLB, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(2).(hcloud.LoadBalancerAddServiceOpts)
		}).
		Return(nil)

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.True(t, *capturedOpts.Proxyprotocol)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_EnableProxyProtocol_UpdatesStatusInSameReconcile verifies that
// status.controlPlaneLoadBalancer.proxyProtocolEnabled is set as soon as the kube-API service is
// (re)created with proxy protocol, instead of waiting for the next reconcile to pick it up.
func TestReconcileServices_EnableProxyProtocol_UpdatesStatusInSameReconcile(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol = ptr.To(true)

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{}

	mockClient.On("AddServiceToLoadBalancer", mock.Anything, hcloudLB, mock.Anything).Return(nil)

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.True(t, ptr.Deref(hetznerCluster.Status.ControlPlaneLoadBalancer.ProxyProtocolEnabled, false))
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_KubeAPIServiceAlreadyExists_NoChanges(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort, Proxyprotocol: false},
		},
	}

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ExtraServiceMissing_AddsIt(t *testing.T) {
	const extraListenPort = 8080
	const extraDestPort = 8081

	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "tcp", ListenPort: extraListenPort, DestinationPort: extraDestPort},
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort}, // kube-API already on LB
		},
	}

	var capturedOpts hcloud.LoadBalancerAddServiceOpts
	mockClient.On("AddServiceToLoadBalancer", mock.Anything, hcloudLB, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(2).(hcloud.LoadBalancerAddServiceOpts)
		}).
		Return(nil)

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Equal(t, extraListenPort, *capturedOpts.ListenPort)
	require.Equal(t, extraDestPort, *capturedOpts.DestinationPort)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_StaleServiceOnLB_DeletesIt(t *testing.T) {
	const stalePort = 9090

	hetznerCluster := newTestHetznerCluster()
	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort},
			{ListenPort: stalePort},
		},
	}

	mockClient.On("DeleteServiceFromLoadBalancer", mock.Anything, hcloudLB, stalePort).
		Return(nil)

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ProxyProtocolAlreadyActive_NoChanges(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol = ptr.To(true)

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort, Proxyprotocol: true},
		},
	}

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckSet_AddsKubeAPIServiceWithHealthCheck verifies that the health
// check from spec is carried into AddServiceToLoadBalancer when the kube-API service is created
// via reconcileServices instead of via createOptsFromSpec (e.g. taking over an existing LB).
func TestReconcileServices_HealthCheckSet_AddsKubeAPIServiceWithHealthCheck(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
		Protocol: "http",
		Path:     ptr.To("/readyz"),
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{}

	var capturedOpts hcloud.LoadBalancerAddServiceOpts
	mockClient.On("AddServiceToLoadBalancer", mock.Anything, hcloudLB, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(2).(hcloud.LoadBalancerAddServiceOpts)
		}).
		Return(nil)

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.NotNil(t, capturedOpts.HealthCheck)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTP, capturedOpts.HealthCheck.Protocol)
	require.Equal(t, "/readyz", *capturedOpts.HealthCheck.HTTP.Path)
	require.NotNil(t, capturedOpts.HealthCheck.Port)
	require.Equal(t, testLBDestPort, *capturedOpts.HealthCheck.Port)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckPathChange_UpdatesInPlaceWithoutGate verifies that a change
// which stays within http/https (here: a path change) is applied immediately via
// UpdateServiceOnLoadBalancer, without checking the control-plane rollout gate — only a switch
// away from tcp needs that gate, since only that switch can mark a not-yet-ready backend
// unhealthy.
func TestReconcileServices_HealthCheckPathChange_UpdatesInPlaceWithoutGate(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
		Protocol: "http",
		Path:     ptr.To("/readyz"),
	}

	mockClient := &mocks.Client{}
	// scope.Client is intentionally left nil: reaching it would panic, so this also proves the
	// gate is never consulted for a change that stays within http/https.
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort: testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{
					Protocol: hcloud.LoadBalancerServiceProtocolHTTP,
					Port:     testLBDestPort,
					HTTP:     &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/oldpath"},
				},
			},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, testKubeAPIListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.NotNil(t, capturedOpts.HealthCheck)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTP, capturedOpts.HealthCheck.Protocol)
	require.Equal(t, "/readyz", *capturedOpts.HealthCheck.HTTP.Path)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckMatchesLive_NoUpdateCall verifies that no update is issued
// when the live health check already matches the fields set in spec.
func TestReconcileServices_HealthCheckMatchesLive_NoUpdateCall(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{Protocol: "tcp"}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort:  testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP, Port: testLBDestPort},
			},
		},
	}

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	// AssertExpectations fails if AddServiceToLoadBalancer/UpdateServiceOnLoadBalancer were called
	// without a matching .On(...) — none were set up here, so any call would fail the test.
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HTTPSHealthCheckMatchesLive_NoUpdateCall verifies that no update is
// issued for an https check that is already live. The load balancer reports an https check as
// protocol http with TLS true, so this must count as a match.
func TestReconcileServices_HTTPSHealthCheckMatchesLive_NoUpdateCall(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
		Protocol: "https",
		Path:     ptr.To("/readyz"),
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort: testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{
					Protocol: hcloud.LoadBalancerServiceProtocolHTTP,
					Port:     testLBDestPort,
					HTTP:     &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/readyz", TLS: true},
				},
			},
		},
	}

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	// No UpdateServiceOnLoadBalancer expectation was set up, so AssertExpectations fails here if
	// the live https check counted as a change.
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckUnset_LeavesLiveConfigAlone verifies that CAPH never touches
// the load balancer's health check when spec.healthCheck is omitted, even if the live service's
// health check doesn't match Hetzner's own tcp default (e.g. configured out-of-band).
func TestReconcileServices_HealthCheckUnset_LeavesLiveConfigAlone(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort: testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{
					Protocol: hcloud.LoadBalancerServiceProtocolHTTP,
					HTTP:     &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/custom"},
				},
			},
		},
	}

	_, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	mockClient.AssertExpectations(t)
}

func controlPlaneMachineWithAnnotation(name, annotation string, annotated bool) *infrav1.HCloudMachine {
	annotations := map[string]string{}
	if annotated {
		annotations[annotation] = "true"
	}
	return &infrav1.HCloudMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: metav1.NamespaceDefault,
			Labels: map[string]string{
				clusterv1.ClusterNameLabel:         "test-cluster",
				clusterv1.MachineControlPlaneLabel: "",
			},
			Annotations: annotations,
		},
	}
}

func controlPlaneMachineForProxy(name string, annotated bool) *infrav1.HCloudMachine {
	return controlPlaneMachineWithAnnotation(name, infrav1.ProxyProtocolForControlPlaneLoadBalancerAnnotation, annotated)
}

func controlPlaneMachineForHTTPHealthCheck(name string, annotated bool) *infrav1.HCloudMachine {
	return controlPlaneMachineWithAnnotation(name, infrav1.HTTPHealthCheckForControlPlaneLoadBalancerAnnotation, annotated)
}

// newMigrationTestService builds a Service backed by a fake management-cluster client seeded with
// the given control-plane infrastructure machines, for tests that gate a change on
// AllControlPlaneInfraMachinesAnnotatedFor{ProxyProtocol,HTTPHealthCheck}. configureSpec sets
// whatever part of the spec the test is migrating.
func newMigrationTestService(t *testing.T, mockClient *mocks.Client, configureSpec func(*infrav1.HetznerCluster), machines ...client.Object) *Service {
	t.Helper()
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Namespace = metav1.NamespaceDefault
	configureSpec(hetznerCluster)

	scheme := runtime.NewScheme()
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1.AddToScheme(scheme)

	svc := newTestService(t, hetznerCluster, mockClient)
	svc.scope.Client = fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(machines...).Build()
	svc.scope.APIReader = svc.scope.Client
	svc.scope.Cluster = &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: metav1.NamespaceDefault},
	}
	return svc
}

// newProxyMigrationService builds a Service whose proxy-protocol readiness is decided from the
// given control-plane machines in the management cluster.
func newProxyMigrationService(t *testing.T, mockClient *mocks.Client, machines ...client.Object) *Service {
	t.Helper()
	return newMigrationTestService(t, mockClient, func(hc *infrav1.HetznerCluster) {
		hc.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol = ptr.To(true)
	}, machines...)
}

// newHealthCheckMigrationService builds a Service whose http-health-check readiness is decided
// from the given control-plane machines in the management cluster.
func newHealthCheckMigrationService(t *testing.T, mockClient *mocks.Client, machines ...client.Object) *Service {
	t.Helper()
	return newMigrationTestService(t, mockClient, func(hc *infrav1.HetznerCluster) {
		hc.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
			Protocol: "http",
			Path:     ptr.To("/readyz"),
		}
	}, machines...)
}

// TestReconcileServices_ProxyProtocolMigration_MachinesNotReady verifies that proxy protocol is
// NOT switched on when it is requested but a control-plane machine has not yet been annotated.
func TestReconcileServices_ProxyProtocolMigration_MachinesNotReady(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newProxyMigrationService(t, mockClient,
		controlPlaneMachineForProxy("cp-1", true),
		controlPlaneMachineForProxy("cp-2", false),
	)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort, Proxyprotocol: false},
		},
	}

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, res.RequeueAfter, "should requeue after 2 minutes while a control-plane machine is not annotated")

	cond := conditions.Get(svc.scope.HetznerCluster, infrav1.HetznerClusterLoadBalancerReadyCondition)
	require.NotNil(t, cond, "LoadBalancerReady condition should report the proxy protocol wait")
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, infrav1.HetznerClusterLoadBalancerWaitingToActivateProxyProtocolReason, cond.Reason)

	deprecatedCond := deprecatedv1beta1conditions.Get(svc.scope.HetznerCluster, infrav1.LoadBalancerReadyV1Beta1Condition)
	require.NotNil(t, deprecatedCond, "deprecated LoadBalancerReady condition should report the same wait")
	require.Equal(t, corev1.ConditionFalse, deprecatedCond.Status)
	require.Equal(t, infrav1.LoadBalancerWaitingToActivateProxyProtocolV1Beta1Reason, deprecatedCond.Reason)

	mockClient.AssertExpectations(t)
}

// TestReconcileServices_ProxyProtocolMigration_MachinesReady_SwitchesInPlace verifies that once
// every control-plane machine is annotated, proxy protocol is switched on in place via
// UpdateServiceOnLoadBalancer without deleting the kube-API service.
func TestReconcileServices_ProxyProtocolMigration_MachinesReady_SwitchesInPlace(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newProxyMigrationService(t, mockClient,
		controlPlaneMachineForProxy("cp-1", true),
		controlPlaneMachineForProxy("cp-2", true),
	)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort, Proxyprotocol: false},
		},
	}

	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, mock.Anything, mock.Anything).Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.True(t, ptr.Deref(svc.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ProxyProtocolEnabled, false))
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_ProxyProtocolMigration_MachinesNotReady_StillReconcilesExtraServices
// verifies that while proxy protocol migration is waiting (a control-plane machine not yet
// annotated), the function still reconciles extraServices instead of returning early.
func TestReconcileServices_ProxyProtocolMigration_MachinesNotReady_StillReconcilesExtraServices(t *testing.T) {
	const extraListenPort = 8080
	const extraDestPort = 8081

	mockClient := &mocks.Client{}
	svc := newProxyMigrationService(t, mockClient,
		controlPlaneMachineForProxy("cp-1", true),
		controlPlaneMachineForProxy("cp-2", false),
	)
	svc.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "tcp", ListenPort: extraListenPort, DestinationPort: extraDestPort},
	}
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort, Proxyprotocol: false}, // kube-API exists without proxy protocol
			// extraService is missing from the LB — should be added even while waiting for proxy protocol
		},
	}

	// The extra service must be added even though proxy protocol migration is pending.
	var capturedOpts hcloud.LoadBalancerAddServiceOpts
	mockClient.On("AddServiceToLoadBalancer", mock.Anything, hcloudLB, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(2).(hcloud.LoadBalancerAddServiceOpts)
		}).
		Return(nil)

	result, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	mockClient.AssertExpectations(t) // fails here if AddServiceToLoadBalancer was never called
	require.NotNil(t, capturedOpts.ListenPort, "AddServiceToLoadBalancer should have been called for extra service")
	require.Equal(t, extraListenPort, *capturedOpts.ListenPort)
	require.Equal(t, extraDestPort, *capturedOpts.DestinationPort)
	require.NotZero(t, result.RequeueAfter, "should requeue while waiting for proxy protocol migration")
}

// TestReconcileServices_HealthCheckMigration_MachinesNotReady_Requeues verifies that switching
// the kube-API service's health check from tcp to http is NOT applied while a control-plane
// machine has not yet been annotated for it, mirroring the proxy-protocol migration gate.
func TestReconcileServices_HealthCheckMigration_MachinesNotReady_Requeues(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newHealthCheckMigrationService(t, mockClient,
		controlPlaneMachineForHTTPHealthCheck("cp-1", true),
		controlPlaneMachineForHTTPHealthCheck("cp-2", false),
	)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort:  testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP, Port: testLBDestPort},
			},
		},
	}

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, res.RequeueAfter, "should requeue after 2 minutes while a control-plane machine is not annotated")

	cond := conditions.Get(svc.scope.HetznerCluster, infrav1.HetznerClusterLoadBalancerReadyCondition)
	require.NotNil(t, cond, "LoadBalancerReady condition should report the http health check wait")
	require.Equal(t, metav1.ConditionFalse, cond.Status)
	require.Equal(t, infrav1.HetznerClusterLoadBalancerWaitingToActivateHTTPHealthCheckReason, cond.Reason)

	deprecatedCond := deprecatedv1beta1conditions.Get(svc.scope.HetznerCluster, infrav1.LoadBalancerReadyV1Beta1Condition)
	require.NotNil(t, deprecatedCond, "deprecated LoadBalancerReady condition should report the same wait")
	require.Equal(t, corev1.ConditionFalse, deprecatedCond.Status)
	require.Equal(t, infrav1.LoadBalancerWaitingToActivateHTTPHealthCheckV1Beta1Reason, deprecatedCond.Reason)

	// No UpdateServiceOnLoadBalancer expectation was set up, so AssertExpectations fails here if
	// the tcp check got switched to http anyway.
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckMigration_MachinesReady_SwitchesInPlace verifies that once
// every control-plane machine is annotated, the health check is switched from tcp to http in
// place via UpdateServiceOnLoadBalancer.
func TestReconcileServices_HealthCheckMigration_MachinesReady_SwitchesInPlace(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newHealthCheckMigrationService(t, mockClient,
		controlPlaneMachineForHTTPHealthCheck("cp-1", true),
		controlPlaneMachineForHTTPHealthCheck("cp-2", true),
	)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort:  testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP, Port: testLBDestPort},
			},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, testKubeAPIListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.NotNil(t, capturedOpts.HealthCheck)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTP, capturedOpts.HealthCheck.Protocol)
	require.Equal(t, "/readyz", *capturedOpts.HealthCheck.HTTP.Path)
	require.NotNil(t, capturedOpts.HealthCheck.Port)
	require.Equal(t, testLBDestPort, *capturedOpts.HealthCheck.Port)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HTTPSHealthCheckMigration_MachinesReady_SendsHTTPWithTLS verifies that a
// switch from tcp to https sends protocol http with TLS true. The Hetzner API accepts only tcp
// and http as a health check protocol, and rejects https.
func TestReconcileServices_HTTPSHealthCheckMigration_MachinesReady_SendsHTTPWithTLS(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newMigrationTestService(t, mockClient, func(hc *infrav1.HetznerCluster) {
		hc.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
			Protocol: "https",
			Path:     ptr.To("/readyz"),
		}
	}, controlPlaneMachineForHTTPHealthCheck("cp-1", true))
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort:  testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP, Port: testLBDestPort},
			},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, testKubeAPIListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.NotNil(t, capturedOpts.HealthCheck)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTP, capturedOpts.HealthCheck.Protocol)
	require.True(t, *capturedOpts.HealthCheck.HTTP.TLS)
	require.Equal(t, "/readyz", *capturedOpts.HealthCheck.HTTP.Path)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckBackToTCP_UpdatesInPlaceWithoutGate verifies that switching
// the health check from http back to tcp is applied right away, without waiting for the
// control-plane rollout. Only a switch away from tcp can mark a backend that does not answer
// the path unhealthy.
func TestReconcileServices_HealthCheckBackToTCP_UpdatesInPlaceWithoutGate(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
		Protocol: "tcp",
	}

	mockClient := &mocks.Client{}
	// scope.Client is intentionally left nil: reaching it would panic, so this also proves the
	// gate is never consulted for a switch back to tcp.
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort: testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{
					Protocol: hcloud.LoadBalancerServiceProtocolHTTP,
					Port:     testLBDestPort,
					HTTP:     &hcloud.LoadBalancerServiceHealthCheckHTTP{Path: "/readyz"},
				},
			},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, testKubeAPIListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.NotNil(t, capturedOpts.HealthCheck)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolTCP, capturedOpts.HealthCheck.Protocol)
	require.Nil(t, capturedOpts.HealthCheck.HTTP)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckMigration_MachinesNotReady_StillReconcilesExtraServices
// verifies that while the health-check migration is waiting (a control-plane machine not yet
// annotated), the function still reconciles extraServices instead of returning early.
func TestReconcileServices_HealthCheckMigration_MachinesNotReady_StillReconcilesExtraServices(t *testing.T) {
	const extraListenPort = 8080
	const extraDestPort = 8081

	mockClient := &mocks.Client{}
	svc := newHealthCheckMigrationService(t, mockClient,
		controlPlaneMachineForHTTPHealthCheck("cp-1", true),
		controlPlaneMachineForHTTPHealthCheck("cp-2", false),
	)
	svc.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "tcp", ListenPort: extraListenPort, DestinationPort: extraDestPort},
	}
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort, HealthCheck: hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP, Port: testLBDestPort}},
			// extraService is missing from the LB — should be added even while waiting for the health-check migration
		},
	}

	var capturedOpts hcloud.LoadBalancerAddServiceOpts
	mockClient.On("AddServiceToLoadBalancer", mock.Anything, hcloudLB, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(2).(hcloud.LoadBalancerAddServiceOpts)
		}).
		Return(nil)

	result, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	mockClient.AssertExpectations(t) // fails here if AddServiceToLoadBalancer was never called
	require.NotNil(t, capturedOpts.ListenPort, "AddServiceToLoadBalancer should have been called for extra service")
	require.Equal(t, extraListenPort, *capturedOpts.ListenPort)
	require.Equal(t, extraDestPort, *capturedOpts.DestinationPort)
	require.NotZero(t, result.RequeueAfter, "should requeue while waiting for the health-check migration")
}

// TestReconcileServices_HealthCheckMigration_MachinesNotReady_StillEnablesProxyProtocol verifies
// that a pending health-check migration (still waiting on its annotation) does not block enabling
// proxy protocol in the same reconcile: the two gates are independent, each keyed on its own
// annotation, so one being pending must not delay the other that is already satisfied.
func TestReconcileServices_HealthCheckMigration_MachinesNotReady_StillEnablesProxyProtocol(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newMigrationTestService(t, mockClient, func(hc *infrav1.HetznerCluster) {
		hc.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol = ptr.To(true)
		hc.Spec.ControlPlaneLoadBalancer.HealthCheck = &infrav1.LoadBalancerHealthCheckSpec{
			Protocol: "http",
			Path:     ptr.To("/readyz"),
		}
	},
		// Annotated for the proxy-protocol migration, but not for the http-health-check one.
		controlPlaneMachineForProxy("cp-1", true),
		controlPlaneMachineForProxy("cp-2", true),
	)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort:    testKubeAPIListenPort,
				Proxyprotocol: false,
				HealthCheck:   hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP, Port: testLBDestPort},
			},
		},
	}

	var updateCalls []hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			updateCalls = append(updateCalls, args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts))
		}).
		Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, res.RequeueAfter, "should requeue while the health-check migration waits, without blocking proxy protocol")
	require.True(t, ptr.Deref(svc.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ProxyProtocolEnabled, false), "proxy protocol should still be enabled in this reconcile")

	require.Len(t, updateCalls, 1, "only the proxy-protocol update should have been sent")
	require.NotNil(t, updateCalls[0].Proxyprotocol)
	require.True(t, *updateCalls[0].Proxyprotocol)
	require.Nil(t, updateCalls[0].HealthCheck, "the health check must not be applied while its migration gate is pending")
}

// TestReconcileServices_ProxyProtocolMigration_NoControlPlaneMachines_SwitchesInPlace verifies
// that a new cluster on an existing load balancer (no control-plane machines yet) does not wait
// for the annotation, because no API server runs behind the load balancer.
func TestReconcileServices_ProxyProtocolMigration_NoControlPlaneMachines_SwitchesInPlace(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newProxyMigrationService(t, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{ListenPort: testKubeAPIListenPort, Proxyprotocol: false},
		},
	}
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, mock.Anything, mock.Anything).Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.True(t, ptr.Deref(svc.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ProxyProtocolEnabled, false))
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_HealthCheckMigration_NoControlPlaneMachines_SwitchesInPlace verifies
// that a new cluster on an existing load balancer (no control-plane machines yet) switches the
// health check from tcp to http in place via UpdateServiceOnLoadBalancer, without waiting for
// the annotation and without requeueing, because no API server runs behind the load balancer.
func TestReconcileServices_HealthCheckMigration_NoControlPlaneMachines_SwitchesInPlace(t *testing.T) {
	mockClient := &mocks.Client{}
	svc := newHealthCheckMigrationService(t, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{
				ListenPort:  testKubeAPIListenPort,
				HealthCheck: hcloud.LoadBalancerServiceHealthCheck{Protocol: hcloud.LoadBalancerServiceProtocolTCP, Port: testLBDestPort},
			},
		},
	}
	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, testKubeAPIListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil)

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res.RequeueAfter)
	require.NotNil(t, capturedOpts.HealthCheck)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTP, capturedOpts.HealthCheck.Protocol)
	require.Equal(t, "/readyz", *capturedOpts.HealthCheck.HTTP.Path)
	require.NotNil(t, capturedOpts.HealthCheck.Port)
	require.Equal(t, testLBDestPort, *capturedOpts.HealthCheck.Port)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ExtraServiceDestinationPortChanged_UpdatesInPlace(t *testing.T) {
	const extraListenPort = 8080
	const oldDestPort = 8081
	const newDestPort = 9090

	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "tcp", ListenPort: extraListenPort, DestinationPort: newDestPort},
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: extraListenPort, DestinationPort: oldDestPort},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, extraListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil).Once()

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res)
	require.Empty(t, capturedOpts.Protocol)
	require.NotNil(t, capturedOpts.DestinationPort)
	require.Equal(t, newDestPort, *capturedOpts.DestinationPort)
	require.Nil(t, capturedOpts.Proxyprotocol)
	require.Nil(t, capturedOpts.HealthCheck)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ExtraServiceProtocolChanged_UpdatesInPlace(t *testing.T) {
	const extraListenPort = 8080
	const extraDestPort = 8081

	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "http", ListenPort: extraListenPort, DestinationPort: extraDestPort},
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: extraListenPort, DestinationPort: extraDestPort},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, extraListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil).Once()

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTP, capturedOpts.Protocol)
	require.Nil(t, capturedOpts.DestinationPort)
	require.Nil(t, capturedOpts.Proxyprotocol)
	require.Nil(t, capturedOpts.HealthCheck)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ExtraServiceProtocolAndDestinationPortChanged_UpdatesInPlace(t *testing.T) {
	const extraListenPort = 8080

	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "https", ListenPort: extraListenPort, DestinationPort: 9443},
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: extraListenPort, DestinationPort: 8081},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, extraListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil).Once()

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res)
	require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTPS, capturedOpts.Protocol)
	require.NotNil(t, capturedOpts.DestinationPort)
	require.Equal(t, 9443, *capturedOpts.DestinationPort)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ExtraServiceMatchesLive_NoUpdateCall(t *testing.T) {
	const extraListenPort = 8080
	const extraDestPort = 8081

	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "tcp", ListenPort: extraListenPort, DestinationPort: extraDestPort},
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: extraListenPort, DestinationPort: extraDestPort},
		},
	}

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res)
	mockClient.AssertExpectations(t)
}

// TestReconcileServices_ExtraServiceUnsetFields_Ignored verifies that fields left empty in a
// stored v1beta1 LoadBalancerServiceSpec (empty protocol or zero destinationPort) are neither
// treated as drift nor sent in UpdateServiceOnLoadBalancer.
func TestReconcileServices_ExtraServiceUnsetFields_Ignored(t *testing.T) {
	const extraListenPort = 8080
	const liveDestPort = 8081

	newLiveLB := func() *hcloud.LoadBalancer {
		return &hcloud.LoadBalancer{
			Services: []hcloud.LoadBalancerService{
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: extraListenPort, DestinationPort: liveDestPort},
			},
		}
	}

	t.Run("both unset makes no update call", func(t *testing.T) {
		hetznerCluster := newTestHetznerCluster()
		hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
			{ListenPort: extraListenPort},
		}

		mockClient := &mocks.Client{}
		svc := newTestService(t, hetznerCluster, mockClient)

		res, err := svc.reconcileServices(context.Background(), newLiveLB())
		require.NoError(t, err)
		require.Zero(t, res)
		mockClient.AssertExpectations(t)
	})

	t.Run("unset protocol still updates changed destinationPort", func(t *testing.T) {
		hetznerCluster := newTestHetznerCluster()
		hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
			{ListenPort: extraListenPort, DestinationPort: 9090},
		}

		mockClient := &mocks.Client{}
		svc := newTestService(t, hetznerCluster, mockClient)
		hcloudLB := newLiveLB()

		var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
		mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, extraListenPort, mock.Anything).
			Run(func(args mock.Arguments) {
				capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
			}).
			Return(nil).Once()

		res, err := svc.reconcileServices(context.Background(), hcloudLB)
		require.NoError(t, err)
		require.Zero(t, res)
		require.Empty(t, capturedOpts.Protocol)
		require.NotNil(t, capturedOpts.DestinationPort)
		require.Equal(t, 9090, *capturedOpts.DestinationPort)
		mockClient.AssertExpectations(t)
	})

	t.Run("unset destinationPort still updates changed protocol", func(t *testing.T) {
		hetznerCluster := newTestHetznerCluster()
		hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
			{ListenPort: extraListenPort, Protocol: "http"},
		}

		mockClient := &mocks.Client{}
		svc := newTestService(t, hetznerCluster, mockClient)
		hcloudLB := newLiveLB()

		var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
		mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, extraListenPort, mock.Anything).
			Run(func(args mock.Arguments) {
				capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
			}).
			Return(nil).Once()

		res, err := svc.reconcileServices(context.Background(), hcloudLB)
		require.NoError(t, err)
		require.Zero(t, res)
		require.Equal(t, hcloud.LoadBalancerServiceProtocolHTTP, capturedOpts.Protocol)
		require.Nil(t, capturedOpts.DestinationPort)
		mockClient.AssertExpectations(t)
	})
}

func TestReconcileServices_ExtraServiceMatchingKubeAPIPort_DoesNotOverwriteKubeAPIService(t *testing.T) {
	hetznerCluster := newTestHetznerCluster()
	hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "http", ListenPort: testKubeAPIListenPort, DestinationPort: 9999},
	}

	mockClient := &mocks.Client{}
	svc := newTestService(t, hetznerCluster, mockClient)
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
		},
	}

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Zero(t, res)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ProxyProtocolMigration_MachinesNotReady_StillUpdatesExtraServices(t *testing.T) {
	const extraListenPort = 8080
	const newDestPort = 9090

	mockClient := &mocks.Client{}
	svc := newProxyMigrationService(t, mockClient,
		controlPlaneMachineForProxy("cp-1", true),
		controlPlaneMachineForProxy("cp-2", false),
	)
	svc.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
		{Protocol: "tcp", ListenPort: extraListenPort, DestinationPort: newDestPort},
	}
	hcloudLB := &hcloud.LoadBalancer{
		Services: []hcloud.LoadBalancerService{
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort, Proxyprotocol: false},
			{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: extraListenPort, DestinationPort: 8081},
		},
	}

	var capturedOpts hcloud.LoadBalancerUpdateServiceOpts
	mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, extraListenPort, mock.Anything).
		Run(func(args mock.Arguments) {
			capturedOpts = args.Get(3).(hcloud.LoadBalancerUpdateServiceOpts)
		}).
		Return(nil).Once()

	res, err := svc.reconcileServices(context.Background(), hcloudLB)
	require.NoError(t, err)
	require.Equal(t, 2*time.Minute, res.RequeueAfter)
	require.NotNil(t, capturedOpts.DestinationPort)
	require.Equal(t, newDestPort, *capturedOpts.DestinationPort)
	mockClient.AssertExpectations(t)
}

func TestReconcileServices_ExtraServiceUpdateErrors(t *testing.T) {
	t.Run("joins non-rate-limit errors and continues remaining updates", func(t *testing.T) {
		hetznerCluster := newTestHetznerCluster()
		hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
			{Protocol: "tcp", ListenPort: 8080, DestinationPort: 9080},
			{Protocol: "tcp", ListenPort: 8081, DestinationPort: 9081},
		}

		mockClient := &mocks.Client{}
		svc := newTestService(t, hetznerCluster, mockClient)
		hcloudLB := &hcloud.LoadBalancer{
			Services: []hcloud.LoadBalancerService{
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: 8080, DestinationPort: 8080},
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: 8081, DestinationPort: 8081},
			},
		}

		updateErr := errors.New("boom")
		mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, 8080, mock.Anything).Return(updateErr).Once()
		mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, 8081, mock.Anything).Return(nil).Once()

		_, err := svc.reconcileServices(context.Background(), hcloudLB)
		require.ErrorIs(t, err, updateErr)
		mockClient.AssertExpectations(t)
	})

	t.Run("returns immediately on rate limit", func(t *testing.T) {
		hetznerCluster := newTestHetznerCluster()
		hetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices = []infrav1.LoadBalancerServiceSpec{
			{Protocol: "tcp", ListenPort: 8080, DestinationPort: 9080},
			{Protocol: "tcp", ListenPort: 8081, DestinationPort: 9081},
		}

		mockClient := &mocks.Client{}
		svc := newTestService(t, hetznerCluster, mockClient)
		svc.scope.EventRecorder = record.NewFakeRecorder(10)
		hcloudLB := &hcloud.LoadBalancer{
			Services: []hcloud.LoadBalancerService{
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: testKubeAPIListenPort, DestinationPort: testLBDestPort},
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: 8080, DestinationPort: 8080},
				{Protocol: hcloud.LoadBalancerServiceProtocolTCP, ListenPort: 8081, DestinationPort: 8081},
			},
		}

		rateLimitErr := hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded, Message: "rate limit exceeded"}
		mockClient.On("UpdateServiceOnLoadBalancer", mock.Anything, hcloudLB, 8080, mock.Anything).Return(rateLimitErr).Once()

		_, err := svc.reconcileServices(context.Background(), hcloudLB)
		require.Error(t, err)
		require.True(t, hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded))
		mockClient.AssertExpectations(t)
	})
}
