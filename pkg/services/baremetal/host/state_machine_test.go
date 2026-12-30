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

package host

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/syself/hrobot-go/models"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientgorecord "k8s.io/client-go/tools/record"
	conditions "sigs.k8s.io/cluster-api/util/conditions"
	deprecatedv1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
	bmmock "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/mocks"
	robotmock "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/mocks/robot"
	sshmock "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/mocks/ssh"
	sshclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/ssh"
	"github.com/syself/cluster-api-provider-hetzner/test/helpers"
)

var _ = Describe("updateSSHKey", func() {
	type testCaseUpdateSSHKey struct {
		osSecretData             map[string][]byte
		rescueSecretData         map[string][]byte
		currentState             infrav1.ProvisioningState
		expectedActionResult     actionResult
		expectedNextState        infrav1.ProvisioningState
		expectedOSSecretData     map[string][]byte
		expectedRescueSecretData map[string][]byte
		// expectedSSHKeysAvailableReason is the reason of the SSHKeysAvailable condition when it is
		// set to False. It is empty when the condition is not set to False.
		expectedSSHKeysAvailableReason string
		// expectedCredentialsAvailableV1Beta1Reason is the reason of the v1beta1 CredentialsAvailable
		// condition when it is set to False.
		expectedCredentialsAvailableV1Beta1Reason string
	}

	DescribeTable("updateSSHKey",
		func(tc testCaseUpdateSSHKey) {
			host := helpers.BareMetalHost(
				"test-host",
				"default",
				helpers.WithSSHStatus(),
			)

			dataHashOS, err := infrav1.HashOfSecretData(tc.osSecretData)
			Expect(err).To(BeNil())

			dataHashRescue, err := infrav1.HashOfSecretData(tc.rescueSecretData)
			Expect(err).To(BeNil())

			expectedDataHashOS, err := infrav1.HashOfSecretData(tc.expectedOSSecretData)
			Expect(err).To(BeNil())

			expectedDataHashRescue, err := infrav1.HashOfSecretData(tc.expectedRescueSecretData)
			Expect(err).To(BeNil())

			host.Status.SSHStatus.CurrentOS = &infrav1.SecretStatus{
				CredentialsRef: &corev1.SecretReference{
					Name:      osSSHKeyName,
					Namespace: "default",
				},
				DataHash: dataHashOS,
			}
			host.Status.SSHStatus.CurrentRescue = &infrav1.SecretStatus{
				CredentialsRef: &corev1.SecretReference{
					Name:      rescueSSHKeyName,
					Namespace: "default",
				},
				DataHash: dataHashRescue,
			}
			host.Status.ProvisioningState = tc.currentState

			osSSHSecret := helpers.GetDefaultSSHSecret(osSSHKeyName, "default")
			osSSHSecret.ResourceVersion = "1"

			rescueSSHSecret := helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default")
			rescueSSHSecret.ResourceVersion = "1"

			service := newTestService(host, nil, nil, osSSHSecret, rescueSSHSecret)
			hsm := newTestHostStateMachine(host, service)

			actResult := hsm.updateSSHKey()

			Expect(actResult).Should(BeAssignableToTypeOf(tc.expectedActionResult))
			Expect(*host.Status.SSHStatus.CurrentRescue).Should(Equal(infrav1.SecretStatus{
				CredentialsRef: &corev1.SecretReference{
					Name:      rescueSSHKeyName,
					Namespace: "default",
				},
				DataHash: expectedDataHashRescue,
			}))
			Expect(*host.Status.SSHStatus.CurrentOS).Should(Equal(infrav1.SecretStatus{
				CredentialsRef: &corev1.SecretReference{
					Name:      osSSHKeyName,
					Namespace: "default",
				},
				DataHash: expectedDataHashOS,
			}))
			Expect(hsm.nextState).Should(Equal(tc.expectedNextState))
			if tc.expectedSSHKeysAvailableReason != "" {
				sshKeysAvailable := conditions.Get(host, infrav1.HetznerBareMetalHostSSHKeysAvailableCondition)
				Expect(sshKeysAvailable).ToNot(BeNil())
				Expect(sshKeysAvailable.Status).To(Equal(metav1.ConditionFalse))
				Expect(sshKeysAvailable.Reason).To(Equal(tc.expectedSSHKeysAvailableReason))
				credentialsAvailableV1Beta1 := deprecatedv1beta1conditions.Get(host, infrav1.CredentialsAvailableV1Beta1Condition)
				Expect(credentialsAvailableV1Beta1).ToNot(BeNil())
				Expect(credentialsAvailableV1Beta1.Status).To(Equal(corev1.ConditionFalse))
				Expect(credentialsAvailableV1Beta1.Reason).To(Equal(tc.expectedCredentialsAvailableV1Beta1Reason))
				Expect(conditions.Get(host, infrav1.HetznerBareMetalHostActionCompletedCondition)).To(BeNil())
			}
		},
		Entry("nothing changed", testCaseUpdateSSHKey{
			osSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			rescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			currentState:         infrav1.StateRegistering,
			expectedActionResult: actionComplete{},
			expectedNextState:    infrav1.StateRegistering,
			expectedOSSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			expectedRescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
		}),
		Entry("os secret changed - state available", testCaseUpdateSSHKey{
			osSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-old-name"),
				"public-key":  []byte("my-old-public-key"),
			},
			rescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			currentState:         infrav1.StateRegistering,
			expectedActionResult: actionComplete{},
			expectedNextState:    infrav1.StateRegistering,
			expectedOSSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			expectedRescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
		}),
		Entry("os secret changed - state provisioned", testCaseUpdateSSHKey{
			osSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-old-name"),
				"public-key":  []byte("my-old-public-key"),
			},
			rescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			currentState:                              infrav1.StateProvisioned,
			expectedActionResult:                      actionContinue{},
			expectedNextState:                         infrav1.StateProvisioned,
			expectedSSHKeysAvailableReason:            infrav1.HetznerBareMetalHostSSHSecretModifiedReason,
			expectedCredentialsAvailableV1Beta1Reason: infrav1.SSHSecretModifiedV1Beta1Reason,
			expectedOSSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-old-name"),
				"public-key":  []byte("my-old-public-key"),
			},
			expectedRescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
		}),
		Entry("os secret changed - state provisioning", testCaseUpdateSSHKey{
			osSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-old-name"),
				"public-key":  []byte("my-old-public-key"),
			},
			rescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			currentState:         infrav1.StateImageInstalling,
			expectedActionResult: actionComplete{},
			expectedNextState:    infrav1.StateImageInstalling,
			expectedOSSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			expectedRescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
		}),
		Entry("rescue secret changed - state available", testCaseUpdateSSHKey{
			osSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			rescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-old-name"),
				"public-key":  []byte("my-old-public-key"),
			},
			currentState:         infrav1.StateRegistering,
			expectedActionResult: actionComplete{},
			expectedNextState:    infrav1.StateNone,
			expectedOSSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", osSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
			expectedRescueSecretData: map[string][]byte{
				"private-key": []byte(fmt.Sprintf("%s-private-key", rescueSSHKeyName)),
				"sshkey-name": []byte("my-name"),
				"public-key":  []byte("my-public-key"),
			},
		}),
	)
})

