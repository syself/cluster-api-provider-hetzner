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

package server

import (
	"context"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/mitchellh/copystructure"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta2conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
	"github.com/syself/cluster-api-provider-hetzner/pkg/scope"
	sshclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/ssh"
	hcloudclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client"
	fakehcloudclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client/fake"
	"github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client/mocks"
	"github.com/syself/cluster-api-provider-hetzner/test/helpers"
)

func Test_statusAddresses(t *testing.T) {
	server := newTestServer()

	// Create deep copy.
	saved, err := copystructure.Copy(server)
	require.NoError(t, err)

	addresses := statusAddresses(server)

	// should have three addresses
	require.Equal(t, 3, len(addresses))

	// should have the right address IPs
	ips := []string{"1.2.3.4", "2001:db8::1", "10.0.0.2"}
	for i, addr := range addresses {
		require.Equal(t, ips[i], addr.Address)
	}

	// Check that input was not altered.
	require.Equal(t, saved, server)

	// should have the right address types
	addressTypes := []clusterv1beta1.MachineAddressType{clusterv1beta1.MachineExternalIP, clusterv1beta1.MachineExternalIP, clusterv1beta1.MachineInternalIP}
	for i, addr := range addresses {
		require.Equal(t, addressTypes[i], addr.Type)
	}
}

func Test_statusAddressesPrivateOnlyServer(t *testing.T) {
	server := newTestServer()
	server.PublicNet.IPv4.IP = nil
	server.PublicNet.IPv6.IP = nil

	addresses := statusAddresses(server)

	require.Equal(t, []clusterv1beta1.MachineAddress{
		{
			Type:    clusterv1beta1.MachineInternalIP,
			Address: "10.0.0.2",
		},
	}, addresses)
}

func Test_statusAddressesMalformedIPv6(t *testing.T) {
	server := newTestServer()

	// statusAddresses increments the last byte of the IPv6 address, which needs 16 bytes.
	// A shorter address must be skipped instead of causing a panic.
	server.PublicNet.IPv6.IP = net.IP{1, 2, 3}

	addresses := statusAddresses(server)

	require.Equal(t, []clusterv1beta1.MachineAddress{
		{
			Type:    clusterv1beta1.MachineExternalIP,
			Address: "1.2.3.4",
		},
		{
			Type:    clusterv1beta1.MachineInternalIP,
			Address: "10.0.0.2",
		},
	}, addresses)
}

type testCaseStatusFromHCloudServer struct {
	isControlPlane bool
	expectedOutput map[string]string
}

var _ = DescribeTable("createLabels",
	func(tc testCaseStatusFromHCloudServer) {
		hcloudMachine := infrav1.HCloudMachine{}
		hcloudMachine.Name = "hcloudMachine"

		hetznerCluster := infrav1.HetznerCluster{}
		hetznerCluster.Name = "hcloudCluster"

		capiMachine := clusterv1.Machine{}

		if tc.isControlPlane {
			// set label on hcloud machine to mark it as control plane
			hcloudMachine.Labels = make(map[string]string)
			hcloudMachine.Labels[clusterv1.MachineControlPlaneLabel] = ""
		}

		service := Service{
			scope: &scope.MachineScope{
				HCloudMachine: &hcloudMachine,
				Machine:       &capiMachine,
				ClusterScope: scope.ClusterScope{
					HetznerCluster: &hetznerCluster,
				},
				SSHClientFactory: testEnv.HCloudSSHClientFactory,
			},
		}
		Expect(service.createLabels()).To(Equal(tc.expectedOutput))
	},
	Entry("is_controlplane", testCaseStatusFromHCloudServer{
		isControlPlane: true,
		expectedOutput: map[string]string{
			"caph-cluster-hcloudCluster": string(infrav1.ResourceLifecycleOwned),
			infrav1.MachineNameTagKey:    "hcloudMachine",
			"machine_type":               "control_plane",
		},
	}),
	Entry("is_worker", testCaseStatusFromHCloudServer{
		isControlPlane: false,
		expectedOutput: map[string]string{
			"caph-cluster-hcloudCluster": string(infrav1.ResourceLifecycleOwned),
			infrav1.MachineNameTagKey:    "hcloudMachine",
			"machine_type":               "worker",
		},
	}),
)

var _ = Describe("handleServerStatusOff", func() {
	var hcloudMachine *infrav1.HCloudMachine
	var server *hcloud.Server
	var client hcloudclient.Client
	BeforeEach(func() {
		client = fakehcloudclient.NewHCloudClientFactory().NewClient("")

		result, err := client.CreateServer(context.Background(), hcloud.ServerCreateOpts{Name: "serverName"})
		Expect(err).To(Succeed())
		server = result.Server

		hcloudMachine = &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Spec: infrav1.HCloudMachineSpec{
				ImageName: "my-control-plane",
				Type:      "cpx32",
			},
		}

		server.Status = hcloud.ServerStatusOff
	})

	It("sets a condition if none is previously set", func() {
		service := newTestService(hcloudMachine, client)

		res, err := service.handleServerStatusOff(context.Background(), server)
		Expect(err).To(Succeed())

		Expect(res).Should(Equal(reconcile.Result{RequeueAfter: 30 * time.Second}))

		Expect(v1beta1conditions.GetReason(hcloudMachine, infrav1.ServerProvisionedCondition)).To(Equal(infrav1.ServerOffReason))

		Expect(server.Status).To(Equal(hcloud.ServerStatusRunning))
	})

	It("tries to power on server again if it is not timed out", func() {
		v1beta1conditions.MarkFalse(hcloudMachine, infrav1.ServerProvisionedCondition, infrav1.ServerOffReason, clusterv1beta1.ConditionSeverityInfo, "")

		service := newTestService(hcloudMachine, client)

		res, err := service.handleServerStatusOff(context.Background(), server)
		Expect(err).To(Succeed())

		Expect(res).Should(Equal(reconcile.Result{RequeueAfter: 30 * time.Second}))

		Expect(server.Status).To(Equal(hcloud.ServerStatusRunning))

		Expect(v1beta1conditions.GetReason(hcloudMachine, infrav1.ServerProvisionedCondition)).To(Equal(infrav1.ServerOffReason))
	})

	It("sets a failure message if it timed out", func() {
		v1beta1conditions.MarkFalse(hcloudMachine, infrav1.ServerProvisionedCondition, infrav1.ServerOffReason, clusterv1beta1.ConditionSeverityInfo, "")

		// manipulate lastTransitionTime
		conditionsList := hcloudMachine.GetConditions()
		for i, c := range conditionsList {
			if c.Type == infrav1.ServerProvisionedCondition {
				conditionsList[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Hour))
			}
		}

		service := newTestService(hcloudMachine, client)

		res, err := service.handleServerStatusOff(context.Background(), server)
		Expect(err).To(Succeed())

		var emptyResult reconcile.Result
		Expect(res).Should(Equal(emptyResult))

		Expect(server.Status).To(Equal(hcloud.ServerStatusOff))

		_, exists := service.scope.Machine.Annotations[clusterv1.RemediateMachineAnnotation]
		Expect(exists).To(BeTrue())
	})

	It("tries to power on server and sets new condition if different one is set", func() {
		v1beta1conditions.MarkTrue(hcloudMachine, infrav1.ServerProvisionedCondition)

		service := newTestService(hcloudMachine, client)

		res, err := service.handleServerStatusOff(context.Background(), server)
		Expect(err).To(Succeed())

		Expect(res).Should(Equal(reconcile.Result{RequeueAfter: 30 * time.Second}))

		Expect(v1beta1conditions.GetReason(hcloudMachine, infrav1.ServerProvisionedCondition)).To(Equal(infrav1.ServerOffReason))

		Expect(server.Status).To(Equal(hcloud.ServerStatusRunning))
	})
})

var _ = Describe("handleBootStateUnset", func() {
	var hcloudMachine *infrav1.HCloudMachine

	BeforeEach(func() {
		hcloudMachine = &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Spec: infrav1.HCloudMachineSpec{
				ImageURL:        "oci://example.com/repo/image:v1",
				ImageURLCommand: "image-url-command-test.sh",
				Type:            "cpx32",
			},
		}
	})

	It("marks SSHPrivateKeyAvailableCondition false and requeues when SSH private key secret ref name is empty", func() {
		service := newTestService(hcloudMachine, mocks.NewClient(GinkgoT()))
		service.scope.HetznerCluster = &infrav1.HetznerCluster{
			Spec: infrav1.HetznerClusterSpec{
				SSHKeys: infrav1.HetznerSSHKeys{
					RobotRescueSecretRef: infrav1.SSHSecretRef{
						Name: "", // empty name causes getSSHPrivateKey to fail immediately
					},
				},
			},
		}

		res, err := service.handleBootStateUnset(context.Background())
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.SSHPrivateKeyAvailableCondition, infrav1.SSHPrivateKeySecretRefNotConfiguredReason)).To(BeTrue())
	})
})

var _ = Describe("Delete", func() {
	It("returns without querying hcloud when ProviderID is nil", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
		}
		hcloudClient := &mocks.Client{}
		service := newTestService(hcloudMachine, hcloudClient)

		res, err := service.Delete(context.Background())

		Expect(err).NotTo(HaveOccurred())
		Expect(res).To(Equal(reconcile.Result{}))
		Expect(hcloudMachine.Status.InstanceState).To(Equal(ptr.To(hcloud.ServerStatusDeleting)))
		Expect(hcloudClient.AssertNotCalled(GinkgoT(), "GetServer", mock.Anything, mock.Anything)).To(BeTrue())
		Expect(hcloudClient.AssertNotCalled(GinkgoT(), "ListServers", mock.Anything, mock.Anything)).To(BeTrue())
	})
	It("sets HCloudTokenAvailable condition to false when HCloud API returns unauthorized error", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Spec: infrav1.HCloudMachineSpec{
				ProviderID: ptr.To("hcloud://1234567"),
			},
		}
		hcloudClient := &mocks.Client{}
		service := newTestService(hcloudMachine, hcloudClient)

		hcloudClient.On("GetServer", mock.Anything, int64(1234567)).Return(nil, fmt.Errorf("%w: invalid HCloud token", hcloudclient.ErrUnauthorized)).Once()

		res, err := service.Delete(context.Background())
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(hcloudMachine.Status.InstanceState).To(Equal(ptr.To(hcloud.ServerStatusDeleting)))
		Expect(v1beta1conditions.IsFalse(hcloudMachine, infrav1.HCloudTokenAvailableCondition)).To(BeTrue())
		Expect(v1beta1conditions.GetReason(hcloudMachine, infrav1.HCloudTokenAvailableCondition)).To(Equal(infrav1.HCloudCredentialsInvalidReason))
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())

		hcloudClient.AssertExpectations(GinkgoT())
	})
})

