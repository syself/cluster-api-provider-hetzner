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
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta2conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions/v1beta2"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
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
	}

	DescribeTable("updateSSHKey",
		func(tc testCaseUpdateSSHKey) {
			host := helpers.BareMetalHost(
				"test-host",
				"default",
				helpers.WithSSHStatus(),
				helpers.WithSSHSpecInclPorts(23),
			)

			dataHashOS, err := infrav1.HashOfSecretData(tc.osSecretData)
			Expect(err).To(BeNil())

			dataHashRescue, err := infrav1.HashOfSecretData(tc.rescueSecretData)
			Expect(err).To(BeNil())

			expectedDataHashOS, err := infrav1.HashOfSecretData(tc.expectedOSSecretData)
			Expect(err).To(BeNil())

			expectedDataHashRescue, err := infrav1.HashOfSecretData(tc.expectedRescueSecretData)
			Expect(err).To(BeNil())

			host.Spec.Status.SSHStatus.CurrentOS = &infrav1.SecretStatus{
				Reference: &corev1.SecretReference{
					Name:      osSSHKeyName,
					Namespace: "default",
				},
				DataHash: dataHashOS,
			}
			host.Spec.Status.SSHStatus.CurrentRescue = &infrav1.SecretStatus{
				Reference: &corev1.SecretReference{
					Name:      rescueSSHKeyName,
					Namespace: "default",
				},
				DataHash: dataHashRescue,
			}
			host.Spec.Status.ProvisioningState = tc.currentState

			osSSHSecret := helpers.GetDefaultSSHSecret(osSSHKeyName, "default")
			osSSHSecret.ResourceVersion = "1"

			rescueSSHSecret := helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default")
			rescueSSHSecret.ResourceVersion = "1"

			service := newTestService(host, nil, nil, osSSHSecret, rescueSSHSecret)
			hsm := newTestHostStateMachine(host, service)

			actResult := hsm.updateSSHKey()

			Expect(actResult).Should(BeAssignableToTypeOf(tc.expectedActionResult))
			Expect(*host.Spec.Status.SSHStatus.CurrentRescue).Should(Equal(infrav1.SecretStatus{
				Reference: &corev1.SecretReference{
					Name:      rescueSSHKeyName,
					Namespace: "default",
				},
				DataHash: expectedDataHashRescue,
			}))
			Expect(*host.Spec.Status.SSHStatus.CurrentOS).Should(Equal(infrav1.SecretStatus{
				Reference: &corev1.SecretReference{
					Name:      osSSHKeyName,
					Namespace: "default",
				},
				DataHash: expectedDataHashOS,
			}))
			Expect(hsm.nextState).Should(Equal(tc.expectedNextState))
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
			currentState:         infrav1.StateProvisioned,
			expectedActionResult: actionFailed{},
			expectedNextState:    infrav1.StateProvisioned,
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

var _ = Describe("Robot timeouts", func() {
	ctx := context.Background()

	It("stays in preparing and tries again later when GetBMServer times out", func() {
		host := helpers.BareMetalHost("test-host", "default")
		host.Spec.Status.ProvisioningState = infrav1.StatePreparing
		host.Spec.Status.InstallImage = &infrav1.InstallImage{}

		robotMock := &robotmock.Client{}
		robotMock.On("GetBMServer", mock.Anything).Return(nil, timeout).Twice()

		service := newTestService(host, robotMock, nil, nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		drainEvents()

		for range 2 {
			actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)
			Expect(actResult).To(Equal(actionContinue{delay: 10 * time.Second}))
			Expect(host.Spec.Status.ProvisioningState).To(Equal(infrav1.StatePreparing))
			expectRobotTimeoutReported(host, "GetBMServer")
		}
		robotMock.AssertExpectations(GinkgoT())
	})

	// newInstalledService returns a service and its ssh mock. The host is in image-installing, and the
	// installation of its image is finished. The ssh mock does not expect ExecuteInstallImage or
	// StartImageURLCommand. It panics if the code installs the image again.
	newInstalledService := func(robotMock *robotmock.Client, imageURLCommand bool) (*Service, *sshmock.Client) {
		host := helpers.BareMetalHost("test-host", "default", helpers.WithIPv4(), helpers.WithConsumerRef())
		host.Spec.Status.ProvisioningState = infrav1.StateImageInstalling
		host.Spec.Status.InstallImage = &infrav1.InstallImage{}

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: rescue})
		sshMock.On("Reboot", mock.Anything).Return(sshclient.Output{})

		service := newTestService(host, robotMock, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		drainEvents()

		if imageURLCommand {
			host.Spec.Status.InstallImage.ImageURLCommand = "image-url-command-test.sh"
			host.Spec.Status.InstallImage.Image.URL = "https://example.com/foo/image"
			sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFinishedSuccessfully, "logs", nil)
			sshMock.On("ReadOutputJSON", mock.Anything).Return("", nil)
			return service, sshMock
		}

		sshMock.On("GetInstallImageState", mock.Anything).Return(sshclient.InstallImageStateFinished, nil)
		sshMock.On("GetResultOfInstallImage", mock.Anything).Return(PostInstallScriptFinished, nil)
		return service, sshMock
	}

	DescribeTable("stays in image-installing and changes the name again when SetBMServerName times out",
		func(imageURLCommand bool) {
			robotMock := &robotmock.Client{}
			service, sshMock := newInstalledService(robotMock, imageURLCommand)
			host := service.scope.HetznerBareMetalHost
			name := service.scope.Hostname()
			robotMock.On("SetBMServerName", mock.Anything, name).Return(nil, timeout).Twice()
			robotMock.On("SetBMServerName", mock.Anything, name).Return(nil, nil).Once()

			for range 2 {
				actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)
				Expect(actResult).To(Equal(actionContinue{delay: 10 * time.Second}))
				Expect(host.Spec.Status.ProvisioningState).To(Equal(infrav1.StateImageInstalling))
				Expect(host.Spec.Status.ErrorType).To(BeEmpty())
				Expect(host.Spec.Status.RebootTriggeredAt).To(BeNil())
				sshMock.AssertNotCalled(GinkgoT(), "Reboot", mock.Anything)
				expectRobotTimeoutReported(host, "SetBMServerName")
			}

			// Robot answers now.
			actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)
			Expect(actResult).To(Equal(actionComplete{}))
			Expect(host.Spec.Status.ProvisioningState).To(Equal(infrav1.StateEnsureProvisioned))
			Expect(host.Spec.Status.RebootTriggeredAt).ToNot(BeNil())
			sshMock.AssertNumberOfCalls(GinkgoT(), "Reboot", 1)
			if !imageURLCommand {
				Expect(drainEvents()).To(ContainElement(ContainSubstring("InstallImageOutput")))
			}
			robotMock.AssertExpectations(GinkgoT())
		},
		Entry("installimage", false),
		Entry("image-url-command", true),
	)

	DescribeTable("goes back to preparing when SetBMServerName fails with another error",
		func(imageURLCommand bool, robotErr error) {
			robotMock := &robotmock.Client{}
			service, sshMock := newInstalledService(robotMock, imageURLCommand)
			host := service.scope.HetznerBareMetalHost
			robotMock.On("SetBMServerName", mock.Anything, service.scope.Hostname()).Return(nil, robotErr).Once()

			actResult := newTestHostStateMachine(host, service).ReconcileState(ctx)

			Expect(actResult).To(BeAssignableToTypeOf(actionError{}))
			_, err := actResult.Result()
			Expect(err).To(MatchError(robotErr))
			Expect(host.Spec.Status.ProvisioningState).To(Equal(infrav1.StatePreparing))
			sshMock.AssertNotCalled(GinkgoT(), "Reboot", mock.Anything)
			Expect(drainEvents()).To(ContainElement(ContainSubstring("SetBMServerNameFailed")))
		},
		Entry("installimage, unknown error", false, errTest),
		Entry("installimage, rate limit", false, models.Error{Code: models.ErrorCodeRateLimitExceeded}),
		Entry("image-url-command, unknown error", true, errTest),
		Entry("image-url-command, rate limit", true, models.Error{Code: models.ErrorCodeRateLimitExceeded}),
	)
})