var _ = Describe("provisioningCancelled", func() {
	It("returns false when the consuming machine exists and is not being deleted", func() {
		host := helpers.BareMetalHost("test-host", "default")
		service := newTestService(host, nil, nil, nil, nil)
		hsm := newTestHostStateMachine(host, service)

		Expect(hsm.provisioningCancelled()).To(BeFalse())
	})

	It("returns true when the consuming machine is being deleted", func() {
		host := helpers.BareMetalHost("test-host", "default")
		service := newTestService(host, nil, nil, nil, nil)
		hsm := newTestHostStateMachine(host, service)

		now := metav1.Now()
		service.scope.HetznerBareMetalMachine.DeletionTimestamp = &now

		Expect(hsm.provisioningCancelled()).To(BeTrue())
	})

	It("returns true when the consuming machine is gone", func() {
		host := helpers.BareMetalHost("test-host", "default")
		service := newTestService(host, nil, nil, nil, nil)
		hsm := newTestHostStateMachine(host, service)

		service.scope.HetznerBareMetalMachine = nil

		Expect(hsm.provisioningCancelled()).To(BeTrue())
	})

	It("returns false while only the owner CAPI machine is being deleted", func() {
		host := helpers.BareMetalHost("test-host", "default")
		service := newTestService(host, nil, nil, nil, nil)
		hsm := newTestHostStateMachine(host, service)

		now := metav1.Now()
		service.scope.Machine.DeletionTimestamp = &now

		Expect(hsm.provisioningCancelled()).To(BeFalse())
	})

	It("returns false when the owner CAPI machine is not set", func() {
		host := helpers.BareMetalHost("test-host", "default")
		service := newTestService(host, nil, nil, nil, nil)
		hsm := newTestHostStateMachine(host, service)

		service.scope.Machine = nil

		Expect(hsm.provisioningCancelled()).To(BeFalse())
	})
})