var _ = Describe("Test handleRateLimit", func() {
	type testCaseHandleRateLimit struct {
		hm              *infrav1.HCloudMachine
		err             error
		functionName    string
		errMsg          string
		expectError     error
		expectCondition bool
	}

	DescribeTable("Test handleRateLimit",
		func(tc testCaseHandleRateLimit) {
			err := handleRateLimit(tc.hm, tc.err, tc.functionName, tc.errMsg)
			if tc.expectError != nil {
				Expect(err).To(MatchError(tc.expectError))
			} else {
				Expect(err).To(BeNil())
			}
			if tc.expectCondition {
				Expect(isPresentAndFalseWithReason(tc.hm, infrav1.HetznerAPIReachableCondition, infrav1.RateLimitExceededReason)).To(BeTrue())
				Expect(isPresentWithStatusAndReasonV1Beta2(tc.hm, infrav1.HCloudRateLimitExceededV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudRateLimitExceededV1Beta2Reason)).To(BeTrue())
			} else {
				Expect(v1beta1conditions.Get(tc.hm, infrav1.HetznerAPIReachableCondition)).To(BeNil())
				Expect(v1beta2conditions.Get(tc.hm, infrav1.HCloudRateLimitExceededV1Beta2Condition)).To(BeNil())
			}
		},
		Entry("machine not ready, rate limit exceeded error", testCaseHandleRateLimit{
			hm: &infrav1.HCloudMachine{
				Status: infrav1.HCloudMachineStatus{Ready: false},
			},
			err:             hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded},
			functionName:    "TestFunction",
			errMsg:          "Test error message",
			expectError:     fmt.Errorf("Test error message: %w", hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded}),
			expectCondition: true,
		}),
		Entry("machine has deletion timestamp, rate limit exceeded error", testCaseHandleRateLimit{
			hm: &infrav1.HCloudMachine{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Status: infrav1.HCloudMachineStatus{Ready: true},
			},
			err:             hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded},
			functionName:    "TestFunction",
			errMsg:          "Test error message",
			expectError:     fmt.Errorf("Test error message: %w", hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded}),
			expectCondition: true,
		}),
		Entry("machine not ready, has deletion timestamp, rate limit exceeded error", testCaseHandleRateLimit{
			hm: &infrav1.HCloudMachine{
				ObjectMeta: metav1.ObjectMeta{
					DeletionTimestamp: &metav1.Time{Time: time.Now()},
				},
				Status: infrav1.HCloudMachineStatus{Ready: false},
			},
			err:             hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded},
			functionName:    "TestFunction",
			errMsg:          "Test error message",
			expectError:     fmt.Errorf("Test error message: %w", hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded}),
			expectCondition: true,
		}),
		Entry("machine ready, rate limit exceeded error", testCaseHandleRateLimit{
			hm: &infrav1.HCloudMachine{
				Status: infrav1.HCloudMachineStatus{Ready: true},
			},
			err:             hcloud.Error{Code: hcloud.ErrorCodeRateLimitExceeded},
			functionName:    "TestFunction",
			errMsg:          "Test error message",
			expectError:     nil,
			expectCondition: false,
		}),
		Entry("machine ready, other error", testCaseHandleRateLimit{
			hm: &infrav1.HCloudMachine{
				Status: infrav1.HCloudMachineStatus{Ready: true},
			},
			err:             hcloud.Error{Code: hcloud.ErrorCodeResourceUnavailable},
			functionName:    "TestFunction",
			errMsg:          "Test error message",
			expectError:     fmt.Errorf("Test error message: %w", hcloud.Error{Code: hcloud.ErrorCodeResourceUnavailable}),
			expectCondition: false,
		}),
		Entry("machine not ready, other error", testCaseHandleRateLimit{
			hm: &infrav1.HCloudMachine{
				Status: infrav1.HCloudMachineStatus{Ready: false},
			},
			err:             hcloud.Error{Code: hcloud.ErrorCodeConflict},
			functionName:    "TestFunction",
			errMsg:          "Test conflict error message",
			expectError:     fmt.Errorf("Test conflict error message: %w", hcloud.Error{Code: hcloud.ErrorCodeConflict}),
			expectCondition: false,
		}),
	)
})

var _ = Describe("findServer", func() {
	It("returns wrapped GetServer errors so callers can detect rate limits", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Spec: infrav1.HCloudMachineSpec{
				ProviderID: ptr.To("hcloud://1234567"),
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)

		rateLimitErr := hcloud.Error{
			Code:    hcloud.ErrorCodeRateLimitExceeded,
			Message: "rate limit exceeded for ip 48.49.48.49",
		}
		hcloudClient.On("GetServer", mock.Anything, int64(1234567)).Return(nil, rateLimitErr).Once()

		server, err := service.findServer(context.Background())
		Expect(server).To(BeNil())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to get server 1234567"))
		Expect(hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("returns wrapped ListServers errors so callers can detect rate limits", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		service.scope.HetznerCluster = &infrav1.HetznerCluster{
			ObjectMeta: metav1.ObjectMeta{
				Name: "test-cluster",
			},
		}

		rateLimitErr := hcloud.Error{
			Code:    hcloud.ErrorCodeRateLimitExceeded,
			Message: "rate limit exceeded for ip 48.49.48.49",
		}
		hcloudClient.On("ListServers", mock.Anything, mock.Anything).Return(nil, rateLimitErr).Once()

		server, err := service.findServer(context.Background())
		Expect(server).To(BeNil())
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to list servers"))
		Expect(hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})
})

var _ = Describe("Delete", func() {
	It("routes findServer rate-limit errors through handleRateLimit", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "my-machine",
				Namespace:         "default",
				DeletionTimestamp: &metav1.Time{Time: time.Now()},
			},
			Status: infrav1.HCloudMachineStatus{
				Ready: true,
			},
			Spec: infrav1.HCloudMachineSpec{
				ProviderID: ptr.To("hcloud://1234567"),
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)

		rateLimitErr := hcloud.Error{
			Code:    hcloud.ErrorCodeRateLimitExceeded,
			Message: "rate limit exceeded for ip 48.49.48.49",
		}
		hcloudClient.On("GetServer", mock.Anything, int64(1234567)).Return(nil, rateLimitErr).Once()

		res, err := service.Delete(context.Background())
		Expect(res).To(Equal(reconcile.Result{}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("failed to find server for deletion: failed to get server 1234567: rate limit exceeded for ip 48.49.48.49 (rate_limit_exceeded)"))
		Expect(hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded)).To(BeTrue())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.HetznerAPIReachableCondition, infrav1.RateLimitExceededReason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})
})

var _ = Describe("handleBootStateEnablingRescue", func() {
	It("sets HCloudTokenAvailable when GetAction returns unauthorized", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDEnableRescueSystem: 123456,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		hcloudClient.On("GetAction", mock.Anything, int64(123456)).Return(nil, fmt.Errorf("%w: invalid HCloud token", hcloudclient.ErrUnauthorized)).Once()

		res, err := service.handleBootStateEnablingRescue(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("marks HCloudTokenAvailable true when GetAction succeeds", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDEnableRescueSystem: 123456,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		hcloudClient.On("GetAction", mock.Anything, int64(123456)).Return(&hcloud.Action{
			ID:      123456,
			Status:  hcloud.ActionStatusRunning,
			Started: time.Now(),
		}, nil).Once()

		res, err := service.handleBootStateEnablingRescue(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Second}))
		Expect(v1beta1conditions.IsTrue(hcloudMachine, infrav1.HCloudTokenAvailableCondition)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudTokenAvailableV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("routes GetAction rate-limit errors through handleRateLimit", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDEnableRescueSystem: 123456,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		rateLimitErr := hcloud.Error{
			Code:    hcloud.ErrorCodeRateLimitExceeded,
			Message: "rate limit exceeded for ip 48.49.48.49",
		}
		hcloudClient.On("GetAction", mock.Anything, int64(123456)).Return(nil, rateLimitErr).Once()

		res, err := service.handleBootStateEnablingRescue(context.Background())

		Expect(res).To(Equal(reconcile.Result{}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(Equal("failed to get enabling rescue action: rate limit exceeded for ip 48.49.48.49 (rate_limit_exceeded)"))
		Expect(hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded)).To(BeTrue())
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.HetznerAPIReachableCondition, infrav1.RateLimitExceededReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudRateLimitExceededV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudRateLimitExceededV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("requeues after 5 seconds when PowerOnServer returns a locked error", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Spec: infrav1.HCloudMachineSpec{
				ProviderID: ptr.To("hcloud://1"),
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDEnableRescueSystem: actionDone,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		hcloudClient.On("PowerOnServer", mock.Anything, mock.Anything).Return(hcloud.Error{
			Code:    hcloud.ErrorCodeLocked,
			Message: "server is locked",
		}).Once()

		res, err := service.handleBootStateEnablingRescue(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Second}))
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.ServerProvisionedCondition, "PowerOnServerFailed")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudMachinePoweringOnServerFailedV1Beta2Reason)).To(BeTrue())
		Expect(hcloudMachine.Status.BootState).ToNot(Equal(infrav1.HCloudBootStateBootingToRescue))
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("sets HCloudTokenAvailable to false when PowerOnServer returns unauthorized", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Spec: infrav1.HCloudMachineSpec{
				ProviderID: ptr.To("hcloud://1"),
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDEnableRescueSystem: actionDone,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		hcloudClient.On("PowerOnServer", mock.Anything, mock.Anything).Return(
			fmt.Errorf("%w: invalid HCloud token", hcloudclient.ErrUnauthorized)).Once()

		res, err := service.handleBootStateEnablingRescue(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())
		Expect(hcloudMachine.Status.BootState).ToNot(Equal(infrav1.HCloudBootStateBootingToRescue))
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})
})

var _ = Describe("handleBootStateInitializing", func() {
	It("sets an error and remediates when the server create action finished with an error", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDCreateServer: 998877,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		hcloudClient.On("GetAction", mock.Anything, int64(998877)).Return(&hcloud.Action{
			ID:           998877,
			Status:       hcloud.ActionStatusError,
			Started:      time.Now().Add(-time.Minute),
			Finished:     time.Now(),
			ErrorCode:    "server_creation_failed",
			ErrorMessage: "server creation failed",
		}, nil).Once()

		res, err := service.handleBootStateInitializing(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))
		_, exists := service.scope.Machine.Annotations[clusterv1.RemediateMachineAnnotation]
		Expect(exists).To(BeTrue())
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.ServerProvisionedCondition, "CreationFailed")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudMachineServerCreationFailedV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("remediates when the server create action ID is not set", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)

		res, err := service.handleBootStateInitializing(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))
		_, exists := service.scope.Machine.Annotations[clusterv1.RemediateMachineAnnotation]
		Expect(exists).To(BeTrue())
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.ServerProvisionedCondition, "ActionIDCreateServerNotSet")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudMachineActionIDCreateServerNotSetV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("returns an error and marks GettingServerCreationStatusFailed when GetAction fails", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDCreateServer: 998877,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		hcloudClient.On("GetAction", mock.Anything, int64(998877)).Return(nil, fmt.Errorf("hcloud is down")).Once()

		res, err := service.handleBootStateInitializing(context.Background())

		Expect(res).To(Equal(reconcile.Result{}))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("GetAction failed"))
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.ServerProvisionedCondition, "GettingServerCreationStatusFailed")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition, metav1.ConditionUnknown, infrav1.HCloudMachineGettingServerCreationStatusFailedV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("marks HCloudTokenAvailable true when GetAction succeeds", func() {
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootStateSince: metav1.Now(),
				ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
					ActionIDCreateServer: 998877,
				},
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)
		hcloudClient.On("GetAction", mock.Anything, int64(998877)).Return(&hcloud.Action{
			ID:      998877,
			Status:  hcloud.ActionStatusRunning,
			Started: time.Now(),
		}, nil).Once()

		res, err := service.handleBootStateInitializing(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Second}))
		Expect(v1beta1conditions.IsTrue(hcloudMachine, infrav1.HCloudTokenAvailableCondition)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudTokenAvailableV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("sets HCloudTokenAvailable to false when EnableRescueSystem returns unauthorized", func() {
		hcloudClient := mocks.NewClient(GinkgoT())
		machineScope, err := scope.NewMachineScope(scope.MachineScopeParams{
			ClusterScopeParams: scope.ClusterScopeParams{
				Client:    testEnv.GetClient(),
				APIReader: testEnv.GetAPIReader(),

				HCloudClient: hcloudClient,
				Logger:       GinkgoLogr,

				Cluster: &clusterv1.Cluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "clustername",
						Namespace: "default",
					},
				},

				HetznerCluster: &infrav1.HetznerCluster{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "clustername",
						Namespace: "default",
					},
					Spec: infrav1.HetznerClusterSpec{
						HetznerSecret: infrav1.HetznerSecretRef{
							Name: "secretname",
							Key: infrav1.HetznerSecretKeyRef{
								SSHKey: "hcloud-ssh-key-name",
							},
						},
					},
				},

				HetznerSecret: &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "secretname",
						Namespace: "default",
					},
					Data: map[string][]byte{
						"hcloud-ssh-key-name": []byte("sshKey1"),
					},
				},
			},

			HCloudMachine: &infrav1.HCloudMachine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-machine",
					Namespace: "default",
				},
				Spec: infrav1.HCloudMachineSpec{
					ProviderID: ptr.To("hcloud://1"),
				},
				Status: infrav1.HCloudMachineStatus{
					BootStateSince: metav1.Now(),
					ExternalIDs: infrav1.HCloudMachineStatusExternalIDs{
						ActionIDCreateServer: actionDone,
					},
				},
			},
			Machine: &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-machine",
					Namespace: "default",
				},
			},
			SSHClientFactory: testEnv.HCloudSSHClientFactory,
		})
		Expect(err).To(BeNil())

		service := &Service{scope: machineScope}
		hcloudMachine := service.scope.HCloudMachine

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return([]*hcloud.SSHKey{
			{
				ID:   1,
				Name: "sshKey1",
			},
		}, nil).Once()
		hcloudClient.On("EnableRescueSystem", mock.Anything, mock.Anything, mock.Anything).Return(
			hcloud.ServerEnableRescueResult{}, fmt.Errorf("%w: invalid HCloud token", hcloudclient.ErrUnauthorized)).Once()

		res, err := service.handleBootStateInitializing(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})
})