// expectRobotTimeoutReported checks that the ProvisionSucceeded conditions and a new warning event report the
// timeout. The output of installimage should not be in the new events, because we would send it on every retry.
func expectRobotTimeoutReported(host *infrav1.HetznerBareMetalHost, functionName string) {
	GinkgoHelper()

	condition := v1beta2conditions.Get(host, infrav1.HetznerBareMetalHostProvisionSucceededV1Beta2Condition)
	Expect(condition).ToNot(BeNil())
	Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	Expect(condition.Reason).To(Equal(infrav1.HetznerBareMetalHostRobotAPITimeoutV1Beta2Reason))
	Expect(condition.Message).To(ContainSubstring(functionName))
	Expect(v1beta1conditions.GetReason(host, infrav1.ProvisionSucceededCondition)).To(
		Equal(infrav1.RobotAPITimeoutReason))

	events := drainEvents()
	Expect(events).To(ContainElement(And(HavePrefix("Warning RobotAPITimeout"), ContainSubstring(functionName))))
	Expect(events).ToNot(ContainElement(ContainSubstring("InstallImageOutput")))
}

// drainEvents returns all events that were recorded since the last call.
func drainEvents() []string {
	var events []string
	for len(testEventRecorder.Events) > 0 {
		events = append(events, <-testEventRecorder.Events)
	}
	return events
}