var _ = Describe("Robot timeouts", func() {
	ctx := context.Background()

	It("stays in preparing and tries again later when GetBMServer times out", func() {
		host := helpers.BareMetalHost("test-host", "default")
		host.Status.ProvisioningState = infrav1.StatePreparing

		robotMock := &robotmock.Client{}
		robotMock.On("GetBMServer", mock.Anything).Return(nil, timeout).Twice()

		service := newTestService(host, robotMock, nil, nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		recorder := clientgorecord.NewFakeRecorder(100)
		service.scope.EventRecorder = recorder

		for range 2 {
			actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)
			Expect(actResult).To(Equal(actionContinue{delay: 10 * time.Second}))
			Expect(host.Status.ProvisioningState).To(Equal(infrav1.StatePreparing))
			expectRobotTimeoutReported(host, recorder, "GetBMServer")
		}
		robotMock.AssertExpectations(GinkgoT())
	})

	// newInstalledService returns a service and its ssh mock. The host is in image-installing, and the
	// installation of its image is finished. The ssh mock does not expect ExecuteInstallImage or
	// StartCustomProvisioner. It panics if the code installs the image again.
	newInstalledService := func(robotMock *robotmock.Client, customProvisioner bool) (*Service, *sshmock.Client) {
		host := helpers.BareMetalHost("test-host", "default", helpers.WithIPv4(), helpers.WithConsumerRef())
		host.Status.ProvisioningState = infrav1.StateImageInstalling

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: rescue})
		sshMock.On("Reboot", mock.Anything).Return(sshclient.Output{})

		service := newTestService(host, robotMock, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		service.scope.EventRecorder = clientgorecord.NewFakeRecorder(100)

		if customProvisioner {
			service.scope.HetznerBareMetalMachine.Spec.CustomProvisioner = infrav1.CustomProvisioner{
				Command: "custom-provisioner-test.sh",
				URL:     "https://example.com/foo/image",
			}
			sshMock.On("StateOfCustomProvisioner", mock.Anything).Return(sshclient.CustomProvisionerStateFinishedSuccessfully, "logs", nil)
			sshMock.On("ReadOutputJSON", mock.Anything).Return("", nil)
			return service, sshMock
		}

		sshMock.On("GetInstallImageState", mock.Anything).Return(sshclient.InstallImageStateFinished, nil)
		sshMock.On("GetResultOfInstallImage", mock.Anything).Return(PostInstallScriptFinished, nil)
		return service, sshMock
	}

	DescribeTable("stays in image-installing and changes the name again when SetBMServerName times out",
		func(customProvisioner bool) {
			robotMock := &robotmock.Client{}
			service, sshMock := newInstalledService(robotMock, customProvisioner)
			host := service.scope.HetznerBareMetalHost
			recorder := service.scope.EventRecorder.(*clientgorecord.FakeRecorder)
			name := service.scope.Hostname()
			robotMock.On("SetBMServerName", mock.Anything, name).Return(nil, timeout).Twice()
			robotMock.On("SetBMServerName", mock.Anything, name).Return(nil, nil).Once()

			for range 2 {
				actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)
				Expect(actResult).To(Equal(actionContinue{delay: 10 * time.Second}))
				Expect(host.Status.ProvisioningState).To(Equal(infrav1.StateImageInstalling))
				Expect(host.Status.ErrorType).To(BeEmpty())
				Expect(host.Status.OngoingReboot.IsDefined()).To(BeFalse())
				sshMock.AssertNotCalled(GinkgoT(), "Reboot", mock.Anything)
				expectRobotTimeoutReported(host, recorder, "SetBMServerName")
			}

			// Robot answers now.
			actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)
			Expect(actResult).To(Equal(actionComplete{}))
			Expect(host.Status.ProvisioningState).To(Equal(infrav1.StateEnsureProvisioned))
			Expect(host.Status.OngoingReboot.Type).To(Equal(infrav1.RebootTypeSSH))
			sshMock.AssertNumberOfCalls(GinkgoT(), "Reboot", 1)
			if !customProvisioner {
				Expect(recorder.Events).To(Receive(ContainSubstring("InstallImageOutput")))
			}
			robotMock.AssertExpectations(GinkgoT())
		},
		Entry("installimage", false),
		Entry("custom provisioner", true),
	)

	DescribeTable("goes back to preparing when SetBMServerName fails with another error",
		func(customProvisioner bool, robotErr error) {
			robotMock := &robotmock.Client{}
			service, sshMock := newInstalledService(robotMock, customProvisioner)
			host := service.scope.HetznerBareMetalHost
			robotMock.On("SetBMServerName", mock.Anything, service.scope.Hostname()).Return(nil, robotErr).Once()

			actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)

			Expect(actResult).To(BeAssignableToTypeOf(actionError{}))
			_, err := actResult.Result()
			Expect(err).To(MatchError(robotErr))
			Expect(host.Status.ProvisioningState).To(Equal(infrav1.StatePreparing))
			sshMock.AssertNotCalled(GinkgoT(), "Reboot", mock.Anything)
			Eventually(service.scope.EventRecorder.(*clientgorecord.FakeRecorder).Events).Should(
				Receive(ContainSubstring("SetBMServerNameFailed")))
		},
		Entry("installimage, unknown error", false, errTest),
		Entry("installimage, rate limit", false, models.Error{Code: models.ErrorCodeRateLimitExceeded}),
		Entry("custom provisioner, unknown error", true, errTest),
		Entry("custom provisioner, rate limit", true, models.Error{Code: models.ErrorCodeRateLimitExceeded}),
	)
})

// expectRobotTimeoutReported checks that the ProvisionSucceeded conditions and a new warning event report the
// timeout. The output of installimage should not be in the new events, because we would send it on every retry.
func expectRobotTimeoutReported(host *infrav1.HetznerBareMetalHost, recorder *clientgorecord.FakeRecorder, functionName string) {
	GinkgoHelper()

	condition := conditions.Get(host, infrav1.HetznerBareMetalHostProvisionSucceededCondition)
	Expect(condition).ToNot(BeNil())
	Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	Expect(condition.Reason).To(Equal(infrav1.HetznerBareMetalHostRobotAPITimeoutReason))
	Expect(condition.Message).To(ContainSubstring(functionName))
	Expect(deprecatedv1beta1conditions.GetReason(host, infrav1.ProvisionSucceededV1Beta1Condition)).To(
		Equal(infrav1.RobotAPITimeoutV1Beta1Reason))

	var events []string
	for len(recorder.Events) > 0 {
		events = append(events, <-recorder.Events)
	}
	Expect(events).To(ContainElement(And(HavePrefix("Warning RobotAPITimeout"), ContainSubstring(functionName))))
	Expect(events).ToNot(ContainElement(ContainSubstring("InstallImageOutput")))
}