var _ = Describe("handleBootStateRunningImageCommand", func() {
	It("remediates from BootStateSince alone when the machine has stopped answering over SSH", func() {
		// The machine has been in RunningImageCommand past the timeout. newTestService configures
		// no SSH access, so getSSHPrivateKey fails before any read over SSH; this passes only if
		// the handler remediates from BootStateSince first.
		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Status: infrav1.HCloudMachineStatus{
				BootState:      infrav1.HCloudBootStateRunningImageCommand,
				BootStateSince: metav1.NewTime(time.Now().Add(-21 * time.Minute)),
			},
		}
		hcloudClient := mocks.NewClient(GinkgoT())
		service := newTestService(hcloudMachine, hcloudClient)

		res, err := service.handleBootStateRunningImageCommand(context.Background())

		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))
		_, exists := service.scope.Machine.Annotations[clusterv1.RemediateMachineAnnotation]
		Expect(exists).To(BeTrue())
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.ServerProvisionedCondition, "RunningImageCommandTimedOut")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(hcloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudMachineRunningImageURLCommandTimedOutV1Beta2Reason)).To(BeTrue())
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})
})

var _ = Describe("getSSHKeys", func() {
	var (
		service      *Service
		hcloudClient *mocks.Client
	)

	BeforeEach(func() {
		hcloudClient = mocks.NewClient(GinkgoT())
		clusterScope, err := scope.NewClusterScope(scope.ClusterScopeParams{
			Client:       testEnv.GetClient(),
			APIReader:    testEnv.GetAPIReader(),
			HCloudClient: hcloudClient,
			Logger:       GinkgoLogr,

			Cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clustername",
					Namespace: "default",
				},
			},

			HetznerCluster: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clustername",
					Namespace: "default",
				},
				Spec: infrav1.HetznerClusterSpec{
					HetznerSecret: infrav1.HetznerSecretRef{
						Name: "secretname",
						Key: infrav1.HetznerSecretKeyRef{
							SSHKey: "hcloud-ssh-key-name",
						},
					},
				},
			},

			HetznerSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secretname",
					Namespace: "default",
				},
				Data: map[string][]byte{
					"hcloud-ssh-key-name": []byte("sshKey1"),
				},
			},
		})
		Expect(err).To(BeNil())

		service = &Service{
			scope: &scope.MachineScope{
				ClusterScope: *clusterScope,
				HCloudMachine: &infrav1.HCloudMachine{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-machine",
						Namespace: "default",
					},
				},
				SSHClientFactory: testEnv.HCloudSSHClientFactory,
			},
		}
	})

	AfterEach(func() {
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
	})

	It("uses HCloudMachine.Spec.SSHKeys if present", func() {
		By("populating the HCloudMachine.Spec.SSHKeys")
		service.scope.HCloudMachine.Spec.SSHKeys = []infrav1.SSHKey{
			{
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
			{
				Name:        "sshKey3",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:4f",
			},
		}

		By("ensuring that the mocked hcloud client returns all the ssh keys")
		sshKeysByHCloudClient := []*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
			{
				ID:          2,
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
			{
				ID:          3,
				Name:        "sshKey3",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:4f",
			},
		}

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return(sshKeysByHCloudClient, nil)

		By("ensuring that the getSSHKeys method returns all the referenced ssh keys")
		caphSSHKeys, hcloudSSHKeys, err := service.getSSHKeys(context.Background())
		Expect(err).To(BeNil())

		Expect(caphSSHKeys).To(ConsistOf([]infrav1.SSHKey{
			{
				Name: "sshKey1",
			},
			{
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
			{
				Name:        "sshKey3",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:4f",
			},
		}))

		Expect(hcloudSSHKeys).To(ConsistOf(sshKeysByHCloudClient))
	})

	It("falls back to HetznerCluster.Spec.SSHKeys.HCloud, if HCloudMachine.Spec.SSHKeys is empty", func() {
		By("populating the HCloudMachine.Spec.SSHKeys")
		service.scope.HetznerCluster.Spec.SSHKeys.HCloud = []infrav1.SSHKey{
			{
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
			{
				Name:        "sshKey3",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:4f",
			},
		}

		By("ensuring that the mocked hcloud client returns all the ssh keys")
		sshKeysByHCloudClient := []*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
			{
				ID:          2,
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
			{
				ID:          3,
				Name:        "sshKey3",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:4f",
			},
		}

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return(sshKeysByHCloudClient, nil)

		By("ensuring that the getSSHKeys method returns all the referenced ssh keys")
		caphSSHKeys, hcloudSSHKeys, err := service.getSSHKeys(context.Background())
		Expect(err).To(BeNil())

		Expect(caphSSHKeys).To(ConsistOf([]infrav1.SSHKey{
			{
				Name: "sshKey1",
			},
			{
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
			{
				Name:        "sshKey3",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:4f",
			},
		}))

		Expect(hcloudSSHKeys).To(ConsistOf(sshKeysByHCloudClient))
	})

	It("one of the ssh key defined in HCloudMachine.Spec.SSHKeys is not present in hcloud", func() {
		By("populating the HCloudMachine.Spec.SSHKeys")
		service.scope.HCloudMachine.Spec.SSHKeys = []infrav1.SSHKey{
			{
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
			{
				Name:        "sshKey3",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:4f",
			},
		}

		By("ensuring that the mocked hcloud client doesn't return one of the ssh key")
		sshKeysByHCloudClient := []*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
			{
				ID:          2,
				Name:        "sshKey2",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:2f",
			},
		}

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return(sshKeysByHCloudClient, nil)

		By("ensuring that the getSSHKeys method fails")
		_, _, err := service.getSSHKeys(context.Background())
		Expect(err).ToNot(BeNil())
	})

	It("adds secret SSH key if not already present", func() {
		// no machine keys, secretKey should be added

		sshKeysByHCloudClient := []*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
		}

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return(sshKeysByHCloudClient, nil)

		caphKeys, hcloudSSHKeys, err := service.getSSHKeys(context.Background())
		Expect(err).ToNot(HaveOccurred())

		Expect(caphKeys).To(ConsistOf([]infrav1.SSHKey{
			{
				Name: "sshKey1",
			},
		}))

		Expect(hcloudSSHKeys).To(ConsistOf(sshKeysByHCloudClient))
	})

	It("does not duplicate secret SSH key if already in list", func() {
		sshKeyName := "sshKey1"
		sshKeyFingerprint := "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f"

		service.scope.HCloudMachine.Spec.SSHKeys = []infrav1.SSHKey{
			{
				Name:        sshKeyName,
				Fingerprint: sshKeyFingerprint,
			},
		}

		sshKeysByHCloudClient := []*hcloud.SSHKey{
			{
				ID:          1,
				Name:        sshKeyName,
				Fingerprint: sshKeyFingerprint,
			},
		}

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return(sshKeysByHCloudClient, nil)

		caphKeys, hcloudSSHKeys, err := service.getSSHKeys(context.Background())
		Expect(err).ToNot(HaveOccurred())

		Expect(caphKeys).To(ConsistOf([]infrav1.SSHKey{
			{
				Name:        sshKeyName,
				Fingerprint: sshKeyFingerprint,
			},
		}))

		Expect(hcloudSSHKeys).To(ConsistOf(sshKeysByHCloudClient))
	})
})

var _ = Describe("Reconcile", func() {
	var (
		service      *Service
		testNs       *corev1.Namespace
		hcloudClient *mocks.Client
	)

	testScheme := runtime.NewScheme()
	err := infrav1.AddToScheme(testScheme)
	Expect(err).To(BeNil())

	BeforeEach(func() {
		hcloudClient = mocks.NewClient(GinkgoT())
		var finish func()
		testNs, finish, err = testEnv.ResetAndCreateNamespace(ctx, "server-reconcile")
		defer finish()
		Expect(err).To(BeNil())

		clusterScope, err := scope.NewClusterScope(scope.ClusterScopeParams{
			Client:       testEnv.GetClient(),
			APIReader:    testEnv.GetAPIReader(),
			HCloudClient: hcloudClient,
			Logger:       GinkgoLogr,

			Cluster: &clusterv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clustername",
					Namespace: testNs.Name,
				},
			},

			HetznerCluster: &infrav1.HetznerCluster{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "clustername",
					Namespace: testNs.Name,
				},
				Spec: infrav1.HetznerClusterSpec{
					HetznerSecret: infrav1.HetznerSecretRef{
						Name: "secretname",
						Key: infrav1.HetznerSecretKeyRef{
							SSHKey: "hcloud-ssh-key-name",
						},
					},
					SSHKeys: infrav1.HetznerSSHKeys{
						HCloud: []infrav1.SSHKey{},
						RobotRescueSecretRef: infrav1.SSHSecretRef{
							Name: "rescue-ssh-secret",
							Key: infrav1.SSHSecretKeyRef{
								Name:       "sshkey-name",
								PublicKey:  "public-key",
								PrivateKey: "private-key",
							},
						},
					},
				},
			},

			HetznerSecret: &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "secretname",
					Namespace: testNs.Name,
				},
				Data: map[string][]byte{
					"hcloud-ssh-key-name": []byte("sshKey1"),
				},
			},
		})

		Expect(err).To(BeNil())

		err = testEnv.Create(ctx, helpers.GetDefaultSSHSecret("rescue-ssh-secret", testNs.Name))
		Expect(err).To(BeNil())

		hcloudMachine := &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: testNs.Name,
			},
			Spec: infrav1.HCloudMachineSpec{
				Type:      "cpx22",
				ImageName: "ubuntu-24.04",
				SSHKeys: []infrav1.SSHKey{
					{
						Name:        "sshKey1",
						Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
					},
				},
			},
		}
		Expect(testEnv.Create(ctx, hcloudMachine)).ShouldNot(HaveOccurred())
		Eventually(func() error {
			return testEnv.Get(ctx, client.ObjectKeyFromObject(hcloudMachine), hcloudMachine)
		}).Should(Succeed())
		Expect(hcloudMachine.Kind).To(Equal("HCloudMachine"))

		capiMachine := &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: testNs.Name,
			},
			Spec: clusterv1.MachineSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: infrav1.GroupVersion.Group,
					Name:     hcloudMachine.Name,
					Kind:     hcloudMachine.Kind,
				},
				Bootstrap: clusterv1.Bootstrap{
					ConfigRef: clusterv1.ContractVersionedObjectReference{
						APIGroup: "bootstrap.cluster.x-k8s.io",
						Kind:     "KubeadmConfig",
						Name:     "my-config",
					},
				},
				ClusterName:   "clustername",
				FailureDomain: "nbg1",
			},
		}
		Expect(testEnv.Create(ctx, capiMachine)).ShouldNot(HaveOccurred())

		err = controllerutil.SetOwnerReference(capiMachine, hcloudMachine, testEnv.Scheme())
		Expect(err).ShouldNot(HaveOccurred())

		service = &Service{
			scope: &scope.MachineScope{
				ClusterScope:     *clusterScope,
				Machine:          capiMachine,
				HCloudMachine:    hcloudMachine,
				SSHClientFactory: testEnv.HCloudSSHClientFactory,
			},
		}
		service.scope.Client = testEnv.Client

		Eventually(func() error {
			capiMachine, err = util.GetOwnerMachine(ctx, service.scope.Client,
				service.scope.HCloudMachine.ObjectMeta)
			if err != nil {
				return err
			}
			Expect(capiMachine).NotTo(BeNil())
			return nil
		})
	})

	AfterEach(func() {
		Expect(hcloudClient.AssertExpectations(GinkgoT())).To(BeTrue())
		Expect(testEnv.Cleanup(ctx, testNs)).To(Succeed())
	})

	It("sets the region in status of hcloudMachine, by fetching the failure domain from machine.spec", func() {
		By("calling reconcile")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring the region is set in the status of hcloudMachine")
		Expect(service.scope.HCloudMachine.Status.Region).To(Equal(infrav1.Region("nbg1")))

		By("ensuring the BootstrapReady condition is marked as false")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.BootstrapReadyCondition, infrav1.BootstrapNotReadyReason)).To(BeTrue())

		By("ensuring the v1beta2 ServerCreated condition is false with WaitingForBootstrapData reason")
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerCreatedV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudMachineServerWaitingForBootstrapDataV1Beta2Reason)).To(BeTrue())
		Expect(scope.SetHCloudMachineV1Beta2SummaryCondition(service.scope.HCloudMachine)).To(Succeed())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, clusterv1beta1.ReadyV1Beta2Condition, metav1.ConditionFalse, clusterv1beta1.NotReadyV1Beta2Reason)).To(BeTrue())
	})

	It("sets the region in status of hcloudMachine, by fetching the failure domain from cluster.status if machine.spec.failureDomain is empty", func() {
		By("setting the failure domain in cluster.status")
		service.scope.Machine.Spec = clusterv1.MachineSpec{}
		service.scope.Cluster.Status.FailureDomains = []clusterv1.FailureDomain{
			{Name: "nbg1"},
		}

		By("calling reconcile")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring the region is set in the status of hcloudMachine")
		Expect(service.scope.HCloudMachine.Status.Region).To(Equal(infrav1.Region("nbg1")))
	})

	It("sets the CreateMachineError if the ProviderID is set on the HCloudMachine but the actual server was not found in the cloud", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		By("setting the ProviderID on the HCloudMachine")
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://1234567")
		err = testEnv.Update(ctx, service.scope.HCloudMachine)
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		By("ensuring that the hcloud client returns both server and error as nil")
		hcloudClient.On("GetServer", mock.Anything, int64(1234567)).Return(nil, nil)
		hcloudClient.On("ListServers", mock.Anything, mock.Anything).Return(nil, nil)

		By("reconciling once: the pre-BootState migration path sets BootingToRealOS without calling GetServer")
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))

		By("reconciling again: BootingToRealOS calls GetServer, which reports the server as gone")
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("validating if HCloudBootStateProvisioningFailed was set on HCloudMachine object")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateProvisioningFailed))
	})

	It("transitions the BootStrate from BootStateUnset -> BootStateBootingToRealOS -> BootStateOperatingSystemRunning (imageName)", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(&hcloud.ServerType{
			Architecture: hcloud.ArchitectureX86,
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			ListOpts: hcloud.ListOpts{
				LabelSelector: "caph-image-name==ubuntu-24.04",
			},
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{
			{
				ID:   123456,
				Name: "ubuntu",
			},
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			Name:         "ubuntu-24.04",
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{}, nil)

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return([]*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
		}, nil)

		hcloudClient.On("CreateServer", mock.Anything, mock.MatchedBy(func(opts hcloud.ServerCreateOpts) bool {
			// an imageName machine must be created with StartAfterCreate=true, so it boots
			// the real image directly and never goes through the rescue system
			return opts.StartAfterCreate != nil && *opts.StartAfterCreate
		})).Return(hcloud.ServerCreateResult{
			Server: &hcloud.Server{
				ID:     1,
				Name:   "my-machine",
				Status: hcloud.ServerStatusInitializing,
			},
			Action: &hcloud.Action{ID: 998877},
		}, nil)

		By("calling reconcile")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))

		By("ensuring the bootstate has transitioned to BootStateBootingToRealOS")

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))

		By("reconciling again")
		hcloudClient.On("GetServer", mock.Anything, mock.Anything).Return(&hcloud.Server{
			ID:     1,
			Name:   "my-machine",
			Status: hcloud.ServerStatusRunning,
		}, nil)

		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateOperatingSystemRunning))

		By("ensuring the bootstate has transitioned to BootStateOperatingSystemRunning once the server's status changes to running")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateOperatingSystemRunning))
	})

	It("recovers from a uniqueness error on CreateServer by adopting the existing server", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(&hcloud.ServerType{
			Architecture: hcloud.ArchitectureX86,
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			ListOpts: hcloud.ListOpts{
				LabelSelector: "caph-image-name==ubuntu-24.04",
			},
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{
			{
				ID:   123456,
				Name: "ubuntu",
			},
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			Name:         "ubuntu-24.04",
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{}, nil)

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return([]*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
		}, nil)

		By("simulating a previous reconcile that created the server but never persisted ProviderID")
		hcloudClient.On("CreateServer", mock.Anything, mock.Anything).Return(hcloud.ServerCreateResult{}, hcloud.Error{
			Code:    hcloud.ErrorCodeUniquenessError,
			Message: "server name is already used",
		})
		hcloudClient.On("ListServers", mock.Anything, hcloud.ServerListOpts{Name: "my-machine"}).Return([]*hcloud.Server{
			{
				ID:     42,
				Name:   "my-machine",
				Status: hcloud.ServerStatusRunning,
			},
		}, nil)

		By("calling reconcile")
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring the existing server was adopted instead of failing forever")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))
		Expect(*service.scope.HCloudMachine.Spec.ProviderID).To(Equal("hcloud://42"))
		Expect(v1beta1conditions.IsTrue(service.scope.HCloudMachine, infrav1.ServerCreateSucceededCondition)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerCreatedV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudMachineServerCreatedV1Beta2Reason)).To(BeTrue())
	})

	It("requeues to retry when a uniqueness error on CreateServer cannot be resolved by adoption", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(&hcloud.ServerType{
			Architecture: hcloud.ArchitectureX86,
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			ListOpts: hcloud.ListOpts{
				LabelSelector: "caph-image-name==ubuntu-24.04",
			},
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{
			{
				ID:   123456,
				Name: "ubuntu",
			},
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			Name:         "ubuntu-24.04",
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{}, nil)

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return([]*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
		}, nil)

		By("simulating a uniqueness error where the recovery lookup finds no matching server")
		hcloudClient.On("CreateServer", mock.Anything, mock.Anything).Return(hcloud.ServerCreateResult{}, hcloud.Error{
			Code:    hcloud.ErrorCodeUniquenessError,
			Message: "server name is already used",
		})
		hcloudClient.On("ListServers", mock.Anything, hcloud.ServerListOpts{Name: "my-machine"}).Return([]*hcloud.Server{}, nil)

		By("calling reconcile")
		result, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring the machine requeues to retry instead of being marked irrecoverable")
		Expect(result.RequeueAfter).To(Equal(10 * time.Minute))
		Expect(v1beta1conditions.IsFalse(service.scope.HCloudMachine, infrav1.ServerCreateSucceededCondition)).To(BeTrue())
		Expect(v1beta1conditions.GetReason(service.scope.HCloudMachine, infrav1.ServerCreateSucceededCondition)).
			To(Equal(infrav1.ServerCreateFailedReason))
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerCreatedV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudMachineServerCreationFailedV1Beta2Reason)).To(BeTrue())
		Expect(v1beta1conditions.GetMessage(service.scope.HCloudMachine, infrav1.ServerCreateSucceededCondition)).
			To(ContainSubstring("could not be adopted"))
	})

	It("recovers from a uniqueness error on CreateServer by adopting the existing server (imageURL)", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(&hcloud.ServerType{
			Architecture: hcloud.ArchitectureX86,
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			ListOpts: hcloud.ListOpts{
				LabelSelector: "caph-image-name==ubuntu-24.04",
			},
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{
			{
				ID:   123456,
				Name: "ubuntu",
			},
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			Name:         "ubuntu-24.04",
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{}, nil)

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return([]*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
		}, nil)

		By("simulating a previous reconcile that created the server but never persisted ProviderID")
		hcloudClient.On("CreateServer", mock.Anything, mock.MatchedBy(func(opts hcloud.ServerCreateOpts) bool {
			// an imageURL machine must be created powered off, so its first boot goes into the rescue system
			return opts.StartAfterCreate != nil && !*opts.StartAfterCreate
		})).Return(hcloud.ServerCreateResult{}, hcloud.Error{
			Code:    hcloud.ErrorCodeUniquenessError,
			Message: "server name is already used",
		})
		hcloudClient.On("ListServers", mock.Anything, hcloud.ServerListOpts{Name: "my-machine"}).Return([]*hcloud.Server{
			{
				ID:     42,
				Name:   "my-machine",
				Status: hcloud.ServerStatusOff,
			},
		}, nil)

		By("calling reconcile")
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring the existing server was adopted, with the create action treated as already finished")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateInitializing))
		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDCreateServer).To(Equal(int64(actionDone)))
		Expect(*service.scope.HCloudMachine.Spec.ProviderID).To(Equal("hcloud://42"))
		Expect(v1beta1conditions.IsTrue(service.scope.HCloudMachine, infrav1.ServerCreateSucceededCondition)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerCreatedV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudMachineServerCreatedV1Beta2Reason)).To(BeTrue())

		By("reconciling again: handleBootStateInitializing must not wait on a create action, since ActionIDCreateServer is already actionDone")
		// On release-1.1 Reconcile fetches the live server at the top for every BootState, so the
		// second reconcile looks the adopted server up by its provider ID.
		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(&hcloud.Server{
			ID:     42,
			Name:   "my-machine",
			Status: hcloud.ServerStatusOff,
		}, nil).Maybe()
		hcloudClient.On("EnableRescueSystem", mock.Anything, mock.Anything, mock.Anything).Return(
			hcloud.ServerEnableRescueResult{
				Action: &hcloud.Action{
					ID:     334455,
					Status: hcloud.ActionStatusRunning,
				},
			}, nil).Once()
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateEnablingRescue))
	})

	It("transitions to BootStateOperatingSystemRunning (imageURL)", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(&hcloud.ServerType{
			Architecture: hcloud.ArchitectureX86,
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			ListOpts: hcloud.ListOpts{
				LabelSelector: "caph-image-name==ubuntu-24.04",
			},
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{
			{
				ID:   123456,
				Name: "ubuntu",
			},
		}, nil)

		hcloudClient.On("ListImages", mock.Anything, hcloud.ImageListOpts{
			Name:         "ubuntu-24.04",
			Architecture: []hcloud.Architecture{hcloud.ArchitectureX86},
		}).Return([]*hcloud.Image{}, nil)

		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return([]*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
		}, nil)

		hcloudClient.On("CreateServer", mock.Anything, mock.MatchedBy(func(opts hcloud.ServerCreateOpts) bool {
			// an imageURL machine must be created powered off, so its first boot goes into the rescue system
			return opts.StartAfterCreate != nil && !*opts.StartAfterCreate
		})).Return(hcloud.ServerCreateResult{
			Server: &hcloud.Server{
				ID:     1,
				Name:   "my-machine",
				Status: hcloud.ServerStatusInitializing,
				// The public IPv4 is needed, because provisioning connects to the server via ssh.
				PublicNet: hcloud.ServerPublicNet{
					IPv4: hcloud.ServerPublicNetIPv4{IP: net.ParseIP("1.2.3.4")},
				},
			},
			Action: &hcloud.Action{ID: 998877},
		}, nil)

		By("calling reconcile")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateInitializing))

		By("ensuring the bootstate has transitioned to Initializing and the server create action is stored")

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateInitializing))
		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDCreateServer).To(Equal(int64(998877)))

		By("reconciling again: server create action not finished yet")
		startTime := time.Now()
		hcloudClient.On("GetAction", mock.Anything, int64(998877)).Return(
			&hcloud.Action{
				ID:      998877,
				Status:  hcloud.ActionStatusRunning,
				Started: startTime,
			}, nil).Once()
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateInitializing))

		By("ensuring the bootstate stays Initializing while the server create action is running")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateInitializing))

		By("reconciling again: server create action finished, rescue system gets enabled")
		hcloudClient.On("GetAction", mock.Anything, int64(998877)).Return(
			&hcloud.Action{
				ID:       998877,
				Status:   hcloud.ActionStatusSuccess,
				Started:  startTime,
				Finished: time.Now(),
			}, nil).Once()
		hcloudClient.On("EnableRescueSystem", mock.Anything, mock.Anything, mock.Anything).Return(
			hcloud.ServerEnableRescueResult{
				Action: &hcloud.Action{
					ID:           334455,
					Status:       hcloud.ActionStatusRunning,
					Command:      "",
					Progress:     0,
					Started:      startTime,
					Finished:     time.Time{},
					ErrorCode:    "",
					ErrorMessage: "",
					Resources:    []*hcloud.ActionResource{},
				},
				RootPassword: "",
			}, nil).Once()
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateEnablingRescue))

		By("ensuring the bootstate has transitioned to EnablingRescue")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateEnablingRescue))

		By("reconcile again: enable rescue action finished ---------------------------")
		hcloudClient.On("GetAction", mock.Anything, int64(334455)).Return(
			&hcloud.Action{
				ID:           334455,
				Status:       hcloud.ActionStatusSuccess,
				Command:      "",
				Progress:     0,
				Started:      startTime,
				Finished:     time.Now(),
				ErrorCode:    "",
				ErrorMessage: "",
				Resources:    []*hcloud.ActionResource{},
			}, nil,
		)
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateEnablingRescue))

		By("ensuring the bootstate stays EnablingRescue until the server is powered on")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateEnablingRescue))

		By("reconcile again: server gets powered on ---------------------------------")
		hcloudClient.On("PowerOnServer", mock.Anything, mock.Anything).Return(nil).Once()
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRescue))

		By("ensuring the bootstate has transitioned to BootingToRescue")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRescue))

		By("reconcile again --------------------------------------------------------")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			StdOut: "rescue",
			StdErr: "",
			Err:    nil,
		})
		startImageURLCommandMock := testEnv.HCloudSSHClient.On("StartImageURLCommand", mock.Anything, mock.Anything, mock.Anything, mock.Anything, "my-machine", []string{"sda"}).Return(0, "", nil)
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))

		By("ensuring the bootstate has transitioned to RunningImageCommand")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))
		startImageURLCommandMock.Parent.AssertNumberOfCalls(GinkgoT(), "StartImageURLCommand", 1)

		By("reconcile again --------------------------------------------------------")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			StdOut: "rescue",
			StdErr: "",
			Err:    nil,
		})
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFinishedSuccessfully, "output-of-image-url-command", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return(`{"status":"Succeeded"}`, nil).Once()
		testEnv.HCloudSSHClient.On("Reboot", mock.Anything).Return(sshclient.Output{
			Err:    nil,
			StdOut: "ok",
			StdErr: "",
		})
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))

		By("ensuring the bootstate has transitioned to BootingToRealOS")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))

		By("reconcile again --------------------------------------------------------")
		hcloudClient.On("GetServer", mock.Anything, mock.Anything).Return(&hcloud.Server{
			ID:            1,
			Name:          "hcloudmachinenameWithRescueEnabled",
			RescueEnabled: true,
			Status:        hcloud.ServerStatusRunning,
		}, nil).Once()
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateOperatingSystemRunning))
		By("ensuring the bootstate has transitioned to OperatingSystemRunning")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateOperatingSystemRunning))

		getServerCalls := 0
		for _, call := range hcloudClient.Calls {
			if call.Method == "GetServer" {
				getServerCalls++
			}
		}
		GinkgoWriter.Printf("GetServer was called %d times during provisioning (imageURL)\n", getServerCalls)
		Expect(getServerCalls).To(BeNumerically("<=", 1), "GetServer should not be called more than 1 time during imageURL provisioning")
	})

	It("ignores status in output.json when IMAGE_URL_DONE in stdout", func() {
		By("setting bootstrap data ready and machine in RunningImageCommand state")
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateRunningImageCommand
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in RunningImageCommand, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: command finished but output.json reports failure")
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFinishedSuccessfully, "logfile", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return(`{"status":"Failed","message":"disk full"}`, nil).Once()
		testEnv.HCloudSSHClient.On("Reboot", mock.Anything).Return(sshclient.Output{
			Err:    nil,
			StdOut: "ok",
			StdErr: "",
		})

		By("reconciling")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring machine proceeds to BootingToRealOS despite status:Failed in output.json")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))

		By("ensuring ServerProvisionedCondition reflects the successful transition, not a failure")
		c := v1beta1conditions.Get(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition)
		Expect(c).ToNot(BeNil())
		Expect(c.Reason).To(Equal(string(infrav1.HCloudBootStateBootingToRealOS)))
	})

	It("propagates the message from output.json into ServerProvisionedCondition while the command is still running", func() {
		By("setting bootstrap data ready and machine in RunningImageCommand state")
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateRunningImageCommand
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in RunningImageCommand, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: command still running, output.json has a progress message")
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateRunning, "", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return(`{"message":"downloading image 42%"}`, nil).Once()

		By("reconciling")
		result, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(Equal(requeueImmediately))

		By("ensuring the machine stays in RunningImageCommand")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))

		By("ensuring ServerProvisionedCondition message reflects output.json's message field")
		c := v1beta1conditions.Get(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition)
		Expect(c).ToNot(BeNil())
		Expect(c.Message).To(Equal("downloading image 42%"))
		Expect(c.Reason).To(Equal("CustomProvisionerRunning"))

		c2 := v1beta2conditions.Get(service.scope.HCloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition)
		Expect(c2).ToNot(BeNil())
		Expect(c2.Message).To(Equal("downloading image 42%"))
		Expect(c2.Reason).To(Equal(infrav1.HCloudMachineCustomProvisionerRunningV1Beta2Reason))
	})

	It("falls back to the default running message when output.json is empty", func() {
		By("setting bootstrap data ready and machine in RunningImageCommand state")
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateRunningImageCommand
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in RunningImageCommand, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: command still running, output.json not written yet")
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateRunning, "", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return("", nil).Once()

		By("reconciling")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring ServerProvisionedCondition falls back to the default message")
		c := v1beta1conditions.Get(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition)
		Expect(c).ToNot(BeNil())
		Expect(c.Message).To(Equal("custom provisioner running"))
	})

	It("requeues without erroring when reading output.json fails while the command is running", func() {
		By("setting bootstrap data ready and machine in RunningImageCommand state")
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateRunningImageCommand
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in RunningImageCommand, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: command running, but reading output.json fails")
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateRunning, "", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return("", fmt.Errorf("ssh connection lost")).Once()

		By("reconciling")
		result, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(Equal(requeueImmediately))

		By("ensuring the machine stays in RunningImageCommand")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))
	})

	It("requeues without erroring when output.json is malformed while the command is running", func() {
		By("setting bootstrap data ready and machine in RunningImageCommand state")
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateRunningImageCommand
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in RunningImageCommand, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: command running, output.json is malformed JSON")
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateRunning, "", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return(`{"message":`, nil).Once()

		By("reconciling")
		result, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(Equal(requeueImmediately))

		By("ensuring the machine stays in RunningImageCommand")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))
	})

	It("returns an error and does not remediate when output.json is malformed after the command failed", func() {
		By("setting bootstrap data ready and machine in RunningImageCommand state")
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateRunningImageCommand
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in RunningImageCommand, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: command failed, output.json is malformed JSON")
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFailed, "some logs", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return(`{"message":`, nil).Once()

		By("reconciling")
		_, err := service.Reconcile(ctx)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to parse"))

		By("ensuring the machine did not transition and was not marked for remediation")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))
	})

	It("uses the message from output.json when the command failed", func() {
		By("setting bootstrap data ready and machine in RunningImageCommand state")
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateRunningImageCommand
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in RunningImageCommand, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: command failed, output.json has a message")
		testEnv.HCloudSSHClient.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFailed, "some logs", nil)
		testEnv.HCloudSSHClient.On("ReadOutputJSON", mock.Anything).Return(`{"message":"disk full"}`, nil).Once()

		By("reconciling")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring ServerProvisionedCondition carries the message from output.json")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "CustomProvisionerFailed")).To(BeTrue())
		c := v1beta1conditions.Get(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition)
		Expect(c).ToNot(BeNil())
		Expect(c.Message).To(Equal("disk full"))
	})

	It("never calls GetServer while waiting for SSH in BootingToRescue, including after an ECONNREFUSED retry", func() {
		By("setting bootstrap data ready and machine in BootingToRescue state")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateBootingToRescue
		service.scope.HCloudMachine.Status.BootStateSince = metav1.Now()

		// This state connects to the server over SSH, and getSSHClient reads the target IP from
		// Status.Addresses. The full provisioning flow fills that in at server creation; this test
		// starts in BootingToRescue, so it sets Status.Addresses directly.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}

		By("mocking SSH: connection refused, server has not rebooted into rescue yet")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			Err: syscall.ECONNREFUSED,
		}).Once()

		By("reconciling: still waiting for the reboot into rescue")
		result, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(result.RequeueAfter).To(Equal(requeueImmediately))
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRescue))

		By("mocking SSH: rescue system now reachable")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			StdOut: "rescue",
		})
		startImageURLCommandMock := testEnv.HCloudSSHClient.On("StartImageURLCommand", mock.Anything, mock.Anything, mock.Anything, mock.Anything, "my-machine", []string{"sda"}).Return(0, "", nil)

		By("reconciling again: rescue system reachable, custom provisioner starts")
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))
		startImageURLCommandMock.Parent.AssertNumberOfCalls(GinkgoT(), "StartImageURLCommand", 1)

		By("ensuring GetServer was never called")
		hcloudClient.AssertNotCalled(GinkgoT(), "GetServer", mock.Anything, mock.Anything)
	})

	// The specs below cover the retry of the rescue boot. They all start in the middle of the
	// imageURL flow, so they share this setup.
	setupImageURLMachineInState := func(bootState infrav1.HCloudBootState, sinceBootState time.Duration) {
		Expect(testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})).To(Succeed())
		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-test.sh"
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://42")
		service.scope.HCloudMachine.Status.BootState = bootState
		service.scope.HCloudMachine.Status.BootStateSince = metav1.NewTime(time.Now().Add(-sinceBootState))

		// BootingToRescue connects to the server over SSH, and getSSHClient reads the target IP
		// from Status.Addresses. The full provisioning flow fills that in at server creation.
		service.scope.HCloudMachine.Status.Addresses = []clusterv1beta1.MachineAddress{
			{Type: clusterv1beta1.MachineExternalIP, Address: "1.2.3.4"},
		}
	}

	isRemediated := func() bool {
		_, exists := service.scope.Machine.Annotations[clusterv1.RemediateMachineAnnotation]
		return exists
	}

	hasEvent := func(reason string) bool {
		eventList := &corev1.EventList{}
		if err := testEnv.List(ctx, eventList, client.InNamespace(testNs.Name)); err != nil {
			return false
		}
		for _, event := range eventList.Items {
			if event.Reason == reason && event.InvolvedObject.Name == service.scope.HCloudMachine.Name {
				return true
			}
		}
		return false
	}

	It("keeps waiting for SSH in BootingToRescue while the grace period has not passed", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStateBootingToRescue, 60*time.Second)

		By("mocking SSH: connection refused, the server has not reached the rescue system yet")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			Err: syscall.ECONNREFUSED,
		})

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res.RequeueAfter).To(Equal(requeueImmediately))

		By("ensuring the machine stays in BootingToRescue and no power-cycle was started")
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRescue))
		Expect(service.scope.HCloudMachine.Status.RescuePowerCycleCount).To(Equal(int32(0)))
		Expect(isRemediated()).To(BeFalse())
		hcloudClient.AssertNotCalled(GinkgoT(), "GetServer", mock.Anything, mock.Anything)
		hcloudClient.AssertNotCalled(GinkgoT(), "PowerOffServer", mock.Anything, mock.Anything)
	})

	It("power-cycles instead of remediating when the rescue system stays unreachable", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStateBootingToRescue, 100*time.Second)

		By("mocking GetServer: retryRescueBoot fetches a diagnostic snapshot of the live state")
		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(&hcloud.Server{
			ID:            42,
			Status:        hcloud.ServerStatusRunning,
			RescueEnabled: true,
		}, nil).Once()

		By("reconciling: the grace period has passed, so the server gets power-cycled")
		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res.RequeueAfter).To(Equal(requeueImmediately))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStatePowerCyclingToRescue))
		Expect(isRemediated()).To(BeFalse())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "RetryingRescueBoot")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition,
			metav1.ConditionFalse, infrav1.HCloudMachineRetryingRescueBootV1Beta2Reason)).To(BeTrue())

		By("ensuring the diagnostic snapshot cost exactly one hcloud API call, not one per waiting reconcile")
		hcloudClient.AssertNumberOfCalls(GinkgoT(), "GetServer", 1)
	})

	It("reports RescueRetrySucceeded exactly once when rescue is reached after a power-cycle", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStateBootingToRescue, 10*time.Second)
		service.scope.HCloudMachine.Status.RescuePowerCycleCount = 1
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem = actionDone

		By("mocking SSH: the rescue system answers this time")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			StdOut: "rescue",
		})
		testEnv.HCloudSSHClient.On("StartImageURLCommand", mock.Anything, mock.Anything, mock.Anything, mock.Anything, "my-machine", []string{"sda"}).Return(0, "", nil)

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 10 * time.Second}))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))
		Expect(isRemediated()).To(BeFalse())

		By("ensuring the recovery is visible as a dedicated event")
		Eventually(func() bool {
			return hasEvent("RescueRetrySucceeded")
		}, 10*time.Second, time.Second).Should(BeTrue())

		By("ensuring the marker is consumed, so a StartImageURLCommand retry wouldn't re-report it")
		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem).To(Equal(int64(0)))
	})

	It("does not re-report RescueRetrySucceeded on a StartImageURLCommand retry", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStateBootingToRescue, 10*time.Second)
		service.scope.HCloudMachine.Status.RescuePowerCycleCount = 1
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem = actionDone

		By("mocking SSH: the rescue system answers, but StartImageURLCommand fails transiently")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			StdOut: "rescue",
		})
		testEnv.HCloudSSHClient.On("StartImageURLCommand", mock.Anything, mock.Anything, mock.Anything, mock.Anything, "my-machine", []string{"sda"}).
			Return(0, "", fmt.Errorf("temporary network error")).Once()

		_, err := service.Reconcile(ctx)
		Expect(err).ToNot(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRescue))

		By("ensuring the first attempt already consumed the marker")
		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem).To(Equal(int64(0)))

		By("reconciling again: StartImageURLCommand succeeds this time")
		testEnv.HCloudSSHClient.On("StartImageURLCommand", mock.Anything, mock.Anything, mock.Anything, mock.Anything, "my-machine", []string{"sda"}).Return(0, "", nil)
		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 10 * time.Second}))
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateRunningImageCommand))

		By("ensuring RescueRetrySucceeded fired exactly once across both reconciles")
		eventList := &corev1.EventList{}
		Expect(testEnv.List(ctx, eventList, client.InNamespace(testNs.Name))).To(Succeed())
		count := 0
		for _, event := range eventList.Items {
			if event.Reason == "RescueRetrySucceeded" && event.InvolvedObject.Name == service.scope.HCloudMachine.Name {
				count += int(event.Count)
			}
		}
		Expect(count).To(Equal(1))
	})

	It("remediates when the rescue system stays unreachable after the power-cycle", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStateBootingToRescue, 100*time.Second)
		service.scope.HCloudMachine.Status.RescuePowerCycleCount = maxRescuePowerCycles

		By("setting the condition the previous reconcile would have left behind")
		v1beta1conditions.MarkFalse(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition,
			"RetryingSSHConnection", clusterv1beta1.ConditionSeverityInfo, "getHostName: ssh not reachable yet. Retrying")
		v1beta2conditions.Set(service.scope.HCloudMachine, metav1.Condition{
			Type:    infrav1.HCloudMachineServerProvisionedV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HCloudMachineRetryingSSHConnectionV1Beta2Reason,
			Message: "getHostName: ssh not reachable yet. Retrying",
		})

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateProvisioningFailed))
		Expect(isRemediated()).To(BeTrue())

		By("ensuring the reason of the previous condition is preserved and the message names the attempt")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "RetryingSSHConnection")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition,
			metav1.ConditionFalse, infrav1.HCloudMachineRetryingSSHConnectionV1Beta2Reason)).To(BeTrue())
		condition := v1beta1conditions.Get(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition)
		Expect(condition.Message).To(ContainSubstring("attempt 2 of 2"))

		By("ensuring the exhausted retry budget is visible as a dedicated event")
		Eventually(func() bool {
			return hasEvent("RescueRetryExhausted")
		}, 10*time.Second, time.Second).Should(BeTrue())
	})

	It("power-cycles instead of remediating when the wrong operating system answers over SSH", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStateBootingToRescue, 10*time.Second)

		By("mocking SSH: the throwaway image answers with the machine name as hostname")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			StdOut: "my-machine",
		})

		By("mocking GetServer: retryRescueBoot fetches a diagnostic snapshot of the live state")
		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(&hcloud.Server{
			ID:            42,
			Status:        hcloud.ServerStatusRunning,
			RescueEnabled: true,
		}, nil).Once()

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res.RequeueAfter).To(Equal(requeueImmediately))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStatePowerCyclingToRescue))
		Expect(isRemediated()).To(BeFalse())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "RetryingRescueBoot")).To(BeTrue())

		By("ensuring the power-cycle is visible as an event")
		Eventually(func() bool {
			return hasEvent("RetryingRescueBoot")
		}, 10*time.Second, time.Second).Should(BeTrue())
	})

	It("remediates when the wrong operating system answers over SSH after the power-cycle", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStateBootingToRescue, 10*time.Second)
		service.scope.HCloudMachine.Status.RescuePowerCycleCount = maxRescuePowerCycles

		By("mocking SSH: the throwaway image answers with the machine name as hostname")
		testEnv.HCloudSSHClient.On("GetHostName", mock.Anything).Return(sshclient.Output{
			StdOut: "my-machine",
		})

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateProvisioningFailed))
		Expect(isRemediated()).To(BeTrue())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "UnexpectedHostname")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition,
			metav1.ConditionFalse, infrav1.HCloudMachineUnexpectedHostnameV1Beta2Reason)).To(BeTrue())

		By("ensuring the exhausted retry budget is visible as a dedicated event, same as trigger A")
		Eventually(func() bool {
			return hasEvent("RescueRetryExhausted")
		}, 10*time.Second, time.Second).Should(BeTrue())
	})

	It("powers the server off in PowerCyclingToRescue and stores the action ID", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStatePowerCyclingToRescue, 5*time.Second)

		hcloudClient.On("PowerOffServer", mock.Anything, mock.MatchedBy(func(server *hcloud.Server) bool {
			return server.ID == 42
		})).Return(&hcloud.Action{ID: 776655}, nil).Once()

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Second}))

		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer).To(Equal(int64(776655)))
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStatePowerCyclingToRescue))
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "PoweringOffForRescueRetry")).To(BeTrue())

		By("ensuring the server is not read before the poweroff was issued")
		hcloudClient.AssertNotCalled(GinkgoT(), "GetServer", mock.Anything, mock.Anything)
	})

	It("waits in PowerCyclingToRescue until the server reports status off", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStatePowerCyclingToRescue, 5*time.Second)
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer = 776655

		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(&hcloud.Server{
			ID:            42,
			Name:          "my-machine",
			Status:        hcloud.ServerStatusRunning,
			RescueEnabled: true,
		}, nil).Once()

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Second}))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStatePowerCyclingToRescue))
		Expect(service.scope.HCloudMachine.Status.RescuePowerCycleCount).To(Equal(int32(0)))
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "WaitingForServerOff")).To(BeTrue())
		hcloudClient.AssertNotCalled(GinkgoT(), "PowerOnServer", mock.Anything, mock.Anything)
	})

	It("enables the rescue system again when it is no longer enabled", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStatePowerCyclingToRescue, 5*time.Second)
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer = 776655
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem = actionDone

		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(&hcloud.Server{
			ID:            42,
			Name:          "my-machine",
			Status:        hcloud.ServerStatusOff,
			RescueEnabled: false,
		}, nil).Once()
		hcloudClient.On("ListSSHKeys", mock.Anything, mock.Anything).Return([]*hcloud.SSHKey{
			{
				ID:          1,
				Name:        "sshKey1",
				Fingerprint: "b7:2f:30:a0:2f:6c:58:6c:21:04:58:61:ba:06:3b:1f",
			},
		}, nil)
		hcloudClient.On("EnableRescueSystem", mock.Anything, mock.Anything, mock.Anything).Return(
			hcloud.ServerEnableRescueResult{Action: &hcloud.Action{ID: 445566}}, nil).Once()

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: requeueImmediately}))

		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem).To(Equal(int64(445566)))
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStatePowerCyclingToRescue))
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "ReEnablingRescueSystem")).To(BeTrue())
		hcloudClient.AssertNotCalled(GinkgoT(), "PowerOnServer", mock.Anything, mock.Anything)
	})

	It("waits for the enable rescue action before powering the server on again", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStatePowerCyclingToRescue, 5*time.Second)
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer = 776655
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem = 445566

		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(&hcloud.Server{
			ID:            42,
			Name:          "my-machine",
			Status:        hcloud.ServerStatusOff,
			RescueEnabled: false,
		}, nil)

		By("reconciling while the enable rescue action is still running")
		startTime := time.Now()
		hcloudClient.On("GetAction", mock.Anything, int64(445566)).Return(&hcloud.Action{
			ID:      445566,
			Status:  hcloud.ActionStatusRunning,
			Started: startTime,
		}, nil).Once()

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Second}))
		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem).To(Equal(int64(445566)))
		hcloudClient.AssertNotCalled(GinkgoT(), "EnableRescueSystem", mock.Anything, mock.Anything, mock.Anything)
		hcloudClient.AssertNotCalled(GinkgoT(), "PowerOnServer", mock.Anything, mock.Anything)

		By("reconciling again: the enable rescue action is finished")
		hcloudClient.On("GetAction", mock.Anything, int64(445566)).Return(&hcloud.Action{
			ID:       445566,
			Status:   hcloud.ActionStatusSuccess,
			Started:  startTime,
			Finished: time.Now(),
		}, nil).Once()

		res, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: requeueImmediately}))
		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem).To(Equal(int64(actionDone)))
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStatePowerCyclingToRescue))
		hcloudClient.AssertNotCalled(GinkgoT(), "PowerOnServer", mock.Anything, mock.Anything)
	})

	It("powers the server on again and returns to BootingToRescue", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStatePowerCyclingToRescue, 5*time.Second)
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer = 776655
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDEnableRescueSystem = actionDone

		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(&hcloud.Server{
			ID:            42,
			Name:          "my-machine",
			Status:        hcloud.ServerStatusOff,
			RescueEnabled: true,
		}, nil).Once()
		hcloudClient.On("PowerOnServer", mock.Anything, mock.MatchedBy(func(server *hcloud.Server) bool {
			return server.ID == 42
		})).Return(nil).Once()

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 10 * time.Second}))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRescue))
		Expect(service.scope.HCloudMachine.Status.RescuePowerCycleCount).To(Equal(int32(1)))
		Expect(service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer).To(Equal(int64(0)))
		Expect(isRemediated()).To(BeFalse())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "BootingToRescue")).To(BeTrue())
	})

	It("remediates when PowerCyclingToRescue times out", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStatePowerCyclingToRescue, 3*time.Minute)
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer = 776655

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateProvisioningFailed))
		Expect(isRemediated()).To(BeTrue())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "PowerCyclingToRescueTimedOut")).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudMachineServerProvisionedV1Beta2Condition,
			metav1.ConditionFalse, infrav1.HCloudMachinePowerCyclingToRescueTimedOutV1Beta2Reason)).To(BeTrue())
		hcloudClient.AssertNotCalled(GinkgoT(), "GetServer", mock.Anything, mock.Anything)
	})

	It("remediates when the server is gone while power-cycling to rescue", func() {
		setupImageURLMachineInState(infrav1.HCloudBootStatePowerCyclingToRescue, 5*time.Second)
		service.scope.HCloudMachine.Status.ExternalIDs.ActionIDPowerOffServer = 776655

		By("ensuring that the hcloud client reports the server as gone")
		hcloudClient.On("GetServer", mock.Anything, int64(42)).Return(nil, nil)
		hcloudClient.On("ListServers", mock.Anything, mock.Anything).Return(nil, nil)

		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateProvisioningFailed))
		Expect(isRemediated()).To(BeTrue())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerAvailableCondition, "NoHCloudServerFound")).To(BeTrue())
		hcloudClient.AssertNotCalled(GinkgoT(), "PowerOnServer", mock.Anything, mock.Anything)
	})

	It("sets condition HCloudCredentialsInvalid when HCloud API returns 'unauthorized' error while creating a server", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		By("ensuring that the mock hcloud client return unauthorized error on GetServerType")
		// GetServerType is the first API call to HCloud while creating a server.
		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(nil, fmt.Errorf("%w: invalid HCloud token", hcloudclient.ErrUnauthorized)).Once()

		By("calling reconcile")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring condition HCloudCredentialsInvalid is set")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())
		Expect(scope.SetHCloudMachineV1Beta2SummaryCondition(service.scope.HCloudMachine)).To(Succeed())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, clusterv1beta1.ReadyV1Beta2Condition, metav1.ConditionFalse, clusterv1beta1.NotReadyV1Beta2Reason)).To(BeTrue())

		// Ensure that the HCloudCredentialsInvalid condition persists even when we hit rate-limit on Hetzner.
		By("making hcloud client return a rate-limit error on GetServerType API call")
		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(nil, hcloud.Error{
			Code:    hcloud.ErrorCodeRateLimitExceeded,
			Message: "rate limit exceeded for ip 48.49.48.49",
		}).Once()

		By("calling reconcile again")
		_, err = service.Reconcile(ctx)
		Expect(err).NotTo(BeNil())

		By("ensuring conditions HCloudCredentialsInvalid and RateLimitExceeded are set")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.HetznerAPIReachableCondition, infrav1.RateLimitExceededReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudRateLimitExceededV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudRateLimitExceededV1Beta2Reason)).To(BeTrue())
	})

	It("requeues for 5 minutes when server creation is not possible while creating a server", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		By("ensuring that the mock hcloud client returns no server type")
		hcloudClient.On("GetServerType", mock.Anything, mock.Anything).Return(nil, nil).Once()

		By("calling reconcile")
		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 5 * time.Minute}))

		By("ensuring the server type not found condition is set")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerCreateSucceededCondition, infrav1.ServerTypeNotFoundReason)).To(BeTrue())
	})

	It("sets condition HCloudCredentialsInvalid when HCloud API returns 'unauthorized' error while finding server", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		By("setting the ProviderID on the HCloudMachine")
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://1234567")

		By("reconciling once: the pre-BootState migration path sets BootingToRealOS without calling GetServer")
		_, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateBootingToRealOS))

		By("ensuring that the mock hcloud client return unauthorized error on GetServer")
		hcloudClient.On("GetServer", mock.Anything, mock.Anything).Return(nil, fmt.Errorf("%w: invalid HCloud token", hcloudclient.ErrUnauthorized)).Once()

		By("calling reconcile")
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring condition HCloudCredentialsInvalid is set")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())
		Expect(scope.SetHCloudMachineV1Beta2SummaryCondition(service.scope.HCloudMachine)).To(Succeed())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, clusterv1beta1.ReadyV1Beta2Condition, metav1.ConditionFalse, clusterv1beta1.NotReadyV1Beta2Reason)).To(BeTrue())

		// Ensure that the HCloudCredentialsInvalid condition persists even when we hit rate-limit on Hetzner.
		By("making hcloud client return a rate-limit error on GetServer API call")
		hcloudClient.On("GetServer", mock.Anything, mock.Anything).Return(nil, hcloud.Error{
			Code:    hcloud.ErrorCodeRateLimitExceeded,
			Message: "rate limit exceeded for ip 48.49.48.49",
		}).Once()

		By("calling reconcile again")
		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 30 * time.Second}))

		By("ensuring conditions HCloudCredentialsInvalid and RateLimitExceeded are set")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudTokenAvailableV1Beta2Condition, metav1.ConditionFalse, infrav1.HCloudTokenInvalidV1Beta2Reason)).To(BeTrue())
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.HetznerAPIReachableCondition, infrav1.RateLimitExceededReason)).To(BeTrue())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, infrav1.HCloudRateLimitExceededV1Beta2Condition, metav1.ConditionTrue, infrav1.HCloudRateLimitExceededV1Beta2Reason)).To(BeTrue())
	})

	It("keeps a ready machine in Ready state when GetServer returns a rate-limit error", func() {
		// The reconcilement for a provisioned HCloudMachine with ready state should be a no-op
		// when it encounters a rate-limit error.
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		By("setting the ProviderID on the HCloudMachine and marking it as fully provisioned")
		service.scope.HCloudMachine.Spec.ProviderID = ptr.To("hcloud://1234567")
		err = testEnv.Update(ctx, service.scope.HCloudMachine)
		Expect(err).To(BeNil())
		service.scope.HCloudMachine.Status.Ready = true
		service.scope.HCloudMachine.Status.BootState = infrav1.HCloudBootStateOperatingSystemRunning
		// Setting HCloudTokenAvailableV1Beta2Condition here so the summary condition can be computed.
		v1beta2conditions.Set(service.scope.HCloudMachine, metav1.Condition{
			Type:   infrav1.HCloudTokenAvailableV1Beta2Condition,
			Status: metav1.ConditionTrue,
			Reason: infrav1.HCloudTokenAvailableV1Beta2Reason,
		})

		By("making GetServer return a rate-limit error")
		hcloudClient.On("GetServer", mock.Anything, int64(1234567)).Return(nil, hcloud.Error{
			Code:    hcloud.ErrorCodeRateLimitExceeded,
			Message: "rate limit exceeded for ip 48.49.48.49",
		}).Once()

		By("calling reconcile")
		_, err = service.Reconcile(ctx)
		Expect(err).To(BeNil())

		By("ensuring the machine remains Ready with its BootState intact")
		Expect(service.scope.HCloudMachine.Status.Ready).To(BeTrue())
		Expect(service.scope.HCloudMachine.Status.BootState).To(Equal(infrav1.HCloudBootStateOperatingSystemRunning))

		By("ensuring the summary conditions are True, meaning no error condition was set")
		// The summary condition is actually set by scope.Close() function which the controller
		// calls after service.Reconcile() returns. In tests we call service.Reconcile() directly,
		// so scope.Close() never runs and the summary is never computed. That's why we call the set summary
		// functions manually.
		v1beta1conditions.SetSummary(service.scope.HCloudMachine)
		Expect(v1beta1conditions.IsTrue(service.scope.HCloudMachine, clusterv1beta1.ReadyCondition)).To(BeTrue())
		Expect(scope.SetHCloudMachineV1Beta2SummaryCondition(service.scope.HCloudMachine)).To(Succeed())
		Expect(isPresentWithStatusAndReasonV1Beta2(service.scope.HCloudMachine, clusterv1beta1.ReadyV1Beta2Condition, metav1.ConditionTrue, clusterv1beta1.ReadyV1Beta2Reason)).To(BeTrue())
	})

	It("does not create a server when the image-url-command is not available on disk", func() {
		By("setting the bootstrap data")
		err = testEnv.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bootstrapsecret",
				Namespace: testNs.Name,
			},
			Data: map[string][]byte{
				"value": []byte("dummy-bootstrap-data"),
			},
		})
		Expect(err).To(BeNil())

		service.scope.Machine.Spec.Bootstrap.DataSecretName = ptr.To("bootstrapsecret")

		By("setting imageURL and a command that does not exist in the command directory")
		service.scope.HCloudMachine.Spec.ImageName = ""
		service.scope.HCloudMachine.Spec.ImageURL = "oci://example.com/repo/image:v1"
		service.scope.HCloudMachine.Spec.ImageURLCommand = "image-url-command-nonexistent.sh"

		By("calling reconcile — CreateServer must not be called")
		res, err := service.Reconcile(ctx)
		Expect(err).To(BeNil())
		Expect(res).To(Equal(reconcile.Result{}))

		By("ensuring the ImageURLCommandNotAccessible condition is set")
		Expect(isPresentAndFalseWithReason(service.scope.HCloudMachine, infrav1.ServerProvisionedCondition, "ImageURLCommandNotAccessible")).To(BeTrue())

		By("ensuring no hcloud API calls were made to create a server")
		hcloudClient.AssertNotCalled(GinkgoT(), "CreateServer", mock.Anything, mock.Anything)
	})
})

var _ = Describe("handleOperatingSystemRunning", func() {
	var (
		hcloudMachine *infrav1.HCloudMachine
		server        *hcloud.Server
		service       *Service
	)

	BeforeEach(func() {
		client := fakehcloudclient.NewHCloudClientFactory().NewClient("")

		hcloudMachine = &infrav1.HCloudMachine{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-machine",
				Namespace: "default",
			},
			Spec: infrav1.HCloudMachineSpec{
				ImageName: "ubuntu-24.04",
				Type:      "cpx22",
			},
		}

		service = newTestService(hcloudMachine, client)

		// handleOperatingSystemRunning fetches the live server itself now, so the
		// fake client must return one for this machine's provider ID.
		result, err := client.CreateServer(context.Background(), hcloud.ServerCreateOpts{Name: hcloudMachine.Name})
		Expect(err).To(BeNil())
		server = result.Server
		// A public IPv4 is required for the load-balancer attachment branch to run.
		server.PublicNet.IPv4.IP = net.ParseIP("1.2.3.4")
		service.scope.SetProviderID(server.ID)

		// Mark the HCloudMachine as control plane so the load balancer branch runs.
		service.scope.HCloudMachine.Labels = map[string]string{
			clusterv1.MachineControlPlaneLabel: "",
		}

		service.scope.Cluster = &clusterv1.Cluster{
			Spec: clusterv1.ClusterSpec{
				ControlPlaneRef: clusterv1.ContractVersionedObjectReference{
					Kind: "KubeadmControlPlane",
				},
			},
		}
		service.scope.HetznerCluster = &infrav1.HetznerCluster{}
	})

	It("propagates the requeue and preserves ServerAvailableCondition=False when reconcileLoadBalancerAttachment requeues", func() {
		// Existing LB target plus an unhealthy kube-apiserver pod makes
		// reconcileLoadBalancerAttachment return RequeueAfter 30s and mark
		// ServerAvailableCondition=False. Without the early return in
		// handleOperatingSystemRunning, that condition would be overwritten to True.
		// Ready must still flip to true so CAPI can propagate ProviderID and
		// downstream controllers can observe the apiserver pod health.

		// ServerAvailableCondition is not True yet, so reconcileLoadBalancerAttachment
		// fetches live LB state. Seed the fake client with an LB so ListLoadBalancers
		// returns it. The LB has no target for this server, so the health gate fires.
		algo := hcloud.LoadBalancerAlgorithm{Type: hcloud.LoadBalancerAlgorithmTypeRoundRobin}
		_, err := service.scope.HCloudClient.CreateLoadBalancer(context.Background(), hcloud.LoadBalancerCreateOpts{
			Name:      "test-lb",
			Algorithm: &algo,
			Labels: map[string]string{
				service.scope.HetznerCluster.ClusterTagKey(): string(infrav1.ResourceLifecycleOwned),
			},
		})
		Expect(err).To(BeNil())

		service.scope.HetznerCluster.Status.ControlPlaneLoadBalancer = &infrav1.LoadBalancerStatus{
			ID: 1,
			Target: []infrav1.LoadBalancerTarget{
				{
					Type:     infrav1.LoadBalancerTargetTypeServer,
					ServerID: server.ID + 1,
				},
			},
		}

		res, err := service.handleOperatingSystemRunning(context.Background())
		Expect(err).To(Succeed())
		Expect(res).To(Equal(reconcile.Result{RequeueAfter: 30 * time.Second}))

		Expect(hcloudMachine.Status.Ready).To(BeTrue())
		Expect(isPresentAndFalseWithReason(hcloudMachine, infrav1.ServerAvailableCondition, "WaitingForAPIServer")).To(BeTrue())
	})

	It("sets Ready and ServerAvailableCondition when reconcileLoadBalancerAttachment returns an empty Result", func() {
		// No load balancer → reconcileLoadBalancerAttachment returns an empty Result.
		res, err := service.handleOperatingSystemRunning(context.Background())
		Expect(err).To(Succeed())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(hcloudMachine.Status.Ready).To(BeTrue())
		Expect(v1beta1conditions.IsTrue(hcloudMachine, infrav1.ServerAvailableCondition)).To(BeTrue())
	})

	It("does not call ListLoadBalancers when ServerAvailableCondition is already True", func() {
		// Replace the fake client with a mock so we can assert the call is never made.
		hcloudClient := mocks.NewClient(GinkgoT())
		hcloudClient.On("GetServer", mock.Anything, server.ID).Return(server, nil)
		service.scope.HCloudClient = hcloudClient

		v1beta1conditions.MarkTrue(hcloudMachine, infrav1.ServerAvailableCondition)

		service.scope.HetznerCluster.Status.ControlPlaneLoadBalancer = &infrav1.LoadBalancerStatus{
			ID: 1,
			Target: []infrav1.LoadBalancerTarget{
				{Type: infrav1.LoadBalancerTargetTypeServer, ServerID: server.ID},
			},
		}

		res, err := service.handleOperatingSystemRunning(context.Background())
		Expect(err).To(Succeed())
		Expect(res).To(Equal(reconcile.Result{}))

		Expect(hcloudMachine.Status.Ready).To(BeTrue())
		Expect(v1beta1conditions.IsTrue(hcloudMachine, infrav1.ServerAvailableCondition)).To(BeTrue())
		Expect(hcloudClient.AssertNotCalled(GinkgoT(), "ListLoadBalancers", mock.Anything, mock.Anything)).To(BeTrue())
	})
})

func isPresentAndFalseWithReason(getter v1beta1conditions.Getter, condition clusterv1beta1.ConditionType, reason string) bool {
	if !v1beta1conditions.Has(getter, condition) {
		return false
	}
	objectCondition := v1beta1conditions.Get(getter, condition)
	return objectCondition.Status == corev1.ConditionFalse &&
		objectCondition.Reason == reason
}

func isPresentWithStatusAndReasonV1Beta2(getter v1beta2conditions.Getter, condition string, status metav1.ConditionStatus, reason string) bool {
	if !v1beta2conditions.Has(getter, condition) {
		return false
	}
	objectCondition := v1beta2conditions.Get(getter, condition)
	return objectCondition.Status == status &&
		objectCondition.Reason == reason
}
