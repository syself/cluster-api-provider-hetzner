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
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/stretchr/testify/mock"
	"github.com/syself/hrobot-go/models"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta2conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
	bmmock "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/mocks"
	robotmock "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/mocks/robot"
	sshmock "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/mocks/ssh"
	sshclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/ssh"
	"github.com/syself/cluster-api-provider-hetzner/test/helpers"
)

var errTest = fmt.Errorf("test error")

var _ = Describe("SetErrorMessage", func() {
	type testCaseSetErrorMessage struct {
		errorType            infrav1.ErrorType
		errorMessage         string
		hasErrorInStatus     bool
		expectedErrorCount   int
		expectedErrorType    infrav1.ErrorType
		expectedErrorMessage string
	}

	DescribeTable("SetErrorMessage",
		func(tc testCaseSetErrorMessage) {
			var host *infrav1.HetznerBareMetalHost
			if tc.hasErrorInStatus {
				host = helpers.BareMetalHost(
					"test-host",
					"default",
					helpers.WithError(infrav1.PreparationError, "first message", 2),
				)
			} else {
				host = helpers.BareMetalHost(
					"test-host",
					"default",
				)
			}

			host.SetError(tc.errorType, tc.errorMessage)
			Expect(host.Spec.Status.ErrorCount).To(Equal(tc.expectedErrorCount))
			Expect(host.Spec.Status.ErrorMessage).To(Equal(tc.expectedErrorMessage))
			Expect(host.Spec.Status.ErrorType).To(Equal(tc.expectedErrorType))
		},
		Entry("new error with existing one", testCaseSetErrorMessage{
			errorType:            infrav1.RegistrationError, // errorType infrav1.ErrorType
			errorMessage:         "new message",             // errorMessage string
			hasErrorInStatus:     true,                      // hasErrorInStatus bool
			expectedErrorCount:   1,                         // expectedErrorCount int
			expectedErrorType:    infrav1.RegistrationError, //	expectedErrorType
			expectedErrorMessage: "new message",             // expectedErrorMessage
		}),
		Entry("old error with existing one", testCaseSetErrorMessage{
			errorType:            infrav1.PreparationError, // errorType infrav1.ErrorType
			errorMessage:         "first message",          // errorMessage string
			hasErrorInStatus:     true,                     // hasErrorInStatus bool
			expectedErrorCount:   3,                        // expectedErrorCount int
			expectedErrorType:    infrav1.PreparationError, // expectedErrorType
			expectedErrorMessage: "first message",          // expectedErrorMessage
		}),
		Entry("new error without existing one", testCaseSetErrorMessage{
			errorType:            infrav1.RegistrationError, // errorType infrav1.ErrorType
			errorMessage:         "new message",             // errorMessage string
			hasErrorInStatus:     true,                      // hasErrorInStatus bool
			expectedErrorCount:   1,                         // expectedErrorCount int
			expectedErrorType:    infrav1.RegistrationError, //	expectedErrorType
			expectedErrorMessage: "new message",             // expectedErrorMessage
		}),
	)
})

var _ = Describe("actionImageInstalling (image-url-command)", func() {
	ctx := context.Background()

	newBaseHost := func() *infrav1.HetznerBareMetalHost {
		commandDir := GinkgoT().TempDir()
		commandPath := filepath.Join(commandDir, "image-url-command-test.sh")
		Expect(os.WriteFile(commandPath, []byte("#!/usr/bin/env bash\n"), 0o600)).To(Succeed())
		oldCommandDir := baremetalImageURLCommandDir
		baremetalImageURLCommandDir = commandDir
		DeferCleanup(func() {
			baremetalImageURLCommandDir = oldCommandDir
		})

		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
			helpers.WithSSHStatus(),
		)
		// Set install image with custom image-url-command mode
		host.Spec.Status.InstallImage = &infrav1.InstallImage{
			ImageURLCommand: filepath.Base(commandPath),
			Image: infrav1.Image{
				URL: "https://example.com/foo/image",
			},
		}
		return host
	}

	It("returns continue when command is running", func() {
		host := newBaseHost()
		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateRunning, "", nil)
		sshMock.On("ReadOutputJSON", mock.Anything).Return("", nil).Once()

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionContinue{}))
		c := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(c.Message).To(Equal(`custom provisioner running`))
	})

	It("reboots and completes when command finished successfully", func() {
		host := newBaseHost()
		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFinishedSuccessfully, "LOGFILE-CONTENT", nil)
		sshMock.On("ReadOutputJSON", mock.Anything).Return("", nil).Once()
		sshMock.On("Reboot", mock.Anything).Return(sshclient.Output{})

		robot := robotmock.Client{}
		robot.On("SetBMServerName", mock.Anything, infrav1.BareMetalHostNamePrefix+host.Spec.ConsumerRef.Name).Return(nil, nil)

		svc := newTestService(host, &robot, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionComplete{}))
		Expect(sshMock.AssertCalled(GinkgoT(), "Reboot", mock.Anything)).To(BeTrue())
		Expect(robot.AssertCalled(GinkgoT(), "SetBMServerName", mock.Anything, infrav1.BareMetalHostNamePrefix+host.Spec.ConsumerRef.Name)).To(BeTrue())
		// error should be cleared
		Expect(host.Spec.Status.ErrorMessage).To(Equal(""))
		c := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(c.Message).To(Equal(`host (test-host) is still provisioning - state "image-installing"`))
	})

	It("retries when ReadOutputJSON fails during FinishedSuccessfully", func() {
		host := newBaseHost()
		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFinishedSuccessfully, "LOGFILE-CONTENT", nil)
		sshMock.On("ReadOutputJSON", mock.Anything).Return("", fmt.Errorf("ssh connection lost")).Once()

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionContinue{}))
	})

	It("returns error when command failed", func() {
		host := newBaseHost()
		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFailed, "some logs", nil)
		sshMock.On("ReadOutputJSON", mock.Anything).Return("", nil).Once()

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionFailed{}))
		c := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(c.Message).To(ContainSubstring("custom provisioner failed"))
	})

	It("completes successfully when ImageURLCommandStateFinishedSuccessfully", func() {
		host := newBaseHost()
		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateFinishedSuccessfully, "LOGFILE-CONTENT", nil)
		sshMock.On("ReadOutputJSON", mock.Anything).Return(`{"status":"Succeeded"}`, nil).Once()
		sshMock.On("Reboot", mock.Anything).Return(sshclient.Output{})

		robot := robotmock.Client{}
		robot.On("SetBMServerName", mock.Anything, infrav1.BareMetalHostNamePrefix+host.Spec.ConsumerRef.Name).Return(nil, nil)

		svc := newTestService(host, &robot, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionComplete{}))
	})

	It("starts the command on NotStarted and continues", func() {
		host := newBaseHost()
		// set UserData secret ref and create the secret the scope's SecretManager will fetch
		host.Spec.Status.UserData = &corev1.SecretReference{ // bootstrap secret ref
			Name:      "bootstrap-secret",
			Namespace: host.Namespace,
		}

		// Build service with fake client containing the bootstrap secret
		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateNotStarted, "", nil)

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		commandPath := filepath.Join(baremetalImageURLCommandDir, host.Spec.Status.InstallImage.ImageURLCommand)
		sshMock.On("StartImageURLCommand", mock.Anything, commandPath, host.Spec.Status.InstallImage.Image.URL, mock.Anything, svc.scope.Hostname(), []string{"nvme1n1"}).Return(0, "", nil)
		// Create bootstrap secret in fake client with key 'value'
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: host.Spec.Status.UserData.Name, Namespace: host.Spec.Status.UserData.Namespace}, Data: map[string][]byte{"value": []byte("#cloud-config")}}
		Expect(svc.scope.Client.Create(ctx, secret)).To(Succeed())

		sshMock.On("GetHardwareDetailsStorage", mock.Anything).Return(sshclient.Output{StdOut: `NAME="nvme1n1" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`})
		svc.scope.HetznerBareMetalHost.Spec.RootDeviceHints = &infrav1.RootDeviceHints{
			WWN: "eui.0025388801b4dff2",
		}

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionContinue{}))
		Expect(sshMock.AssertCalled(GinkgoT(), "StartImageURLCommand", mock.Anything, commandPath, host.Spec.Status.InstallImage.Image.URL, mock.Anything, svc.scope.Hostname(), []string{"nvme1n1"})).To(BeTrue())
		c := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(c.Message).To(ContainSubstring(`imageURLCommand started`))
	})

	It("passes WWN to StartImageURLCommand when DeviceStringType is wwn", func() {
		host := newBaseHost()
		host.Spec.Status.UserData = &corev1.SecretReference{
			Name:      "bootstrap-secret",
			Namespace: host.Namespace,
		}

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateNotStarted, "", nil)

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		svc.scope.HetznerBareMetalMachine.Spec.InstallImage.DeviceStringType = infrav1.DeviceStringTypeWWN
		svc.scope.HetznerBareMetalHost.Spec.RootDeviceHints = &infrav1.RootDeviceHints{
			WWN: "eui.0025388801b4dff2",
		}

		commandPath := filepath.Join(baremetalImageURLCommandDir, host.Spec.Status.InstallImage.ImageURLCommand)
		sshMock.On("StartImageURLCommand", mock.Anything, commandPath, host.Spec.Status.InstallImage.Image.URL, mock.Anything, svc.scope.Hostname(), []string{"eui.0025388801b4dff2"}).Return(0, "", nil)

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: host.Spec.Status.UserData.Name, Namespace: host.Spec.Status.UserData.Namespace}, Data: map[string][]byte{"value": []byte("#cloud-config")}}
		Expect(svc.scope.Client.Create(ctx, secret)).To(Succeed())

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionContinue{}))
		Expect(sshMock.AssertCalled(GinkgoT(), "StartImageURLCommand", mock.Anything, commandPath, host.Spec.Status.InstallImage.Image.URL, mock.Anything, svc.scope.Hostname(), []string{"eui.0025388801b4dff2"})).To(BeTrue())
		c := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(c.Message).To(ContainSubstring(`imageURLCommand started`))
	})

	It("returns error when DeviceStringType is wwn but no WWN is configured in rootDeviceHints", func() {
		host := newBaseHost()
		host.Spec.Status.UserData = &corev1.SecretReference{
			Name:      "bootstrap-secret",
			Namespace: host.Namespace,
		}

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateNotStarted, "", nil)

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		svc.scope.HetznerBareMetalMachine.Spec.InstallImage.DeviceStringType = infrav1.DeviceStringTypeWWN
		// RootDeviceHints has no WWN set — empty list
		svc.scope.HetznerBareMetalHost.Spec.RootDeviceHints = &infrav1.RootDeviceHints{}

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: host.Spec.Status.UserData.Name, Namespace: host.Spec.Status.UserData.Namespace}, Data: map[string][]byte{"value": []byte("#cloud-config")}}
		Expect(svc.scope.Client.Create(ctx, secret)).To(Succeed())

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionError{}))
		Expect(res.(actionError).err.Error()).To(ContainSubstring("no WWN is configured in rootDeviceHints"))
	})

	It("records failure when StartImageURLCommand returns non-zero exit", func() {
		host := newBaseHost()
		host.Spec.Status.UserData = &corev1.SecretReference{Name: "bootstrap-secret", Namespace: host.Namespace}

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateNotStarted, "", nil)

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		commandPath := filepath.Join(baremetalImageURLCommandDir, host.Spec.Status.InstallImage.ImageURLCommand)
		sshMock.On("StartImageURLCommand", mock.Anything, commandPath, host.Spec.Status.InstallImage.Image.URL, mock.Anything, svc.scope.Hostname(), []string{"nvme1n1"}).Return(7, "boom", nil)

		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: host.Spec.Status.UserData.Name, Namespace: host.Spec.Status.UserData.Namespace}, Data: map[string][]byte{"value": []byte("#cloud-config")}}
		Expect(svc.scope.Client.Create(ctx, secret)).To(Succeed())

		sshMock.On("GetHardwareDetailsStorage", mock.Anything).Return(sshclient.Output{StdOut: `NAME="nvme1n1" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`})
		svc.scope.HetznerBareMetalHost.Spec.RootDeviceHints = &infrav1.RootDeviceHints{
			WWN: "eui.0025388801b4dff2",
		}
		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionFailed{}))
		c := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(c.Message).To(ContainSubstring("StartImageURLCommand failed with non-zero exit status. Deleting machine"))
	})

	It("times out after 20 minutes", func() {
		host := newBaseHost()
		timeout := metav1.NewTime(time.Now().Add(-21 * time.Minute))
		host.Spec.Status.RebootTriggeredAt = &timeout

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
		sshMock.On("StateOfImageURLCommand", mock.Anything).Return(sshclient.ImageURLCommandStateRunning, "", nil)

		svc := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		res := svc.actionImageInstalling(ctx)
		Expect(res).To(BeAssignableToTypeOf(actionFailed{}))
		c := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(c.Message).To(ContainSubstring("ImageURLCommand timed out"))
	})
})

var _ = Describe("test validateRootDeviceWwnsAreSubsetOfExistingWwns", func() {
	It("should return error when storageDevices is empty", func() {
		rootDeviceHints := &infrav1.RootDeviceHints{WWN: "wwn1"}
		storageDevices := []infrav1.Storage{}

		err := validateRootDeviceWwnsAreSubsetOfExistingWwns(rootDeviceHints, storageDevices)
		Expect(err).ToNot(BeNil())
		expectedError := fmt.Errorf(`%w for root device hint "wwn1". Known WWNs: []`, errMissingStorageDevice)
		Expect(err).To(Equal(expectedError))
	})
	It("should return nil when both rootDeviceHints and storageDevices are empty", func() {
		rootDeviceHints := &infrav1.RootDeviceHints{}
		storageDevices := []infrav1.Storage{}

		err := validateRootDeviceWwnsAreSubsetOfExistingWwns(rootDeviceHints, storageDevices)
		Expect(err).To(BeNil())
	})
	It("should return an error when rootDeviceHints contains WWNs not present in storageDevices", func() {
		rootDeviceHints := &infrav1.RootDeviceHints{WWN: "wwn3"}
		storageDevices := []infrav1.Storage{
			{WWN: "wwn1"},
			{WWN: "wwn2"},
		}

		err := validateRootDeviceWwnsAreSubsetOfExistingWwns(rootDeviceHints, storageDevices)
		Expect(err).NotTo(BeNil())
		expectedError := fmt.Errorf(`%w for root device hint "wwn3". Known WWNs: [wwn1 wwn2]`, errMissingStorageDevice)
		Expect(err).To(Equal(expectedError))
	})
	It("should return nil when rootDeviceHints contains WWNs present in storageDevices", func() {
		rootDeviceHints := &infrav1.RootDeviceHints{WWN: "wwn2"}
		storageDevices := []infrav1.Storage{
			{WWN: "wwn1"},
			{WWN: "wwn2"},
			{WWN: "wwn3"},
		}

		err := validateRootDeviceWwnsAreSubsetOfExistingWwns(rootDeviceHints, storageDevices)
		Expect(err).To(BeNil())
	})
})

var _ = Describe("obtainHardwareDetailsNics", func() {
	type testCaseObtainHardwareDetailsNics struct {
		stdout         string
		expectedOutput []infrav1.NIC
	}
	DescribeTable("Complete successfully",
		func(tc testCaseObtainHardwareDetailsNics) {
			sshMock := &sshmock.Client{}
			sshMock.On("GetHardwareDetailsNics", mock.Anything).Return(sshclient.Output{StdOut: tc.stdout})

			Expect(obtainHardwareDetailsNics(context.Background(), sshMock)).Should(Equal(tc.expectedOutput))
		},
		Entry("proper response", testCaseObtainHardwareDetailsNics{
			stdout: `name="eth0" model="Realtek Semiconductor Co." mac="a8:a1:59:94:19:42" ip="23.88.6.239/26" speedMbps="1000"
	name="eth0" model="Realtek Semiconductor Co." mac="a8:a1:59:94:19:42" ip="2a01:4f8:272:3e0f::2/64" speedMbps="1000"`,
			expectedOutput: []infrav1.NIC{
				{
					Name:      "eth0",
					Model:     "Realtek Semiconductor Co.",
					MAC:       "a8:a1:59:94:19:42",
					IP:        "23.88.6.239/26",
					SpeedMbps: 1000,
				}, {
					Name:      "eth0",
					Model:     "Realtek Semiconductor Co.",
					MAC:       "a8:a1:59:94:19:42",
					IP:        "2a01:4f8:272:3e0f::2/64",
					SpeedMbps: 1000,
				},
			},
		}),
	)
})

var _ = Describe("obtainHardwareDetailsStorage", func() {
	type testCaseObtainHardwareDetailsStorage struct {
		stdout               string
		expectedOutput       []infrav1.Storage
		expectedErrorMessage *string
	}
	DescribeTable("Complete successfully",
		func(tc testCaseObtainHardwareDetailsStorage) {
			sshMock := &sshmock.Client{}
			sshMock.On("GetHardwareDetailsStorage", mock.Anything).Return(sshclient.Output{StdOut: tc.stdout})

			storageDevices, err := obtainHardwareDetailsStorage(context.Background(), sshMock)
			Expect(storageDevices).Should(Equal(tc.expectedOutput))
			if tc.expectedErrorMessage != nil {
				Expect(err.Error()).Should(ContainSubstring(*tc.expectedErrorMessage))
			} else {
				Expect(err).To(Succeed())
			}
		},
		Entry("proper response", testCaseObtainHardwareDetailsStorage{
			stdout: `NAME="loop0" TYPE="loop" HCTL="" MODEL="" VENDOR="" SERIAL="" SIZE="3068773888" WWN="" ROTA="0"
NAME="nvme2n1" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee8" ROTA="0"
NAME="nvme1n1" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`,
			expectedOutput: []infrav1.Storage{
				{
					Name:         "nvme2n1",
					HCTL:         "",
					Model:        "SAMSUNG MZVL22T0HBLB-00B00",
					Vendor:       "",
					SerialNumber: "S677NF0R402742",
					SizeBytes:    2048408248320,
					SizeGB:       2048,
					WWN:          "eui.002538b411b2cee8",
					Rota:         false,
				},
				{
					Name:         "nvme1n1",
					HCTL:         "",
					Model:        "SAMSUNG MZVLB512HAJQ-00000",
					Vendor:       "",
					SerialNumber: "S3W8NX0N811178",
					SizeBytes:    512110190592,
					SizeGB:       512,
					WWN:          "eui.0025388801b4dff2",
					Rota:         false,
				},
			},
			expectedErrorMessage: nil,
		}),
		Entry("wrong rota", testCaseObtainHardwareDetailsStorage{
			stdout: `NAME="loop0" TYPE="loop" HCTL="" MODEL="" VENDOR="" SERIAL="" SIZE="3068773888" WWN="" ROTA="2"
	NAME="nvme2n1" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee8" ROTA="0"
	NAME="nvme1n1" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`,
			expectedOutput:       nil,
			expectedErrorMessage: ptr.To("unknown rota"),
		}),
	)
})

var _ = Describe("handleIncompleteBoot", func() {
	Context("correct hostname == rescue", func() {
		type testCaseHandleIncompleteBootCorrectHostname struct {
			isRebootIntoRescue    bool
			isTimeOut             bool
			isConnectionRefused   bool
			hostErrorType         infrav1.ErrorType
			expectedReturnError   error
			expectedHostErrorType infrav1.ErrorType
		}
		DescribeTable("hostName = rescue, varying error type and ssh client response - robot client giving all positive results, no timeouts",
			func(tc testCaseHandleIncompleteBootCorrectHostname) {
				robotMock := robotmock.Client{}
				robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(nil, nil)
				robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
				robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

				host := helpers.BareMetalHost("test-host", "default",
					helpers.WithRebootTypes([]infrav1.RebootType{
						infrav1.RebootTypeSoftware,
						infrav1.RebootTypeHardware,
						infrav1.RebootTypePower,
					}),
					helpers.WithSSHSpec(),
					helpers.WithSSHStatus(),
					helpers.WithError(tc.hostErrorType, "", 1),
				)
				service := newTestService(host, &robotMock, nil, nil, nil)
				ctx := context.Background()
				if tc.expectedReturnError == nil {
					_, err := service.handleIncompleteBoot(ctx, tc.isRebootIntoRescue, tc.isTimeOut, tc.isConnectionRefused)
					Expect(err).To(Succeed())
				} else {
					_, err := service.handleIncompleteBoot(ctx, tc.isRebootIntoRescue, tc.isTimeOut, tc.isConnectionRefused)
					Expect(err).Should(Equal(tc.expectedReturnError))
				}

				Expect(host.Spec.Status.ErrorType).To(Equal(tc.expectedHostErrorType))
			},
			Entry("timeout, no errorType", testCaseHandleIncompleteBootCorrectHostname{
				isRebootIntoRescue:    true,
				isTimeOut:             true,
				isConnectionRefused:   false,
				hostErrorType:         infrav1.ErrorType(""),
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSSHRebootTriggered,
			}),
			Entry("timeout,ErrorType == ErrorTypeSoftwareRebootTriggered", testCaseHandleIncompleteBootCorrectHostname{
				isRebootIntoRescue:    true,
				isTimeOut:             true,
				isConnectionRefused:   false,
				hostErrorType:         infrav1.ErrorTypeSoftwareRebootTriggered,
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
			}),
			Entry("timeout,ErrorType == ErrorTypeHardwareRebootTriggered", testCaseHandleIncompleteBootCorrectHostname{
				isRebootIntoRescue:    true,
				isTimeOut:             true,
				isConnectionRefused:   false,
				hostErrorType:         infrav1.ErrorTypeHardwareRebootTriggered,
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
			}),
			Entry("timeout,ErrorType == ErrorTypeSoftwareRebootTriggered", testCaseHandleIncompleteBootCorrectHostname{
				isRebootIntoRescue:    true,
				isTimeOut:             true,
				isConnectionRefused:   false,
				hostErrorType:         infrav1.ErrorTypeSoftwareRebootTriggered,
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
			}),
			Entry("timeout,ErrorType == ErrorTypeHardwareRebootTriggered", testCaseHandleIncompleteBootCorrectHostname{
				isRebootIntoRescue:    true,
				isTimeOut:             true,
				isConnectionRefused:   false,
				hostErrorType:         infrav1.ErrorTypeHardwareRebootTriggered,
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
			}),
			Entry("timeout,ErrorType == ErrorTypeSSHRebootTriggered", testCaseHandleIncompleteBootCorrectHostname{
				isRebootIntoRescue:    true,
				isTimeOut:             false,
				isConnectionRefused:   false,
				hostErrorType:         infrav1.ErrorTypeSSHRebootTriggered,
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
			}),
			Entry("wrong boot", testCaseHandleIncompleteBootCorrectHostname{
				isRebootIntoRescue:    false,
				isTimeOut:             false,
				isConnectionRefused:   false,
				hostErrorType:         infrav1.ErrorType(""),
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
			}),
		)

		type testCaseHandleIncompleteBootDifferentResetTypes struct {
			isTimeOut             bool
			isConnectionRefused   bool
			rebootTypes           []infrav1.RebootType
			hostErrorType         infrav1.ErrorType
			expectedHostErrorType infrav1.ErrorType
			expectedRebootType    infrav1.RebootType
		}
		// Test with different reset type only software on machine
		DescribeTable("Different reset types",
			func(tc testCaseHandleIncompleteBootDifferentResetTypes) {
				robotMock := robotmock.Client{}
				robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(nil, nil)
				robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
				robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

				host := helpers.BareMetalHost("test-host", "default",
					helpers.WithSSHSpec(),
					helpers.WithSSHStatus(),
					helpers.WithError(tc.hostErrorType, "", 1),
					// RebootTriggeredAt must be old so timeout checks fire for isTimeOut=true entries
					helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Hour))),
					helpers.WithRebootTypes(tc.rebootTypes),
				)
				service := newTestService(host, &robotMock, nil, nil, nil)
				ctx := context.Background()
				_, err := service.handleIncompleteBoot(ctx, true, tc.isTimeOut, tc.isConnectionRefused)
				Expect(err).To(Succeed())
				Expect(host.Spec.Status.ErrorType).To(Equal(tc.expectedHostErrorType))
				if tc.expectedRebootType != infrav1.RebootType("") {
					Expect(robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, tc.expectedRebootType)).To(BeTrue())
				} else {
					Expect(robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)).To(BeTrue())
				}
			},
			Entry("timeout, no errorType, only hw reset", testCaseHandleIncompleteBootDifferentResetTypes{
				isTimeOut:             true,
				isConnectionRefused:   false,
				rebootTypes:           []infrav1.RebootType{infrav1.RebootTypeHardware},
				hostErrorType:         infrav1.ErrorTypeSSHRebootTriggered,
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
				expectedRebootType:    infrav1.RebootTypeHardware,
			}),
			Entry("wrong boot, only hw reset", testCaseHandleIncompleteBootDifferentResetTypes{
				isTimeOut:             false,
				isConnectionRefused:   false,
				rebootTypes:           []infrav1.RebootType{infrav1.RebootTypeHardware},
				hostErrorType:         infrav1.ErrorType(""),
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
				expectedRebootType:    infrav1.RebootTypeHardware,
			}),
			Entry("wrong boot, only hw reset, errorType =ErrorTypeSSHRebootTriggered", testCaseHandleIncompleteBootDifferentResetTypes{
				isTimeOut:             false,
				isConnectionRefused:   false,
				rebootTypes:           []infrav1.RebootType{infrav1.RebootTypeHardware},
				hostErrorType:         infrav1.ErrorTypeSSHRebootTriggered,
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
				expectedRebootType:    infrav1.RebootTypeHardware,
			}),
			Entry("wrong boot, errorType =ErrorTypeSSHRebootTriggered", testCaseHandleIncompleteBootDifferentResetTypes{
				isTimeOut:             false,
				isConnectionRefused:   false,
				rebootTypes:           []infrav1.RebootType{infrav1.RebootTypeSoftware, infrav1.RebootTypeHardware},
				hostErrorType:         infrav1.ErrorTypeSSHRebootTriggered,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
				expectedRebootType:    infrav1.RebootTypeSoftware,
			}),
			Entry("wrong boot,  errorType =ErrorTypeSoftwareRebootTriggered", testCaseHandleIncompleteBootDifferentResetTypes{
				isTimeOut:             false,
				isConnectionRefused:   false,
				rebootTypes:           []infrav1.RebootType{infrav1.RebootTypeSoftware, infrav1.RebootTypeHardware},
				hostErrorType:         infrav1.ErrorTypeSoftwareRebootTriggered,
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
				expectedRebootType:    infrav1.RebootTypeHardware,
			}),
		)

		type testCaseHandleIncompleteBootDifferentTimeouts struct {
			hostErrorType         infrav1.ErrorType
			rebootTriggeredAt     time.Time
			expectedHostErrorType infrav1.ErrorType
			expectedRebootType    infrav1.RebootType
		}

		// Test with reached timeouts
		DescribeTable("Different timeouts",
			func(tc testCaseHandleIncompleteBootDifferentTimeouts) {
				robotMock := robotmock.Client{}
				robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(nil, nil)
				robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
				robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

				host := helpers.BareMetalHost("test-host", "default",
					helpers.WithRebootTypes([]infrav1.RebootType{
						infrav1.RebootTypeSoftware,
						infrav1.RebootTypeHardware,
						infrav1.RebootTypePower,
					}),
					helpers.WithSSHSpec(),
					helpers.WithSSHStatus(),
					helpers.WithError(tc.hostErrorType, "", 1),
					helpers.WithRebootTriggeredAt(metav1.Time{Time: tc.rebootTriggeredAt}),
				)
				service := newTestService(host, &robotMock, nil, nil, nil)

				ctx := context.Background()
				_, err := service.handleIncompleteBoot(ctx, true, true, false)
				Expect(err).To(Succeed())
				Expect(host.Spec.Status.ErrorType).To(Equal(tc.expectedHostErrorType))
				if tc.expectedRebootType != infrav1.RebootType("") {
					Expect(robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, tc.expectedRebootType)).To(BeTrue())
				} else {
					Expect(robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)).To(BeTrue())
				}
			},
			Entry("timed out sw reset", testCaseHandleIncompleteBootDifferentTimeouts{
				hostErrorType:         infrav1.ErrorTypeSoftwareRebootTriggered,
				rebootTriggeredAt:     time.Now().Add(-15 * time.Minute),
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
				expectedRebootType:    infrav1.RebootTypeHardware,
			}),
			Entry("not timed out hw reset", testCaseHandleIncompleteBootDifferentTimeouts{
				hostErrorType:         infrav1.ErrorTypeHardwareRebootTriggered,
				rebootTriggeredAt:     time.Now().Add(-2 * time.Minute),
				expectedHostErrorType: infrav1.ErrorTypeHardwareRebootTriggered,
				expectedRebootType:    infrav1.RebootType(""),
			}),
			Entry("not timed out sw reset", testCaseHandleIncompleteBootDifferentTimeouts{
				hostErrorType:         infrav1.ErrorTypeSoftwareRebootTriggered,
				rebootTriggeredAt:     time.Now().Add(-3 * time.Minute),
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
				expectedRebootType:    infrav1.RebootType(""),
			}),
		)
		It("returns failed if connection error and timed out", func() {
			robotMock := robotmock.Client{}
			robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(nil, nil)
			robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
			robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

			host := helpers.BareMetalHost("test-host", "default",
				helpers.WithRebootTypes([]infrav1.RebootType{
					infrav1.RebootTypeSoftware,
					infrav1.RebootTypeHardware,
					infrav1.RebootTypePower,
				}),
				helpers.WithSSHSpec(),
				helpers.WithSSHStatus(),
				helpers.WithError(infrav1.ErrorTypeConnectionError, "", 1),
				helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-30*time.Minute))),
			)
			service := newTestService(host, &robotMock, nil, nil, nil)

			ctx := context.Background()
			failed, err := service.handleIncompleteBoot(ctx, true, false, true)
			Expect(err).ToNot(BeNil())
			Expect(failed).To(BeTrue())
			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeConnectionError))
			Expect(robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)).To(BeTrue())
		})

		DescribeTable("fails if hardware reboot times out",
			func(isRebootIntoRescue bool) {
				robotMock := robotmock.Client{}
				robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

				host := helpers.BareMetalHost("test-host", "default",
					helpers.WithRebootTypes([]infrav1.RebootType{
						infrav1.RebootTypeSoftware,
						infrav1.RebootTypeHardware,
						infrav1.RebootTypePower,
					}),
					helpers.WithSSHSpec(),
					helpers.WithSSHStatus(),
					helpers.WithError(infrav1.ErrorTypeHardwareRebootTriggered, "", 1),
					helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Hour))),
				)
				service := newTestService(host, &robotMock, nil, nil, nil)

				ctx := context.Background()
				failed, err := service.handleIncompleteBoot(ctx, isRebootIntoRescue, true, false)
				Expect(err).ToNot(Succeed())
				Expect(failed).To(BeTrue())
				Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeHardwareRebootTriggered))
				Expect(v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition).Reason).To(Equal(infrav1.RebootTimedOutReason))
				Expect(robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)).To(BeTrue())
			},
			Entry("rescue", true),
			Entry("node", false),
		)

		DescribeTable("fails right away if the server booted into the wrong system after the hardware reboot",
			func(isRebootIntoRescue bool) {
				robotMock := robotmock.Client{}
				robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

				// the hardware reset was sent 2 minutes ago, so hardwareResetTimeout has not passed yet
				host := helpers.BareMetalHost("test-host", "default",
					helpers.WithRebootTypes([]infrav1.RebootType{
						infrav1.RebootTypeSoftware,
						infrav1.RebootTypeHardware,
						infrav1.RebootTypePower,
					}),
					helpers.WithSSHSpec(),
					helpers.WithSSHStatus(),
					helpers.WithError(infrav1.ErrorTypeHardwareRebootTriggered, "", 1),
					helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-2*time.Minute))),
				)
				service := newTestService(host, &robotMock, nil, nil, nil)

				ctx := context.Background()
				failed, err := service.handleIncompleteBoot(ctx, isRebootIntoRescue, false, false)
				Expect(err).ToNot(Succeed())
				Expect(failed).To(BeTrue())
				Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeHardwareRebootTriggered))
				Expect(v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition).Reason).To(Equal(infrav1.BootedIntoWrongSystemReason))
				Expect(v1beta2conditions.Get(host, infrav1.HetznerBareMetalHostProvisionSucceededV1Beta2Condition).Reason).To(Equal(infrav1.HetznerBareMetalHostBootedIntoWrongSystemV1Beta2Reason))
				Expect(robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)).To(BeTrue())
			},
			Entry("rescue", true),
			Entry("node", false),
		)
	})

	Context("hostname rescue vs machinename", func() {
		type testCaseHandleIncompleteBoot struct {
			isRebootIntoRescue    bool
			hostErrorType         infrav1.ErrorType
			expectedReturnError   error
			expectedHostErrorType infrav1.ErrorType
			expectsRescueCall     bool
		}

		DescribeTable("vary hostname and see whether rescue gets triggered",
			func(tc testCaseHandleIncompleteBoot) {
				robotMock := robotmock.Client{}
				robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(nil, nil)
				robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
				robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

				host := helpers.BareMetalHost("test-host", "default",
					helpers.WithRebootTypes([]infrav1.RebootType{
						infrav1.RebootTypeSoftware,
						infrav1.RebootTypeHardware,
						infrav1.RebootTypePower,
					}),
					helpers.WithSSHSpec(),
					helpers.WithSSHStatus(),
					helpers.WithError(tc.hostErrorType, "", 1),
				)
				service := newTestService(host, &robotMock, nil, nil, nil)

				ctx := context.Background()
				if tc.expectedReturnError == nil {
					_, err := service.handleIncompleteBoot(ctx, tc.isRebootIntoRescue, false, false)
					Expect(err).To(Succeed())
				} else {
					_, err := service.handleIncompleteBoot(ctx, tc.isRebootIntoRescue, false, false)
					Expect(err).Should(Equal(tc.expectedReturnError))
				}
				Expect(host.Spec.Status.ErrorType).To(Equal(tc.expectedHostErrorType))
				if tc.expectsRescueCall {
					Expect(robotMock.AssertCalled(GinkgoT(), "GetBootRescue", mock.Anything)).To(BeTrue())
				} else {
					Expect(robotMock.AssertNotCalled(GinkgoT(), "GetBootRescue", mock.Anything)).To(BeTrue())
				}
			},
			Entry("hostname == rescue", testCaseHandleIncompleteBoot{
				isRebootIntoRescue:    true,
				hostErrorType:         infrav1.ErrorType(""),
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
				expectsRescueCall:     true,
			}),
			Entry("hostname != rescue", testCaseHandleIncompleteBoot{
				isRebootIntoRescue:    false,
				hostErrorType:         infrav1.ErrorType(""),
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
				expectsRescueCall:     false,
			}),
			Entry("hostname == rescue, ErrType == ErrorTypeSSHRebootTriggered", testCaseHandleIncompleteBoot{
				isRebootIntoRescue:    true,
				hostErrorType:         infrav1.ErrorTypeSSHRebootTriggered,
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
				expectsRescueCall:     true,
			}),
			Entry("hostname != rescue, ErrType == ErrorTypeSSHRebootTriggered", testCaseHandleIncompleteBoot{
				isRebootIntoRescue:    false,
				hostErrorType:         infrav1.ErrorTypeSSHRebootTriggered,
				expectedReturnError:   nil,
				expectedHostErrorType: infrav1.ErrorTypeSoftwareRebootTriggered,
				expectsRescueCall:     false,
			}),
		)
	})

	Context("connection refused", func() {
		DescribeTable("keeps the reboot method in the host status while the timeout has not passed",
			func(errorType infrav1.ErrorType) {
				robotMock := robotmock.Client{}
				robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

				host := helpers.BareMetalHost("test-host", "default",
					helpers.WithRebootTypes([]infrav1.RebootType{
						infrav1.RebootTypeSoftware,
						infrav1.RebootTypeHardware,
					}),
					helpers.WithSSHSpec(),
					helpers.WithSSHStatus(),
					helpers.WithError(errorType, "", 1),
					helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Minute))),
				)
				service := newTestService(host, &robotMock, nil, nil, nil)

				failed, err := service.handleIncompleteBoot(context.Background(), true, false, true)
				Expect(err).To(Succeed())
				Expect(failed).To(BeFalse())
				Expect(host.Spec.Status.ErrorType).To(Equal(errorType))
				Expect(robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)).To(BeTrue())
			},
			Entry("ssh reboot", infrav1.ErrorTypeSSHRebootTriggered),
			Entry("software reboot", infrav1.ErrorTypeSoftwareRebootTriggered),
			Entry("hardware reboot", infrav1.ErrorTypeHardwareRebootTriggered),
		)

		It("clears a stored ErrorTypeConnectionError once ssh answers again", func() {
			robotMock := robotmock.Client{}
			robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(nil, nil)
			robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
			robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)

			host := helpers.BareMetalHost("test-host", "default",
				helpers.WithRebootTypes([]infrav1.RebootType{
					infrav1.RebootTypeSoftware,
					infrav1.RebootTypeHardware,
				}),
				helpers.WithSSHSpec(),
				helpers.WithSSHStatus(),
				helpers.WithError(infrav1.ErrorTypeConnectionError, "", 1),
				helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Hour))),
			)
			service := newTestService(host, &robotMock, nil, nil, nil)

			failed, err := service.handleIncompleteBoot(context.Background(), true, true, false)
			Expect(err).To(Succeed())
			Expect(failed).To(BeFalse())
			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeSSHRebootTriggered))
		})
	})
})

var _ = Describe("ensureSSHKey", func() {
	defaultFingerPrint := "my-fingerprint"

	It("sets an error error if a key that exists under another name is uploaded", func() {
		secret := helpers.GetDefaultSSHSecret("ssh-secret", "default")
		robotMock := robotmock.Client{}
		sshSecretKeyRef := infrav1.SSHSecretKeyRef{
			Name:       "sshkey-name",
			PublicKey:  "public-key",
			PrivateKey: "private-key",
		}
		robotMock.On("SetSSHKey", string(secret.Data[sshSecretKeyRef.Name]), mock.Anything).Return(
			nil, models.Error{Code: models.ErrorCodeKeyAlreadyExists, Message: "key already exists"},
		)
		robotMock.On("ListSSHKeys").Return([]models.Key{
			{
				Name:        "secret2",
				Fingerprint: "my fingerprint",
			},
			{
				Name:        "secret3",
				Fingerprint: "my fingerprint",
			},
		}, nil)

		host := helpers.BareMetalHost("test-host", "default")

		service := newTestService(host, &robotMock, nil, nil, nil)

		sshKey, actResult := service.ensureSSHKey(infrav1.SSHSecretRef{
			Name: "secret-name",
			Key:  sshSecretKeyRef,
		}, secret)

		emptySSHKey := infrav1.SSHKey{}
		Expect(sshKey).To(Equal(emptySSHKey))
		Expect(actResult).To(BeAssignableToTypeOf(actionFailed{}))
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.PreparationError))
	})

	type testCaseEnsureSSHKey struct {
		hetznerSSHKeys       []models.Key
		sshSecretKeyRef      infrav1.SSHSecretKeyRef
		expectedFingerprint  string
		expectedActionResult actionResult
		expectSetSSHKey      bool
	}

	DescribeTable("ensureSSHKey",
		func(tc testCaseEnsureSSHKey) {
			secret := helpers.GetDefaultSSHSecret("ssh-secret", "default")
			robotMock := robotmock.Client{}
			robotMock.On("SetSSHKey", string(secret.Data[tc.sshSecretKeyRef.Name]), mock.Anything).Return(
				&models.Key{Name: tc.sshSecretKeyRef.Name, Fingerprint: defaultFingerPrint}, nil,
			)
			robotMock.On("ListSSHKeys").Return(tc.hetznerSSHKeys, nil)

			host := helpers.BareMetalHost("test-host", "default")

			service := newTestService(host, &robotMock, nil, nil, nil)

			sshKey, actResult := service.ensureSSHKey(infrav1.SSHSecretRef{
				Name: "secret-name",
				Key:  tc.sshSecretKeyRef,
			}, secret)

			Expect(sshKey.Fingerprint).To(Equal(tc.expectedFingerprint))
			Expect(actResult).Should(BeAssignableToTypeOf(tc.expectedActionResult))
			if tc.expectSetSSHKey {
				Expect(robotMock.AssertCalled(GinkgoT(), "SetSSHKey", string(secret.Data[tc.sshSecretKeyRef.Name]), mock.Anything)).To(BeTrue())
			} else {
				Expect(robotMock.AssertNotCalled(GinkgoT(), "SetSSHKey", string(secret.Data[tc.sshSecretKeyRef.Name]), mock.Anything)).To(BeTrue())
			}
		},
		Entry("empty list", testCaseEnsureSSHKey{
			hetznerSSHKeys: nil,
			sshSecretKeyRef: infrav1.SSHSecretKeyRef{
				Name:       "sshkey-name",
				PublicKey:  "public-key",
				PrivateKey: "private-key",
			},
			expectedFingerprint:  defaultFingerPrint,
			expectedActionResult: actionComplete{},
			expectSetSSHKey:      true,
		}),
		Entry("secret in list", testCaseEnsureSSHKey{
			hetznerSSHKeys: []models.Key{
				{
					Name:        "my-name",
					Fingerprint: "my-fingerprint",
				},
			},
			sshSecretKeyRef: infrav1.SSHSecretKeyRef{
				Name:       "sshkey-name",
				PublicKey:  "public-key",
				PrivateKey: "private-key",
			},
			expectedFingerprint:  "my-fingerprint",
			expectedActionResult: actionComplete{},
			expectSetSSHKey:      false,
		}),
		Entry(
			"secret not in list", testCaseEnsureSSHKey{
				hetznerSSHKeys: []models.Key{
					{
						Name:        "secret2",
						Fingerprint: "my fingerprint",
					},
					{
						Name:        "secret3",
						Fingerprint: "my fingerprint",
					},
				},
				sshSecretKeyRef: infrav1.SSHSecretKeyRef{
					Name:       "sshkey-name",
					PublicKey:  "public-key",
					PrivateKey: "private-key",
				},
				expectedFingerprint:  defaultFingerPrint,
				expectedActionResult: actionComplete{},
				expectSetSSHKey:      true,
			}),
	)
})

var _ = Describe("actionPreparing", func() {
	It("continues when Robot omits rescue availability from the server response", func() {
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(22),
		)

		robotMock := robotmock.Client{}
		robotMock.On("GetBMServer", mock.Anything).Return(&models.Server{
			ServerNumber:  1,
			ServerIP:      "1.2.3.4",
			ServerIPv6Net: "2a01:4f9:3051:12ce::",
			Rescue:        false,
		}, nil)
		robotMock.On("ListSSHKeys").Return([]models.Key{}, nil)
		robotMock.On("SetSSHKey", mock.Anything, mock.Anything).Return(
			&models.Key{Name: rescueSSHKeyName, Fingerprint: sshFingerprint},
			nil,
		)
		robotMock.On("GetReboot", mock.Anything).Return(&models.Reset{Type: []string{"sw", "hw"}}, nil)
		robotMock.On("DeleteBootRescue", mock.Anything).Return(&models.Rescue{Active: false}, nil)
		robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(&models.Rescue{Active: true}, nil)
		robotMock.On("RebootBMServer", mock.Anything, infrav1.RebootTypeSoftware).Return(&models.ResetPost{}, nil)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{})

		service := newTestService(
			host,
			&robotMock,
			bmmock.NewSSHFactory(sshMock, sshMock, sshMock),
			helpers.GetDefaultSSHSecret(osSSHKeyName, "default"),
			helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"),
		)

		actResult := service.actionPreparing(context.Background())

		Expect(actResult).To(BeAssignableToTypeOf(actionComplete{}))
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeSoftwareRebootTriggered))
		Expect(host.Spec.Status.IPv4).To(Equal("1.2.3.4"))
		Expect(host.Spec.Status.IPv6).To(Equal("2a01:4f9:3051:12ce::1"))
		Expect(robotMock.AssertCalled(GinkgoT(), "DeleteBootRescue", mock.Anything)).To(BeTrue())
		Expect(robotMock.AssertCalled(GinkgoT(), "SetBootRescue", mock.Anything, sshFingerprint)).To(BeTrue())
	})

	It("stores the Robot product and leaves hardwareDetails nil", func() {
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(22),
		)

		robotMock := robotmock.Client{}
		robotMock.On("GetBMServer", mock.Anything).Return(&models.Server{
			ServerNumber: 1,
			ServerIP:     "1.2.3.4",
			Product:      "EX44",
		}, nil)
		robotMock.On("ListSSHKeys").Return([]models.Key{}, nil)
		robotMock.On("SetSSHKey", mock.Anything, mock.Anything).Return(
			&models.Key{Name: rescueSSHKeyName, Fingerprint: sshFingerprint},
			nil,
		)
		robotMock.On("GetReboot", mock.Anything).Return(&models.Reset{Type: []string{"sw", "hw"}}, nil)
		robotMock.On("DeleteBootRescue", mock.Anything).Return(&models.Rescue{Active: false}, nil)
		robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(&models.Rescue{Active: true}, nil)
		robotMock.On("RebootBMServer", mock.Anything, infrav1.RebootTypeSoftware).Return(&models.ResetPost{}, nil)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{})

		service := newTestService(
			host,
			&robotMock,
			bmmock.NewSSHFactory(sshMock, sshMock, sshMock),
			helpers.GetDefaultSSHSecret(osSSHKeyName, "default"),
			helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"),
		)

		Expect(service.actionPreparing(context.Background())).To(BeAssignableToTypeOf(actionComplete{}))

		Expect(host.Spec.Status.RobotProduct).To(Equal("EX44"))
		// nodeAddresses returns no addresses while hardwareDetails is nil, so preparing must not set it.
		Expect(host.Spec.Status.HardwareDetails).To(BeNil())
	})

	It("replaces the stored reboot types with the ones Robot offers now", func() {
		// rebootTypes still has power and power_long, but Robot no longer offers them
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(22),
			helpers.WithRebootTypes([]infrav1.RebootType{
				infrav1.RebootTypePower,
				infrav1.RebootTypePowerLong,
				infrav1.RebootTypeHardware,
				infrav1.RebootTypeManual,
			}),
		)

		robotMock := robotmock.Client{}
		robotMock.On("GetBMServer", mock.Anything).Return(&models.Server{ServerNumber: 1, ServerIP: "1.2.3.4"}, nil)
		robotMock.On("ListSSHKeys").Return([]models.Key{}, nil)
		robotMock.On("SetSSHKey", mock.Anything, mock.Anything).Return(
			&models.Key{Name: rescueSSHKeyName, Fingerprint: sshFingerprint},
			nil,
		)
		robotMock.On("GetReboot", mock.Anything).Return(&models.Reset{Type: []string{"sw", "hw", "man"}}, nil)
		robotMock.On("DeleteBootRescue", mock.Anything).Return(&models.Rescue{Active: false}, nil)
		robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(&models.Rescue{Active: true}, nil)
		robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(&models.ResetPost{}, nil)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{})

		service := newTestService(
			host,
			&robotMock,
			bmmock.NewSSHFactory(sshMock, sshMock, sshMock),
			helpers.GetDefaultSSHSecret(osSSHKeyName, "default"),
			helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"),
		)

		Expect(service.actionPreparing(context.Background())).To(BeAssignableToTypeOf(actionComplete{}))

		// rebootAndErrorTypeAfterTimeout picks sw from the new list. With the old list it would pick power_long.
		Expect(host.Spec.Status.RebootTypes).To(Equal([]infrav1.RebootType{
			infrav1.RebootTypeSoftware,
			infrav1.RebootTypeHardware,
			infrav1.RebootTypeManual,
		}))
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypeSoftware)
		robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePowerLong)
	})

	It("sets a permanent error when the server has no IPv4", func() {
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(22),
		)

		robotMock := robotmock.Client{}
		robotMock.On("GetBMServer", mock.Anything).Return(&models.Server{
			ServerNumber:  1,
			ServerIP:      "",
			ServerIPv6Net: "2a01:4f9:3051:12ce::",
		}, nil)

		service := newTestService(
			host,
			&robotMock,
			nil,
			helpers.GetDefaultSSHSecret(osSSHKeyName, "default"),
			helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"),
		)

		actResult := service.actionPreparing(context.Background())

		Expect(actResult).To(BeAssignableToTypeOf(actionStop{}))
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.PermanentError))
		Expect(host.Spec.Status.ErrorMessage).To(ContainSubstring("no IPv4"))
		Expect(host.Spec.Status.IPv4).To(BeEmpty())
		Expect(host.Annotations).To(HaveKey(infrav1.PermanentErrorAnnotation))
		actionCompletedCondition := v1beta2conditions.Get(host, infrav1.HetznerBareMetalHostActionCompletedV1Beta2Condition)
		Expect(actionCompletedCondition).NotTo(BeNil())
		Expect(actionCompletedCondition.Status).To(Equal(metav1.ConditionFalse))
		Expect(actionCompletedCondition.Reason).To(Equal(infrav1.HetznerBareMetalHostActionCompletedPermanentErrorV1Beta2Reason))
	})
})

var _ = Describe("analyzeSSHOutputInstallImage", func() {
	type testCaseAnalyzeSSHOutputInstallImageOutErr struct {
		err                         error
		rescueActive                bool
		expectedIsTimeout           bool
		expectedIsConnectionRefused bool
		expectedErrMessage          string
	}

	DescribeTable("analyzeSSHOutputInstallImage - out.Err",
		func(tc testCaseAnalyzeSSHOutputInstallImageOutErr) {
			host := helpers.BareMetalHost(
				"test-host",
				"default",
			)

			robotMock := robotmock.Client{}
			robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: tc.rescueActive}, nil)

			service := newTestService(host, &robotMock, nil, nil, nil)

			isTimeout, isConnectionRefused, err := service.analyzeSSHOutputRegistering(sshclient.Output{Err: tc.err})
			Expect(isTimeout).To(Equal(tc.expectedIsTimeout))
			Expect(isConnectionRefused).To(Equal(tc.expectedIsConnectionRefused))
			if tc.expectedErrMessage != "" {
				Expect(err).To(Not(BeNil()))
				Expect(err.Error()).To(ContainSubstring(tc.expectedErrMessage))
			} else {
				Expect(err).To(BeNil())
			}
		},
		Entry("timeout error", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         timeout,
			rescueActive:                true,
			expectedIsTimeout:           true,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "",
		}),
		Entry("authenticationFailed error, rescue active", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         sshclient.ErrAuthenticationFailed,
			rescueActive:                true,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "",
		}),
		Entry("authenticationFailed error, rescue not active", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         sshclient.ErrAuthenticationFailed,
			rescueActive:                false,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "wrong ssh key",
		}),
		Entry("connectionRefused error, rescue active", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         syscall.ECONNREFUSED,
			rescueActive:                true,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: true,
			expectedErrMessage:          "",
		}),
		Entry("connectionRefused error, rescue not active", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         syscall.ECONNREFUSED,
			rescueActive:                false,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: true,
			expectedErrMessage:          "",
		}),
	)

	type testCaseAnalyzeSSHOutputInstallImageStdErr struct {
		hasNilErr          bool
		stdErr             string
		hostName           string
		expectedErrMessage string
	}

	DescribeTable("analyzeSSHOutputRegistering - toggle stdErr and hostName",
		func(tc testCaseAnalyzeSSHOutputInstallImageStdErr) {
			var err error
			if !tc.hasNilErr {
				err = errTest
			}

			out := sshclient.Output{
				StdOut: tc.hostName,
				StdErr: tc.stdErr,
				Err:    err,
			}

			host := helpers.BareMetalHost(
				"test-host",
				"default",
			)

			robotMock := robotmock.Client{}
			robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)

			service := newTestService(host, &robotMock, nil, nil, nil)

			isTimeout, isConnectionRefused, err := service.analyzeSSHOutputRegistering(out)
			Expect(isTimeout).To(Equal(false))
			Expect(isConnectionRefused).To(Equal(false))
			if tc.expectedErrMessage != "" {
				Expect(err).To(Not(BeNil()))
				Expect(err.Error()).To(ContainSubstring(tc.expectedErrMessage))
			} else {
				Expect(err).To(BeNil())
			}
		},
		Entry("stderr not empty", testCaseAnalyzeSSHOutputInstallImageStdErr{
			hasNilErr:          true,
			stdErr:             "command failed",
			hostName:           "hostName",
			expectedErrMessage: "failed to get hostname via ssh: StdErr:",
		}),
		Entry("stderr not empty - err != nil", testCaseAnalyzeSSHOutputInstallImageStdErr{
			hasNilErr:          false,
			stdErr:             "command failed",
			hostName:           "",
			expectedErrMessage: "unhandled ssh error while getting hostname",
		}),
		Entry("stderr not empty - wrong hostName", testCaseAnalyzeSSHOutputInstallImageStdErr{
			hasNilErr:          true,
			stdErr:             "command failed",
			hostName:           "",
			expectedErrMessage: "failed to get hostname via ssh: StdErr:",
		}),
		Entry("stderr empty - wrong hostName", testCaseAnalyzeSSHOutputInstallImageStdErr{
			hasNilErr:          true,
			stdErr:             "",
			hostName:           "",
			expectedErrMessage: "hostname is empty",
		}),
	)
})

var _ = Describe("analyzeSSHOutputInstallImage", func() {
	type testCaseAnalyzeSSHOutputInstallImageOutErr struct {
		err                         error
		errFromGetHostNameNil       bool
		port                        int
		expectedIsTimeout           bool
		expectedIsConnectionRefused bool
		expectedErrMessage          string
	}

	DescribeTable("analyzeSSHOutputInstallImage - out.Err",
		func(tc testCaseAnalyzeSSHOutputInstallImageOutErr) {
			sshMock := &sshmock.Client{}
			var errFromGetHostName error
			if !tc.errFromGetHostNameNil {
				errFromGetHostName = errTest
			}
			sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{Err: errFromGetHostName})

			isTimeout, isConnectionRefused, err := analyzeSSHOutputInstallImage(context.Background(), sshclient.Output{Err: tc.err}, sshMock, tc.port)
			Expect(isTimeout).To(Equal(tc.expectedIsTimeout))
			Expect(isConnectionRefused).To(Equal(tc.expectedIsConnectionRefused))
			if tc.expectedErrMessage != "" {
				Expect(err).To(Not(BeNil()))
				Expect(err.Error()).To(ContainSubstring(tc.expectedErrMessage))
			} else {
				Expect(err).To(BeNil())
			}
		},
		Entry("timeout error", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         timeout,
			errFromGetHostNameNil:       true,
			port:                        22,
			expectedIsTimeout:           true,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "",
		}),
		Entry("authenticationFailed error, port 22, no hostName error", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         sshclient.ErrAuthenticationFailed,
			errFromGetHostNameNil:       true,
			port:                        22,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "",
		}),
		Entry("authenticationFailed error, port 22, hostName error", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         sshclient.ErrAuthenticationFailed,
			errFromGetHostNameNil:       false,
			port:                        22,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "wrong ssh key",
		}),
		Entry("authenticationFailed error, port != 22", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         sshclient.ErrAuthenticationFailed,
			errFromGetHostNameNil:       true,
			port:                        23,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "wrong ssh key",
		}),
		Entry("connectionRefused error, port 22", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         syscall.ECONNREFUSED,
			errFromGetHostNameNil:       true,
			port:                        22,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: true,
			expectedErrMessage:          "",
		}),
		Entry("connectionRefused error, port != 22, hostname error", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         syscall.ECONNREFUSED,
			errFromGetHostNameNil:       false,
			port:                        23,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: true,
			expectedErrMessage:          "",
		}),
		Entry("connectionRefused error, port != 22, no hostname error", testCaseAnalyzeSSHOutputInstallImageOutErr{
			err:                         syscall.ECONNREFUSED,
			errFromGetHostNameNil:       true,
			port:                        23,
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          "",
		}),
	)

	type testCaseAnalyzeSSHOutputInstallImageStdErr struct {
		hasNilErr          bool
		stdErr             string
		hasWrongHostName   bool
		expectedErrMessage string
	}

	DescribeTable("analyzeSSHOutputInstallImage - StdErr not empty",
		func(tc testCaseAnalyzeSSHOutputInstallImageStdErr) {
			var err error
			if !tc.hasNilErr {
				err = errTest
			}
			hostName := "rescue"
			if tc.hasWrongHostName {
				hostName = "wrongHostName"
			}

			out := sshclient.Output{
				StdOut: hostName,
				StdErr: tc.stdErr,
				Err:    err,
			}
			isTimeout, isConnectionRefused, err := analyzeSSHOutputInstallImage(context.Background(), out, nil, 22)
			Expect(isTimeout).To(Equal(false))
			Expect(isConnectionRefused).To(Equal(false))
			if tc.expectedErrMessage != "" {
				Expect(err).To(Not(BeNil()))
				Expect(err.Error()).To(ContainSubstring(tc.expectedErrMessage))
			} else {
				Expect(err).To(BeNil())
			}
		},
		Entry("stderr not empty", testCaseAnalyzeSSHOutputInstallImageStdErr{
			hasNilErr:          true,
			stdErr:             "command failed",
			hasWrongHostName:   false,
			expectedErrMessage: "failed to get hostname via ssh: StdErr:",
		}),
		Entry("stderr not empty - err != nil", testCaseAnalyzeSSHOutputInstallImageStdErr{
			hasNilErr:          false,
			stdErr:             "command failed",
			hasWrongHostName:   false,
			expectedErrMessage: "unhandled ssh error while getting hostname",
		}),
		Entry("stderr not empty - wrong hostName", testCaseAnalyzeSSHOutputInstallImageStdErr{
			hasNilErr:          true,
			stdErr:             "command failed",
			hasWrongHostName:   true,
			expectedErrMessage: "failed to get hostname via ssh: StdErr:",
		}),
	)

	type testCaseAnalyzeSSHOutputInstallImageWrongHostname struct {
		hasNilErr          bool
		stdErr             string
		hostName           string
		expectedErrMessage string
	}

	DescribeTable("analyzeSSHOutputInstallImage - wrong hostName",
		func(tc testCaseAnalyzeSSHOutputInstallImageWrongHostname) {
			var err error
			if !tc.hasNilErr {
				err = errTest
			}

			out := sshclient.Output{
				StdOut: tc.hostName,
				StdErr: tc.stdErr,
				Err:    err,
			}
			isTimeout, isConnectionRefused, err := analyzeSSHOutputInstallImage(context.Background(), out, nil, 22)
			Expect(isTimeout).To(Equal(false))
			Expect(isConnectionRefused).To(Equal(false))
			if tc.expectedErrMessage != "" {
				Expect(err).To(Not(BeNil()))
				Expect(err.Error()).To(ContainSubstring(tc.expectedErrMessage))
			} else {
				Expect(err).To(BeNil())
			}
		},
		Entry("empty hostname", testCaseAnalyzeSSHOutputInstallImageWrongHostname{
			hasNilErr:          true,
			stdErr:             "",
			hostName:           "",
			expectedErrMessage: "hostname is empty",
		}),
		Entry("empty hostname - err not empty", testCaseAnalyzeSSHOutputInstallImageWrongHostname{
			hasNilErr:          false,
			stdErr:             "",
			hostName:           "",
			expectedErrMessage: "unhandled ssh error while getting hostname",
		}),
		Entry("empty hostname stderr not empty", testCaseAnalyzeSSHOutputInstallImageWrongHostname{
			hasNilErr:          true,
			stdErr:             "command failed",
			hostName:           "",
			expectedErrMessage: "failed to get hostname via ssh: StdErr:",
		}),
		Entry("hostname == rescue", testCaseAnalyzeSSHOutputInstallImageWrongHostname{
			hasNilErr:          true,
			stdErr:             "",
			hostName:           "rescue",
			expectedErrMessage: "",
		}),
		Entry("hostname == otherHostName", testCaseAnalyzeSSHOutputInstallImageWrongHostname{
			hasNilErr:          true,
			stdErr:             "",
			hostName:           "otherHostName",
			expectedErrMessage: "unexpected hostname",
		}),
	)
})

var _ = Describe("analyzeSSHOutputProvisioned", func() {
	type testCaseAnalyzeSSHOutputProvisioned struct {
		out                         sshclient.Output
		expectedIsTimeout           bool
		expectedIsConnectionRefused bool
		expectedErrMessage          *string
	}

	DescribeTable("analyzeSSHOutputProvisioned",
		func(tc testCaseAnalyzeSSHOutputProvisioned) {
			isTimeout, isConnectionRefused, err := analyzeSSHOutputProvisioned(tc.out)
			Expect(isTimeout).To(Equal(tc.expectedIsTimeout))
			Expect(isConnectionRefused).To(Equal(tc.expectedIsConnectionRefused))
			if tc.expectedErrMessage != nil {
				Expect(err).To(Not(BeNil()))
				Expect(err.Error()).To(ContainSubstring(*tc.expectedErrMessage))
			} else {
				Expect(err).To(BeNil())
			}
		},
		Entry("incorrect boot", testCaseAnalyzeSSHOutputProvisioned{
			out:                         sshclient.Output{StdOut: "wrong_hostname"},
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          ptr.To("unexpected hostname"),
		}),
		Entry("timeout error", testCaseAnalyzeSSHOutputProvisioned{
			out:                         sshclient.Output{Err: timeout},
			expectedIsTimeout:           true,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          nil,
		}),
		Entry("stdErr non-empty", testCaseAnalyzeSSHOutputProvisioned{
			out:                         sshclient.Output{StdErr: "some error"},
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          ptr.To("failed to get hostname via ssh: StdErr: some error"),
		}),
		Entry("incorrect boot - empty hostname", testCaseAnalyzeSSHOutputProvisioned{
			out:                         sshclient.Output{StdOut: ""},
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          ptr.To("hostname is empty"),
		}),
		Entry("unable to authenticate", testCaseAnalyzeSSHOutputProvisioned{
			out:                         sshclient.Output{Err: sshclient.ErrAuthenticationFailed},
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: false,
			expectedErrMessage:          ptr.To("wrong ssh key"),
		}),
		Entry("connection refused", testCaseAnalyzeSSHOutputProvisioned{
			out:                         sshclient.Output{Err: syscall.ECONNREFUSED},
			expectedIsTimeout:           false,
			expectedIsConnectionRefused: true,
			expectedErrMessage:          nil,
		}),
	)
})

var _ = Describe("actionRegistering", func() {
	type testCaseActionRegistering struct {
		storageStdOut             string
		includeRootDeviceHintWWN  bool
		includeRootDeviceHintRaid bool
		expectedActionResult      actionResult
		expectedErrorMessage      *string
		swRaid                    bool
	}
	ctx := context.Background()
	DescribeTable("actionRegistering",
		func(tc testCaseActionRegistering) {
			var host *infrav1.HetznerBareMetalHost
			if tc.includeRootDeviceHintWWN {
				host = helpers.BareMetalHost(
					"test-host",
					"default",
					helpers.WithRootDeviceHintWWN(),
					helpers.WithIPv4(),
					helpers.WithConsumerRef(),
				)
			} else if tc.includeRootDeviceHintRaid {
				host = helpers.BareMetalHost(
					"test-host",
					"default",
					helpers.WithRootDeviceHintRaid(),
					helpers.WithIPv4(),
					helpers.WithConsumerRef(),
				)
			} else {
				host = helpers.BareMetalHost(
					"test-host",
					"default",
					helpers.WithIPv4(),
					helpers.WithConsumerRef(),
				)
			}
			host.Spec.Status.InstallImage = &infrav1.InstallImage{}
			if tc.swRaid {
				host.Spec.Status.InstallImage.Swraid = 1
			}
			sshMock := registeringSSHMock(tc.storageStdOut)
			service := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

			actResult := service.actionRegistering(ctx)
			Expect(host.Spec.Status.HardwareDetails).ToNot(BeNil())
			if tc.expectedErrorMessage != nil {
				Expect(host.Spec.Status.ErrorMessage).To(Equal(*tc.expectedErrorMessage))
			}
			switch tc.expectedActionResult.(type) {
			case actionComplete:
				Expect(host.Spec.Status.ErrorMessage).To(Equal(""))
			case *actionContinue:
				Expect(host.Spec.Status.ErrorMessage).To(Equal(""))
			}
			Expect(actResult).Should(BeAssignableToTypeOf(tc.expectedActionResult))
		},
		Entry("working example", testCaseActionRegistering{
			storageStdOut: `NAME="loop0" LABEL="" FSTYPE="ext2" TYPE="loop" HCTL="" MODEL="" VENDOR="" SERIAL="" SIZE="3068773888" WWN="" ROTA="0"
		NAME="nvme2n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee8" ROTA="0"
		NAME="nvme1n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`,
			includeRootDeviceHintWWN:  true,
			includeRootDeviceHintRaid: false,
			expectedActionResult:      actionComplete{},
			expectedErrorMessage:      nil,
		}),
		Entry("working example - rootDeviceHints raid", testCaseActionRegistering{
			storageStdOut: `NAME="loop0" LABEL="" FSTYPE="ext2" TYPE="loop" HCTL="" MODEL="" VENDOR="" SERIAL="" SIZE="3068773888" WWN="" ROTA="0"
		NAME="nvme2n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee8" ROTA="0"
		NAME="nvme1n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`,
			includeRootDeviceHintWWN:  false,
			includeRootDeviceHintRaid: true,
			expectedActionResult:      actionComplete{},
			expectedErrorMessage:      nil,
			swRaid:                    true,
		}),
		Entry("wwn does not fit to storage devices", testCaseActionRegistering{
			storageStdOut: `NAME="loop0" LABEL="" FSTYPE="ext2" TYPE="loop" HCTL="" MODEL="" VENDOR="" SERIAL="" SIZE="3068773888" WWN="" ROTA="0"
			NAME="nvme2n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee2" ROTA="0"
			NAME="nvme1n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`,
			includeRootDeviceHintWWN:  true,
			includeRootDeviceHintRaid: false,
			expectedActionResult:      actionFailed{},
			expectedErrorMessage:      ptr.To(`missing storage device for root device hint "eui.002538b411b2cee8". Known WWNs: [eui.002538b411b2cee2 eui.0025388801b4dff2]`),
		}),
		Entry("no root device hints", testCaseActionRegistering{
			storageStdOut: `NAME="loop0" LABEL="" FSTYPE="ext2" TYPE="loop" HCTL="" MODEL="" VENDOR="" SERIAL="" SIZE="3068773888" WWN="" ROTA="0"
			NAME="nvme2n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee2" ROTA="0"
			NAME="nvme1n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`,
			includeRootDeviceHintWWN:  false,
			includeRootDeviceHintRaid: false,
			expectedActionResult:      actionFailed{},
			expectedErrorMessage:      ptr.To(infrav1.ErrorMessageMissingRootDeviceHints),
		}),
	)

	type testCaseActionRegisteringIncompleteBoot struct {
		getHostNameOutput sshclient.Output
		expectedErrorType infrav1.ErrorType
	}

	DescribeTable("actionRegistering - incomplete reboot",
		func(tc testCaseActionRegisteringIncompleteBoot) {
			host := helpers.BareMetalHost(
				"test-host",
				"default",
				helpers.WithRebootTypes([]infrav1.RebootType{infrav1.RebootTypeHardware}),
				helpers.WithRootDeviceHintWWN(),
				helpers.WithIPv4(),
				helpers.WithConsumerRef(),
			)

			sshMock := &sshmock.Client{}
			sshMock.On("GetHostName", mock.Anything).Return(tc.getHostNameOutput)

			robotMock := robotmock.Client{}
			robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: false}, nil)

			service := newTestService(host, &robotMock, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

			actResult := service.actionRegistering(ctx)
			Expect(actResult).Should(BeAssignableToTypeOf(actionContinue{}))
			Expect(host.Spec.Status.ErrorType).To(Equal(tc.expectedErrorType))
		},
		Entry("timeout", testCaseActionRegisteringIncompleteBoot{
			getHostNameOutput: sshclient.Output{Err: timeout},
			expectedErrorType: infrav1.ErrorTypeSSHRebootTriggered,
		}),
		Entry("connectionRefused", testCaseActionRegisteringIncompleteBoot{
			getHostNameOutput: sshclient.Output{Err: syscall.ECONNREFUSED},
			expectedErrorType: infrav1.ErrorType(""),
		}),
	)

	It("sets a fatal error when the reboot into rescue times out", func() {
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithRootDeviceHintWWN(),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
			helpers.WithError(infrav1.ErrorTypeHardwareRebootTriggered, "", 1),
			helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Hour))),
		)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{Err: timeout})

		service := newTestService(host, &robotmock.Client{}, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		actResult := service.actionRegistering(ctx)

		Expect(actResult).To(BeAssignableToTypeOf(actionFailed{}))
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.FatalError))
		Expect(host.Spec.Status.ErrorMessage).To(ContainSubstring("hardware reboot (to rescue mode) timed out"))
	})
})

func registeringSSHMock(storageStdOut string) *sshmock.Client {
	return registeringSSHMockWithHardwareInfo(storageStdOut, sshclient.Output{StdOut: ex44HardwareInfo})
}

// registeringSSHMockWithHardwareInfo is registeringSSHMock with a custom output of hardware-info.sh.
func registeringSSHMockWithHardwareInfo(storageStdOut string, hardwareInfo sshclient.Output) *sshmock.Client {
	sshMock := &sshmock.Client{}
	sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: "rescue"})
	sshMock.On("GetHardwareDetailsRAM", mock.Anything).Return(sshclient.Output{StdOut: "10000"})
	sshMock.On("GetHardwareDetailsStorage", mock.Anything).Return(sshclient.Output{
		StdOut: storageStdOut,
	})
	sshMock.On("GetHardwareDetailsNics", mock.Anything).Return(sshclient.Output{
		StdOut: `name="eth0" model="Realtek Semiconductor Co., Ltd. RTL8111/8168/8411 PCI Express Gigabit Ethernet Controller (rev 15)" mac="a8:a1:59:94:19:42" ipv4="23.88.6.239/26" speedMbps="1000"
name="eth0" model="Realtek Semiconductor Co., Ltd. RTL8111/8168/8411 PCI Express Gigabit Ethernet Controller (rev 15)" mac="a8:a1:59:94:19:42" ip="2a01:4f8:272:3e0f::2/64" speedMbps="1000"`,
	})
	sshMock.On("GetHardwareDetailsCPUArch", mock.Anything).Return(sshclient.Output{StdOut: "myarch"})
	sshMock.On("GetHardwareDetailsCPUModel", mock.Anything).Return(sshclient.Output{StdOut: "mymodel"})
	sshMock.On("GetHardwareDetailsCPUClockGigahertz", mock.Anything).Return(sshclient.Output{StdOut: "42654"})
	sshMock.On("GetHardwareDetailsCPUFlags", mock.Anything).Return(sshclient.Output{StdOut: "flag1 flag2 flag3"})
	sshMock.On("GetHardwareDetailsCPUThreads", mock.Anything).Return(sshclient.Output{StdOut: "123"})
	sshMock.On("GetHardwareDetailsCPUCores", mock.Anything).Return(sshclient.Output{StdOut: "12"})
	sshMock.On("GetHardwareDetailsDebug", mock.Anything).Return(sshclient.Output{StdOut: "Dummy output"})
	sshMock.On("GetHardwareInfo", mock.Anything).Return(hardwareInfo)
	return sshMock
}

var _ = Describe("actionRegistering check RAID", func() {
	ctx := context.Background()
	It("check RAID", func() {
		sshMock := registeringSSHMock(`NAME="nvme2n1" TYPE="disk" MODEL="mymode." VENDOR="" SIZE="3068773888" WWN="wwn1" ROTA="0"
		NAME="nvme2n2" TYPE="disk" MODEL="mymodel" VENDOR="" SIZE="3068773888" WWN="wwn2" ROTA="0"`)
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithRootDeviceHintWWN(),
			helpers.WithConsumerRef(),
		)
		host.Spec.RootDeviceHints.WWN = "wwn1"
		host.Spec.Status.InstallImage = &infrav1.InstallImage{
			Swraid: 1,
		}
		service := newTestService(host, nil, bmmock.NewSSHFactory(
			sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		actResult := service.actionRegistering(ctx)

		_, err := actResult.Result()
		Expect(err).Should(BeNil())
		Expect(host.Spec.Status.ErrorMessage).Should(Equal("Invalid HetznerBareMetalHost: spec.status.installImage.swraid is active. Use at least two WWNs in spec.rootDevideHints.raid.wwn."))

		host.Spec.Status.InstallImage.Swraid = 0
		host.Spec.RootDeviceHints.WWN = ""
		host.Spec.RootDeviceHints.Raid.WWN = []string{"wwn1", "wwn2"}
		actResult = service.actionRegistering(ctx)

		_, err = actResult.Result()
		Expect(err).Should(BeNil())
		Expect(host.Spec.Status.ErrorMessage).Should(Equal("Invalid HetznerBareMetalHost: spec.status.installImage.swraid is not active. Use spec.rootDevideHints.wwn and leave raid.wwn empty."))
	})
})

var _ = Describe("actionRegistering emits event on hardwareDetails change", func() {
	const storageStdOut = `NAME="nvme2n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee8" ROTA="0"
NAME="nvme1n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`

	ctx := context.Background()

	It("emits HardwareDetails Changed event when existing details differ", func() {
		// drain events from previous tests
		for len(testEventRecorder.Events) > 0 {
			<-testEventRecorder.Events
		}

		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithRootDeviceHintWWN(),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		)
		host.Spec.Status.InstallImage = &infrav1.InstallImage{}
		host.Spec.Status.HardwareDetails = &infrav1.HardwareDetails{
			CPU: infrav1.CPU{Model: "old-model"},
		}

		sshMock := registeringSSHMock(storageStdOut)
		service := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		service.actionRegistering(ctx)

		var events []string
		for len(testEventRecorder.Events) > 0 {
			events = append(events, <-testEventRecorder.Events)
		}
		Expect(events).To(ContainElement(ContainSubstring("HardwareDetails Changed")))
	})

	It("invalidates RootDeviceHints in cases where a hardware change leads to different wwns", func() {
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithRootDeviceHintWWN(),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		)
		host.Spec.Status.InstallImage = &infrav1.InstallImage{}
		// The previously read hardware had a disk matching the configured root device hint WWN.
		host.Spec.Status.HardwareDetails = &infrav1.HardwareDetails{
			Storage: []infrav1.Storage{
				{WWN: helpers.DefaultWWN},
			},
		}

		// The disk with the WWN referenced by RootDeviceHints is gone, e.g. because it was replaced.
		const newStorageStdOut = `NAME="nvme2n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVL22T0HBLB-00B00" VENDOR="" SERIAL="S677NF0R402742" SIZE="2048408248320" WWN="eui.002538b411b2cee2" ROTA="0"
NAME="nvme1n1" LABEL="" FSTYPE="" TYPE="disk" HCTL="" MODEL="SAMSUNG MZVLB512HAJQ-00000" VENDOR="" SERIAL="S3W8NX0N811178" SIZE="512110190592" WWN="eui.0025388801b4dff2" ROTA="0"`

		sshMock := registeringSSHMock(newStorageStdOut)
		service := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		actResult := service.actionRegistering(ctx)

		Expect(actResult).To(BeAssignableToTypeOf(actionFailed{}))
		Expect(host.Spec.Status.ErrorMessage).To(ContainSubstring("missing storage device for root device hint"))

		// Even though the action failed, the freshly read hardware details must be persisted,
		// so that the controller can still update the object (e.g. surface the new storage layout).
		Expect(host.Spec.Status.HardwareDetails).ToNot(BeNil())
		Expect(host.Spec.Status.HardwareDetails.Storage).To(ConsistOf(
			infrav1.Storage{Model: "SAMSUNG MZVL22T0HBLB-00B00", SerialNumber: "S677NF0R402742", SizeBytes: 2048408248320, SizeGB: 2048, WWN: "eui.002538b411b2cee2"},
			infrav1.Storage{Model: "SAMSUNG MZVLB512HAJQ-00000", SerialNumber: "S3W8NX0N811178", SizeBytes: 512110190592, SizeGB: 512, WWN: "eui.0025388801b4dff2"},
		))
	})
})

var _ = Describe("getImageDetails", func() {
	type testCaseGetImageDetails struct {
		image                 infrav1.Image
		expectedImagePath     string
		expectedNeedsDownload bool
		expectedErrorMessage  string
	}

	DescribeTable("getImageDetails",
		func(tc testCaseGetImageDetails) {
			imagePath, needsDownload, errorMessage := tc.image.GetDetails()
			Expect(imagePath).To(Equal(tc.expectedImagePath))
			Expect(needsDownload).To(Equal(tc.expectedNeedsDownload))
			Expect(errorMessage).To(Equal(tc.expectedErrorMessage))
		},
		Entry("name and url specified, tar.gz suffix", testCaseGetImageDetails{
			image: infrav1.Image{
				Name: "imageName",
				URL:  "https://mytargz.tar.gz",
				Path: "",
			},
			expectedImagePath:     "/root/imageName.tar.gz",
			expectedNeedsDownload: true,
			expectedErrorMessage:  "",
		}),
		Entry("name and url specified, tgz suffix", testCaseGetImageDetails{
			image: infrav1.Image{
				Name: "imageName",
				URL:  "https://mytargz.tgz",
				Path: "",
			},
			expectedImagePath:     "/root/imageName.tgz",
			expectedNeedsDownload: true,
			expectedErrorMessage:  "",
		}),
		Entry("name and url specified, wrong suffix", testCaseGetImageDetails{
			image: infrav1.Image{
				Name: "imageName",
				URL:  "https://mytargz.tgx",
				Path: "",
			},
			expectedImagePath:     "",
			expectedNeedsDownload: false,
			expectedErrorMessage:  "wrong image url suffix",
		}),
		Entry("path specified", testCaseGetImageDetails{
			image: infrav1.Image{
				Name: "",
				URL:  "",
				Path: "imagePath",
			},
			expectedImagePath:     "imagePath",
			expectedNeedsDownload: false,
			expectedErrorMessage:  "",
		}),
		Entry("neither specified", testCaseGetImageDetails{
			image: infrav1.Image{
				Name: "imageName",
				URL:  "",
				Path: "",
			},
			expectedImagePath:     "",
			expectedNeedsDownload: false,
			expectedErrorMessage:  "invalid image - need to specify either name and url or path",
		}),
	)
})

var _ = Describe("actionEnsureProvisioned", func() {
	type testCaseActionEnsureProvisioned struct {
		outSSHClientGetHostName                sshclient.Output
		outSSHClientCloudInitStatus            sshclient.Output
		outSSHClientCheckSigterm               sshclient.Output
		outOldSSHClientCloudInitStatus         sshclient.Output
		outOldSSHClientCheckSigterm            sshclient.Output
		expectedActionResult                   actionResult
		expectedErrorType                      infrav1.ErrorType
		expectsSSHClientCallCloudInitStatus    bool
		expectsSSHClientCallCheckSigterm       bool
		expectsSSHClientCallReboot             bool
		expectsOldSSHClientCallCloudInitStatus bool
		expectsOldSSHClientCallCheckSigterm    bool
		expectsOldSSHClientCallReboot          bool
	}

	DescribeTable("actionEnsureProvisioned",
		func(in testCaseActionEnsureProvisioned) {
			ctx := context.Background()
			portAfterInstallImage := 24

			host := helpers.BareMetalHost(
				"test-host",
				"default",
				helpers.WithSSHSpecInclPorts(portAfterInstallImage),
				helpers.WithIPv4(),
				helpers.WithConsumerRef(),
			)
			sshMock := &sshmock.Client{}
			sshMock.On("GetHostName", mock.Anything).Return(in.outSSHClientGetHostName)
			sshMock.On("CloudInitStatus", mock.Anything).Return(in.outSSHClientCloudInitStatus)
			sshMock.On("CheckCloudInitLogsForSigTerm", mock.Anything).Return(in.outSSHClientCheckSigterm)
			sshMock.On("CleanCloudInitLogs", mock.Anything).Return(sshclient.Output{})
			sshMock.On("CleanCloudInitInstances", mock.Anything).Return(sshclient.Output{})
			sshMock.On("Reboot", mock.Anything).Return(sshclient.Output{})
			sshMock.On("GetCloudInitOutput", mock.Anything).Return(sshclient.Output{StdOut: "dummy content of /var/log/cloud-init-output.log"})

			oldSSHMock := &sshmock.Client{}
			oldSSHMock.On("CloudInitStatus", mock.Anything).Return(in.outOldSSHClientCloudInitStatus)
			oldSSHMock.On("CheckCloudInitLogsForSigTerm", mock.Anything).Return(in.outOldSSHClientCheckSigterm)
			oldSSHMock.On("CleanCloudInitLogs", mock.Anything).Return(sshclient.Output{})
			oldSSHMock.On("CleanCloudInitInstances", mock.Anything).Return(sshclient.Output{})
			oldSSHMock.On("Reboot", mock.Anything).Return(sshclient.Output{})

			robotMock := robotmock.Client{}
			robotMock.On("SetBMServerName", mock.Anything, infrav1.BareMetalHostNamePrefix+host.Spec.ConsumerRef.Name).Return(nil, nil)

			service := newTestService(host, &robotMock, bmmock.NewSSHFactory(sshMock, oldSSHMock, sshMock), helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), nil)

			actResult := service.actionEnsureProvisioned(ctx)
			Expect(actResult).Should(BeAssignableToTypeOf(in.expectedActionResult))
			Expect(host.Spec.Status.ErrorType).To(Equal(in.expectedErrorType))
			if in.expectsSSHClientCallCloudInitStatus {
				Expect(sshMock.AssertCalled(GinkgoT(), "CloudInitStatus", mock.Anything)).To(BeTrue())
			} else {
				Expect(sshMock.AssertNotCalled(GinkgoT(), "CloudInitStatus", mock.Anything)).To(BeTrue())
			}
			if in.expectsSSHClientCallCheckSigterm {
				Expect(sshMock.AssertCalled(GinkgoT(), "CheckCloudInitLogsForSigTerm", mock.Anything)).To(BeTrue())
			} else {
				Expect(sshMock.AssertNotCalled(GinkgoT(), "CheckCloudInitLogsForSigTerm", mock.Anything)).To(BeTrue())
			}
			if in.expectsSSHClientCallReboot {
				Expect(sshMock.AssertCalled(GinkgoT(), "Reboot", mock.Anything)).To(BeTrue())
			} else {
				Expect(sshMock.AssertNotCalled(GinkgoT(), "Reboot", mock.Anything)).To(BeTrue())
			}
			if in.expectsOldSSHClientCallCloudInitStatus {
				Expect(oldSSHMock.AssertCalled(GinkgoT(), "CloudInitStatus", mock.Anything)).To(BeTrue())
			} else {
				Expect(oldSSHMock.AssertNotCalled(GinkgoT(), "CloudInitStatus", mock.Anything)).To(BeTrue())
			}
			if in.expectsOldSSHClientCallCheckSigterm {
				Expect(oldSSHMock.AssertCalled(GinkgoT(), "CheckCloudInitLogsForSigTerm", mock.Anything)).To(BeTrue())
			} else {
				Expect(oldSSHMock.AssertNotCalled(GinkgoT(), "CheckCloudInitLogsForSigTerm", mock.Anything)).To(BeTrue())
			}
			if in.expectsOldSSHClientCallReboot {
				Expect(oldSSHMock.AssertCalled(GinkgoT(), "Reboot", mock.Anything)).To(BeTrue())
			} else {
				Expect(oldSSHMock.AssertNotCalled(GinkgoT(), "Reboot", mock.Anything)).To(BeTrue())
			}
		},
		Entry("correct hostname, cloud init running",
			testCaseActionEnsureProvisioned{
				outSSHClientGetHostName:                sshclient.Output{StdOut: infrav1.BareMetalHostNamePrefix + "bm-machine"},
				outSSHClientCloudInitStatus:            sshclient.Output{StdOut: "status: running"},
				outSSHClientCheckSigterm:               sshclient.Output{},
				outOldSSHClientCloudInitStatus:         sshclient.Output{},
				outOldSSHClientCheckSigterm:            sshclient.Output{},
				expectedActionResult:                   actionContinue{},
				expectedErrorType:                      infrav1.ErrorType(""),
				expectsSSHClientCallCloudInitStatus:    true,
				expectsSSHClientCallCheckSigterm:       false,
				expectsSSHClientCallReboot:             false,
				expectsOldSSHClientCallCloudInitStatus: false,
				expectsOldSSHClientCallCheckSigterm:    false,
				expectsOldSSHClientCallReboot:          false,
			},
		),
		Entry("correct hostname, cloud init done, no SIGTERM",
			testCaseActionEnsureProvisioned{
				outSSHClientGetHostName:                sshclient.Output{StdOut: infrav1.BareMetalHostNamePrefix + "bm-machine"},
				outSSHClientCloudInitStatus:            sshclient.Output{StdOut: "status: done"},
				outSSHClientCheckSigterm:               sshclient.Output{StdOut: ""},
				outOldSSHClientCloudInitStatus:         sshclient.Output{},
				outOldSSHClientCheckSigterm:            sshclient.Output{},
				expectedActionResult:                   actionComplete{},
				expectedErrorType:                      infrav1.ErrorType(""),
				expectsSSHClientCallCloudInitStatus:    true,
				expectsSSHClientCallCheckSigterm:       true,
				expectsSSHClientCallReboot:             false,
				expectsOldSSHClientCallCloudInitStatus: false,
				expectsOldSSHClientCallCheckSigterm:    false,
				expectsOldSSHClientCallReboot:          false,
			},
		),
		Entry("correct hostname, cloud init done, SIGTERM",
			testCaseActionEnsureProvisioned{
				outSSHClientGetHostName:                sshclient.Output{StdOut: infrav1.BareMetalHostNamePrefix + "bm-machine"},
				outSSHClientCloudInitStatus:            sshclient.Output{StdOut: "status: done"},
				outSSHClientCheckSigterm:               sshclient.Output{StdOut: "found SIGTERM in cloud init output logs"},
				outOldSSHClientCloudInitStatus:         sshclient.Output{},
				outOldSSHClientCheckSigterm:            sshclient.Output{},
				expectedActionResult:                   actionContinue{},
				expectedErrorType:                      infrav1.ErrorType(""),
				expectsSSHClientCallCloudInitStatus:    true,
				expectsSSHClientCallCheckSigterm:       true,
				expectsSSHClientCallReboot:             true,
				expectsOldSSHClientCallCloudInitStatus: false,
				expectsOldSSHClientCallCheckSigterm:    false,
				expectsOldSSHClientCallReboot:          false,
			},
		),
		Entry("correct hostname, cloud init error",
			testCaseActionEnsureProvisioned{
				outSSHClientGetHostName:                sshclient.Output{StdOut: infrav1.BareMetalHostNamePrefix + "bm-machine"},
				outSSHClientCloudInitStatus:            sshclient.Output{StdOut: "status: error"},
				outSSHClientCheckSigterm:               sshclient.Output{},
				outOldSSHClientCloudInitStatus:         sshclient.Output{},
				outOldSSHClientCheckSigterm:            sshclient.Output{},
				expectedActionResult:                   actionFailed{},
				expectedErrorType:                      infrav1.FatalError,
				expectsSSHClientCallCloudInitStatus:    true,
				expectsSSHClientCallCheckSigterm:       false,
				expectsSSHClientCallReboot:             false,
				expectsOldSSHClientCallCloudInitStatus: false,
				expectsOldSSHClientCallCheckSigterm:    false,
				expectsOldSSHClientCallReboot:          false,
			},
		),
		Entry("correct hostname, cloud init disabled",
			testCaseActionEnsureProvisioned{
				outSSHClientGetHostName:                sshclient.Output{StdOut: infrav1.BareMetalHostNamePrefix + "bm-machine"},
				outSSHClientCloudInitStatus:            sshclient.Output{StdOut: "status: disabled"},
				outSSHClientCheckSigterm:               sshclient.Output{},
				outOldSSHClientCloudInitStatus:         sshclient.Output{},
				outOldSSHClientCheckSigterm:            sshclient.Output{},
				expectedActionResult:                   actionContinue{},
				expectedErrorType:                      infrav1.ErrorTypeSSHRebootTriggered,
				expectsSSHClientCallCloudInitStatus:    true,
				expectsSSHClientCallCheckSigterm:       false,
				expectsSSHClientCallReboot:             true,
				expectsOldSSHClientCallCloudInitStatus: false,
				expectsOldSSHClientCallCheckSigterm:    false,
				expectsOldSSHClientCallReboot:          false,
			},
		),
		Entry("connectionFailed, same ports",
			testCaseActionEnsureProvisioned{
				outSSHClientGetHostName:                sshclient.Output{Err: syscall.ECONNREFUSED},
				outSSHClientCloudInitStatus:            sshclient.Output{},
				outSSHClientCheckSigterm:               sshclient.Output{},
				outOldSSHClientCloudInitStatus:         sshclient.Output{},
				outOldSSHClientCheckSigterm:            sshclient.Output{},
				expectedActionResult:                   actionContinue{},
				expectedErrorType:                      infrav1.ErrorType(""),
				expectsSSHClientCallCloudInitStatus:    false,
				expectsSSHClientCallCheckSigterm:       false,
				expectsSSHClientCallReboot:             false,
				expectsOldSSHClientCallCloudInitStatus: false,
				expectsOldSSHClientCallCheckSigterm:    false,
				expectsOldSSHClientCallReboot:          false,
			},
		),
	)

	It("records the CloudInitOutput event when the cloud-init status check returned an error", func() {
		ctx := context.Background()

		// drain events from previous tests
		for len(testEventRecorder.Events) > 0 {
			<-testEventRecorder.Events
		}

		portAfterInstallImage := 24
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(portAfterInstallImage),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{StdOut: infrav1.BareMetalHostNamePrefix + "bm-machine"})
		// an unknown cloud-init status makes checkCloudInitStatus return an error
		sshMock.On("CloudInitStatus", mock.Anything).Return(sshclient.Output{StdOut: "status: broken"})
		sshMock.On("GetCloudInitOutput", mock.Anything).Return(sshclient.Output{StdOut: "dummy content of /var/log/cloud-init-output.log"})

		robotMock := robotmock.Client{}
		robotMock.On("SetBMServerName", mock.Anything, infrav1.BareMetalHostNamePrefix+host.Spec.ConsumerRef.Name).Return(nil, nil)

		service := newTestService(host, &robotMock, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), nil)

		// the error is still returned, and the cloud-init output is recorded in an event
		Expect(service.actionEnsureProvisioned(ctx)).To(BeAssignableToTypeOf(actionError{}))

		var events []string
		for len(testEventRecorder.Events) > 0 {
			events = append(events, <-testEventRecorder.Events)
		}
		Expect(events).To(ContainElement(ContainSubstring("dummy content of /var/log/cloud-init-output.log")))
		Expect(events).NotTo(ContainElement(ContainSubstring("GetCloudInitOutputFailed")))
	})

	It("sets a fatal error when the reboot into the OS times out", func() {
		ctx := context.Background()
		portAfterInstallImage := 24

		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(portAfterInstallImage),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
			helpers.WithError(infrav1.ErrorTypeHardwareRebootTriggered, "", 1),
			helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Hour))),
		)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{Err: timeout})

		service := newTestService(host, &robotmock.Client{}, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), nil)

		actResult := service.actionEnsureProvisioned(ctx)

		Expect(actResult).To(BeAssignableToTypeOf(actionFailed{}))
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.FatalError))
		Expect(host.Spec.Status.ErrorMessage).To(ContainSubstring("hardware reboot (to node) timed out"))
	})

	It("reports the host as still provisioning while the connection refused timeout has not passed", func() {
		ctx := context.Background()
		portAfterInstallImage := 24

		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(portAfterInstallImage),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
			helpers.WithError(infrav1.ErrorTypeSoftwareRebootTriggered, "", 1),
			helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Minute))),
		)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{Err: syscall.ECONNREFUSED})

		service := newTestService(host, &robotmock.Client{}, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), nil)

		Expect(service.actionEnsureProvisioned(ctx)).To(BeAssignableToTypeOf(actionContinue{}))
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeSoftwareRebootTriggered))

		condition := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
		Expect(condition).ToNot(BeNil())
		Expect(condition.Reason).To(Equal(infrav1.StillProvisioningReason))
	})

	It("keeps failing with the same fatal error when the provisioned server keeps refusing the ssh connection", func() {
		ctx := context.Background()
		portAfterInstallImage := 24

		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(portAfterInstallImage),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
			helpers.WithError(infrav1.ErrorTypeSoftwareRebootTriggered, "", 1),
			helpers.WithRebootTriggeredAt(metav1.NewTime(time.Now().Add(-time.Hour))),
		)

		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{Err: syscall.ECONNREFUSED})

		service := newTestService(host, &robotmock.Client{}, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), nil)

		for run := 1; run <= 3; run++ {
			Expect(service.actionEnsureProvisioned(ctx)).To(BeAssignableToTypeOf(actionFailed{}), "run %d", run)
			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.FatalError), "run %d", run)
			Expect(host.Spec.Status.ErrorCount).To(Equal(run), "run %d", run)

			condition := v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition)
			Expect(condition).ToNot(BeNil(), "run %d", run)
			Expect(condition.Reason).To(Equal(infrav1.SSHConnectionRefusedReason), "run %d", run)
			Expect(condition.Message).To(ContainSubstring("wrong ssh port"), "run %d", run)
		}
	})
})

var _ = Describe("actionProvisioned NoSSHAfterInstallImage=false", func() {
	type testCaseActionProvisioned struct {
		shouldHaveRebootAnnotation bool
		rebootFinished             bool
		rebooted                   bool
		// storedBootID sets RebootAnnotationNodeBootID in host status.
		// Empty (default) means Phase 1 has not run yet — Phase 1 will execute.
		// Non-empty means Phase 1 already ran — Phase 2 will execute.
		// Set to a value different from fakeBootID to simulate a completed BootID change.
		storedBootID                    string
		expectedActionResult            actionResult
		expectRebootAnnotation          bool
		expectRebootInStatus            bool
		expectRebootTriggeredAtInStatus bool
		expectedNodeBootID              string
	}

	DescribeTable("actionProvisioned",
		func(tc testCaseActionProvisioned) {
			ctx := context.Background()
			host := helpers.BareMetalHost(
				"test-host",
				"default",
				helpers.WithSSHSpecInclPorts(23),
				helpers.WithIPv4(),
				helpers.WithConsumerRef(),
			)
			if tc.shouldHaveRebootAnnotation {
				host.SetAnnotations(map[string]string{infrav1.RebootAnnotation: "reboot"})
				if tc.storedBootID != "" {
					host.Spec.Status.NodeBootID = tc.storedBootID
				}
			}

			if tc.rebooted {
				host.Spec.Status.Rebooted = tc.rebooted
				host.Spec.Status.RebootTriggeredAt = ptr.To(metav1.Now())
			}

			sshMock := &sshmock.Client{}
			var hostNameOutput sshclient.Output
			if tc.rebootFinished {
				hostNameOutput = sshclient.Output{StdOut: infrav1.BareMetalHostNamePrefix + host.Spec.ConsumerRef.Name}
			} else {
				hostNameOutput = sshclient.Output{Err: timeout}
			}
			sshMock.On("GetHostName", mock.Anything).Return(hostNameOutput)
			sshMock.On("Reboot", mock.Anything).Return(sshclient.Output{})

			service := newTestService(host, nil, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

			actResult := service.actionProvisioned(ctx)
			Expect(actResult).Should(BeAssignableToTypeOf(tc.expectedActionResult))
			Expect(host.HasRebootAnnotation()).To(Equal(tc.expectRebootAnnotation))
			Expect(host.Spec.Status.Rebooted).To(Equal(tc.expectRebootInStatus))
			Expect(host.Spec.Status.RebootTriggeredAt != nil).To(Equal(tc.expectRebootTriggeredAtInStatus))
			Expect(host.Spec.Status.NodeBootID).To(Equal(tc.expectedNodeBootID))

			// Phase 1 (storedBootID == ""): SSH Reboot should be called.
			// Phase 2 (storedBootID != ""): SSH Reboot should not be called again.
			if tc.shouldHaveRebootAnnotation && !tc.rebooted {
				Expect(sshMock.AssertCalled(GinkgoT(), "Reboot", mock.Anything)).To(BeTrue())
			} else {
				Expect(sshMock.AssertNotCalled(GinkgoT(), "Reboot", mock.Anything)).To(BeTrue())
			}
		},
		Entry("reboot desired, but not performed yet", testCaseActionProvisioned{
			shouldHaveRebootAnnotation:      true,
			rebooted:                        false,
			storedBootID:                    fakeBootID,
			rebootFinished:                  false,
			expectedActionResult:            actionContinue{},
			expectRebootAnnotation:          true,
			expectRebootInStatus:            true,
			expectRebootTriggeredAtInStatus: true,
			expectedNodeBootID:              fakeBootID,
		}),
		Entry("reboot desired, and already performed, not finished", testCaseActionProvisioned{
			shouldHaveRebootAnnotation:      true,
			rebooted:                        true,
			storedBootID:                    fakeBootID, // Phase 2: same as node BootID, still waiting
			rebootFinished:                  false,
			expectedActionResult:            actionContinue{},
			expectRebootAnnotation:          true,
			expectRebootInStatus:            true,
			expectRebootTriggeredAtInStatus: true,
			expectedNodeBootID:              fakeBootID,
		}),
		// BootID changed in the workload cluster: the sole signal that the reboot completed.
		Entry("reboot desired, performed, BootID changed in workload cluster", testCaseActionProvisioned{
			shouldHaveRebootAnnotation:      true,
			rebooted:                        true,
			storedBootID:                    "old-boot-id", // Phase 2: differs from fakeBootID the node reports
			expectedActionResult:            actionFinished{},
			expectRebootAnnotation:          false,
			expectRebootInStatus:            false,
			expectRebootTriggeredAtInStatus: false,
			expectedNodeBootID:              "old-boot-id",
		}),
		Entry("no reboot desired", testCaseActionProvisioned{
			shouldHaveRebootAnnotation:      false,
			rebooted:                        false,
			storedBootID:                    fakeBootID,
			expectedActionResult:            actionFinished{},
			expectRebootAnnotation:          false,
			expectRebootInStatus:            false,
			expectRebootTriggeredAtInStatus: false,
			expectedNodeBootID:              fakeBootID,
		}),
	)
})

var _ = Describe("actionProvisioned NoSSHAfterInstallImage=true", func() {
	It("test reboot annotation for NoSSHAfterInstallImage=true, Reboot should be triggered", func() {
		ctx := context.Background()
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(23),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		)

		host.SetAnnotations(map[string]string{infrav1.RebootAnnotation: "reboot"})
		// RebootAnnotationNodeBootID left empty: Phase 1 runs and sends the hardware reboot.
		host.Spec.Status.SSHSpec.NoSSHAfterInstallImage = true

		robotMock := robotmock.Client{}
		robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil).Once()

		service := newTestService(host, &robotMock, nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		Expect(service.scope.RobotClient).ToNot(BeNil())

		actResult := service.actionProvisioned(ctx)
		Expect(actResult).Should(BeAssignableToTypeOf(actionContinue{}))
		Expect(robotMock.AssertNumberOfCalls(GinkgoT(), "RebootBMServer", 1)).To(BeTrue())
		c := v1beta1conditions.Get(host, infrav1.RebootSucceededCondition)
		Expect(c.Message).To(ContainSubstring("Rebooting because annotation was set"))
	})

	It("test reboot annotation for NoSSHAfterInstallImage=true, reach: Waiting for BootID of Node", func() {
		ctx := context.Background()
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(23),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		)

		host.SetAnnotations(map[string]string{infrav1.RebootAnnotation: "reboot"})
		host.Spec.Status.NodeBootID = fakeBootID
		host.Spec.Status.SSHSpec.NoSSHAfterInstallImage = true

		service := newTestService(host, nil, nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		host.Spec.Status.Rebooted = true

		actResult := service.actionProvisioned(ctx)
		Expect(actResult).Should(BeAssignableToTypeOf(actionContinue{}))
		c := v1beta1conditions.Get(host, infrav1.RebootSucceededCondition)
		Expect(c.Message).To(ContainSubstring("Waiting for the node to be rebooted"))
	})

	It("test reboot annotation for NoSSHAfterInstallImage=true, finished with healthy Condition", func() {
		// Change BootID
		ctx := context.Background()
		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(23),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		)

		host.SetAnnotations(map[string]string{infrav1.RebootAnnotation: "reboot"})
		host.Spec.Status.NodeBootID = fakeBootID
		host.Spec.Status.SSHSpec.NoSSHAfterInstallImage = true

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: host.Name,
			},
		}

		service := newTestService(host, nil, nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
		host.Spec.Status.Rebooted = true

		err := service.scope.Client.Get(ctx, client.ObjectKeyFromObject(node), node)
		Expect(err).ToNot(HaveOccurred())

		node.Status.NodeInfo.BootID = "98765"
		err = service.scope.Client.Status().Update(ctx, node)
		Expect(err).ToNot(HaveOccurred())

		// Call actionProvisioned
		actResult := service.actionProvisioned(ctx)
		Expect(actResult).Should(BeAssignableToTypeOf(actionFinished{}))

		// Condition should be fine
		c := v1beta1conditions.Get(host, infrav1.RebootSucceededCondition)
		Expect(c.Message).To(Equal(""))
		Expect(c.Status).To(Equal(corev1.ConditionTrue))
		Expect(host.GetAnnotations()).To(BeEmpty())
	})
})

var _ = Describe("actionProvisioned when the Node is missing in the workload cluster", func() {
	It("stops reconciling instead of erroring forever", func() {
		ctx := context.Background()

		// drain events from previous tests
		for len(testEventRecorder.Events) > 0 {
			<-testEventRecorder.Events
		}

		host := helpers.BareMetalHost(
			"test-host",
			"default",
			helpers.WithSSHSpecInclPorts(23),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		)

		service := newTestService(host, nil, nil,
			helpers.GetDefaultSSHSecret(osSSHKeyName, "default"),
			helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		// newTestService seeds a Node named after the host. Remove it so the
		// workload-cluster Get returns NotFound.
		Expect(service.scope.Client.Delete(ctx, &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: host.Name},
		})).To(Succeed())

		actResult := service.actionProvisioned(ctx)

		// actionStop returns no error and schedules no requeue.
		Expect(actResult).Should(BeAssignableToTypeOf(actionStop{}))
		res, err := actResult.Result()
		Expect(err).ToNot(HaveOccurred())
		Expect(res.RequeueAfter).To(BeZero())

		c := v1beta1conditions.Get(host, infrav1.NodeBootIDRetrievedCondition)
		Expect(c).ToNot(BeNil())
		Expect(c.Status).To(Equal(corev1.ConditionFalse))
		Expect(c.Reason).To(Equal(infrav1.NodeNotFoundReason))
		Expect(c.Message).To(ContainSubstring(host.Name))

		c2 := v1beta2conditions.Get(host, infrav1.HetznerBareMetalHostNodeBootIDRetrievedV1Beta2Condition)
		Expect(c2).ToNot(BeNil())
		Expect(c2.Status).To(Equal(metav1.ConditionFalse))
		Expect(c2.Reason).To(Equal(infrav1.HetznerBareMetalHostNodeNotFoundV1Beta2Reason))

		var events []string
		for len(testEventRecorder.Events) > 0 {
			events = append(events, <-testEventRecorder.Events)
		}
		Expect(events).To(ContainElement(ContainSubstring(infrav1.HetznerBareMetalHostNodeNotFoundV1Beta2Reason)))
	})
})

// These tests check the power cycle that the controller sends when Robot offers power_long and power
// for the server:
//   - the controller starts the power cycle with power_long,
//   - it sends power once Robot reports the server as "shut off",
//   - it sends hw when it could not send power in time, or the server does not come back in time.
var _ = Describe("power cycle", func() {
	// The reset types of a server that offers a power cycle, but no software reset.
	powerCycleRebootTypes := []infrav1.RebootType{
		infrav1.RebootTypePower,
		infrav1.RebootTypePowerLong,
		infrav1.RebootTypeHardware,
		infrav1.RebootTypeManual,
	}

	newPowerCycleHost := func(rebootTypes []infrav1.RebootType, errorType infrav1.ErrorType, rebootTriggeredAt time.Time) *infrav1.HetznerBareMetalHost {
		opts := []helpers.HostOpts{
			helpers.WithRebootTypes(rebootTypes),
			helpers.WithSSHSpec(),
			helpers.WithSSHStatus(),
			helpers.WithRootDeviceHintWWN(),
			helpers.WithIPv4(),
			helpers.WithConsumerRef(),
		}
		if errorType != "" {
			opts = append(opts,
				helpers.WithError(errorType, "", 1),
				helpers.WithRebootTriggeredAt(metav1.NewTime(rebootTriggeredAt)),
			)
		}
		return helpers.BareMetalHost("test-host", "default", opts...)
	}

	newRobotMock := func(operatingStatus string) *robotmock.Client {
		robotMock := &robotmock.Client{}
		robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
		robotMock.On("GetReboot", mock.Anything).Return(&models.Reset{OperatingStatus: operatingStatus}, nil)
		robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)
		return robotMock
	}

	It("sends power_long to reboot into the rescue system before provisioning", func() {
		host := helpers.BareMetalHost("test-host", "default", helpers.WithSSHSpecInclPorts(22))

		robotMock := &robotmock.Client{}
		robotMock.On("GetBMServer", mock.Anything).Return(&models.Server{ServerNumber: 1, ServerIP: "1.2.3.4"}, nil)
		robotMock.On("ListSSHKeys").Return([]models.Key{}, nil)
		robotMock.On("SetSSHKey", mock.Anything, mock.Anything).Return(&models.Key{Name: rescueSSHKeyName, Fingerprint: sshFingerprint}, nil)
		robotMock.On("GetReboot", mock.Anything).Return(&models.Reset{Type: []string{"power", "power_long", "hw", "man"}}, nil)
		robotMock.On("DeleteBootRescue", mock.Anything).Return(&models.Rescue{Active: false}, nil)
		robotMock.On("SetBootRescue", mock.Anything, sshFingerprint).Return(&models.Rescue{Active: true}, nil)
		robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(&models.ResetPost{}, nil)

		// ssh does not answer, so the controller reboots via the Robot API
		sshMock := &sshmock.Client{}
		sshMock.On("GetHostName", mock.Anything).Return(sshclient.Output{})

		service := newTestService(host, robotMock, bmmock.NewSSHFactory(sshMock, sshMock, sshMock),
			helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		Expect(service.actionPreparing(context.Background())).To(BeAssignableToTypeOf(actionComplete{}))

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerLongRebootTriggered))
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePowerLong)
		robotMock.AssertNumberOfCalls(GinkgoT(), "RebootBMServer", 1)
	})

	DescribeTable("sends power_long when the ongoing reboot timed out",
		func(rebootTypes []infrav1.RebootType, errorType infrav1.ErrorType) {
			host := newPowerCycleHost(rebootTypes, errorType, time.Now().Add(-time.Hour))
			robotMock := newRobotMock("running")
			service := newTestService(host, robotMock, nil, nil, nil)

			_, err := service.handleIncompleteBoot(context.Background(), true, true, false)
			Expect(err).To(Succeed())

			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerLongRebootTriggered))
			robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePowerLong)
			robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypeHardware)
		},
		Entry("ssh reboot timed out, Robot offers no software reboot", powerCycleRebootTypes, infrav1.ErrorTypeSSHRebootTriggered),
		Entry("software reboot timed out", append([]infrav1.RebootType{infrav1.RebootTypeSoftware}, powerCycleRebootTypes...), infrav1.ErrorTypeSoftwareRebootTriggered),
	)

	It("sends a hardware reset when Robot offers power but not power_long", func() {
		host := newPowerCycleHost([]infrav1.RebootType{infrav1.RebootTypePower, infrav1.RebootTypeHardware}, infrav1.ErrorTypeSSHRebootTriggered, time.Now().Add(-time.Hour))
		robotMock := newRobotMock("running")
		service := newTestService(host, robotMock, nil, nil, nil)

		_, err := service.handleIncompleteBoot(context.Background(), true, true, false)
		Expect(err).To(Succeed())

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeHardwareRebootTriggered))
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypeHardware)
	})

	It("waits powerOffWaitTime after power_long before it asks Robot whether the server is off", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now())
		robotMock := newRobotMock(robotOperatingStatusShutOff)
		service := newTestService(host, robotMock, nil, nil, nil)

		Expect(service.continuePowerCycle(context.Background(), true)).To(Equal(actionContinue{delay: powerOffWaitTime}))

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerLongRebootTriggered))
		robotMock.AssertNotCalled(GinkgoT(), "GetReboot", mock.Anything)
		robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)
	})

	It("sends power when Robot reports the server as shut off", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-50*time.Second))
		robotMock := newRobotMock(robotOperatingStatusShutOff)
		service := newTestService(host, robotMock, nil, nil, nil)

		Expect(service.continuePowerCycle(context.Background(), true)).To(BeAssignableToTypeOf(actionContinue{}))

		// the reboot is now power. Its timeouts start when power was sent.
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerRebootTriggered))
		Expect(time.Since(host.Spec.Status.RebootTriggeredAt.Time)).To(BeNumerically("<", 5*time.Second))
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePower)
		robotMock.AssertNumberOfCalls(GinkgoT(), "RebootBMServer", 1)
	})

	It("asks Robot again when it does not report the server as shut off yet", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-10*time.Second))
		robotMock := newRobotMock("running")
		service := newTestService(host, robotMock, nil, nil, nil)

		Expect(service.continuePowerCycle(context.Background(), true)).To(Equal(actionContinue{delay: 15 * time.Second}))

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerLongRebootTriggered))
		robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)
	})

	It("returns an error and sends nothing when Robot does not answer whether the server is off", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-10*time.Second))
		robotMock := &robotmock.Client{}
		robotMock.On("GetReboot", mock.Anything).Return(nil, errors.New("robot is down"))
		service := newTestService(host, robotMock, nil, nil, nil)

		Expect(service.continuePowerCycle(context.Background(), true)).To(BeAssignableToTypeOf(actionError{}))

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerLongRebootTriggered))
		robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)
	})

	It("returns an error and keeps waiting to send power when the power call fails", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-10*time.Second))
		robotMock := &robotmock.Client{}
		robotMock.On("GetReboot", mock.Anything).Return(&models.Reset{OperatingStatus: robotOperatingStatusShutOff}, nil)
		robotMock.On("RebootBMServer", mock.Anything, infrav1.RebootTypePower).Return(nil, errors.New("robot is down"))
		service := newTestService(host, robotMock, nil, nil, nil)

		Expect(service.continuePowerCycle(context.Background(), true)).To(BeAssignableToTypeOf(actionError{}))

		// the next reconcile asks Robot again and sends power again
		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerLongRebootTriggered))
	})

	// GetReboot fails here. The hardware reset must not depend on it.
	It("sends a hardware reset when it could not send power within powerOffTimeout", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-2*powerOffTimeout))
		robotMock := &robotmock.Client{}
		robotMock.On("GetBootRescue", mock.Anything).Return(&models.Rescue{Active: true}, nil)
		robotMock.On("GetReboot", mock.Anything).Return(nil, errors.New("robot is down"))
		robotMock.On("RebootBMServer", mock.Anything, mock.Anything).Return(nil, nil)
		service := newTestService(host, robotMock, nil, nil, nil)

		Expect(service.continuePowerCycle(context.Background(), true)).To(BeAssignableToTypeOf(actionContinue{}))

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeHardwareRebootTriggered))
		robotMock.AssertNotCalled(GinkgoT(), "GetReboot", mock.Anything)
		robotMock.AssertCalled(GinkgoT(), "GetBootRescue", mock.Anything)
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypeHardware)
		robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePower)
	})

	It("actionRegistering continues the power cycle without ssh, because the server is off", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-10*time.Second))
		robotMock := newRobotMock(robotOperatingStatusShutOff)
		sshMock := &sshmock.Client{}
		service := newTestService(host, robotMock, bmmock.NewSSHFactory(sshMock, sshMock, sshMock), nil, helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		Expect(service.actionRegistering(context.Background())).To(BeAssignableToTypeOf(actionContinue{}))

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerRebootTriggered))
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePower)
		sshMock.AssertNotCalled(GinkgoT(), "GetHostName", mock.Anything)
	})

	It("actionEnsureProvisioned continues the power cycle without ssh, because the server is off", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-10*time.Second))
		robotMock := newRobotMock(robotOperatingStatusShutOff)
		sshMock := &sshmock.Client{}
		service := newTestService(host, robotMock, bmmock.NewSSHFactory(sshMock, sshMock, sshMock),
			helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

		Expect(service.actionEnsureProvisioned(context.Background())).To(BeAssignableToTypeOf(actionContinue{}))

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerRebootTriggered))
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePower)
		sshMock.AssertNotCalled(GinkgoT(), "GetHostName", mock.Anything)
	})

	It("waits for the server to boot after power", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerRebootTriggered, time.Now().Add(-2*time.Minute))
		robotMock := newRobotMock("running")
		service := newTestService(host, robotMock, nil, nil, nil)

		failed, err := service.handleIncompleteBoot(context.Background(), true, true, false)
		Expect(err).To(Succeed())
		Expect(failed).To(BeFalse())

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerRebootTriggered))
		robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)
	})

	It("sends a hardware reset when the server does not boot in time after power", func() {
		host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerRebootTriggered, time.Now().Add(-2*hardwareResetTimeout))
		robotMock := newRobotMock("running")
		service := newTestService(host, robotMock, nil, nil, nil)

		failed, err := service.handleIncompleteBoot(context.Background(), true, true, false)
		Expect(err).To(Succeed())
		Expect(failed).To(BeFalse())

		Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeHardwareRebootTriggered))
		robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypeHardware)
	})

	DescribeTable("fails right away if the server booted into the wrong system after the power cycle",
		func(isRebootIntoRescue bool) {
			host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerRebootTriggered, time.Now().Add(-2*time.Minute))
			robotMock := newRobotMock("running")
			service := newTestService(host, robotMock, nil, nil, nil)

			failed, err := service.handleIncompleteBoot(context.Background(), isRebootIntoRescue, false, false)
			Expect(err).To(MatchError(ContainSubstring("after power cycle")))
			Expect(failed).To(BeTrue())

			Expect(v1beta1conditions.Get(host, infrav1.ProvisionSucceededCondition).Reason).To(Equal(infrav1.BootedIntoWrongSystemReason))
			robotMock.AssertNotCalled(GinkgoT(), "RebootBMServer", mock.Anything, mock.Anything)
		},
		Entry("rescue", true),
		Entry("node", false),
	)

	Context("reboot annotation with NoSSHAfterInstallImage=true", func() {
		It("sends power_long", func() {
			host := newPowerCycleHost(powerCycleRebootTypes, "", time.Time{})
			host.SetAnnotations(map[string]string{infrav1.RebootAnnotation: "reboot"})
			host.Spec.Status.SSHSpec.NoSSHAfterInstallImage = true
			robotMock := newRobotMock("running")
			service := newTestService(host, robotMock, nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

			Expect(service.actionProvisioned(context.Background())).To(BeAssignableToTypeOf(actionContinue{}))

			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerLongRebootTriggered))
			robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePowerLong)
			robotMock.AssertNumberOfCalls(GinkgoT(), "RebootBMServer", 1)
		})

		// The workload cluster client is never set up in this test. actionProvisioned must send power
		// before it reads the Node, because the API server might not answer while this node is off.
		It("sends power when Robot reports the server as shut off, before it reads the Node", func() {
			host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-10*time.Second))
			host.SetAnnotations(map[string]string{infrav1.RebootAnnotation: "reboot"})
			host.Spec.Status.NodeBootID = fakeBootID
			host.Spec.Status.Rebooted = true
			host.Spec.Status.SSHSpec.NoSSHAfterInstallImage = true
			robotMock := newRobotMock(robotOperatingStatusShutOff)
			service := newTestService(host, robotMock, nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
			service.scope.WorkloadClusterClientFactory = nil

			Expect(service.actionProvisioned(context.Background())).To(BeAssignableToTypeOf(actionContinue{}))

			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerRebootTriggered))
			robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePower)
		})

		It("sends power even when the reboot annotation was removed during the power cycle", func() {
			host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerLongRebootTriggered, time.Now().Add(-10*time.Second))
			robotMock := newRobotMock(robotOperatingStatusShutOff)
			service := newTestService(host, robotMock, nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

			Expect(service.actionProvisioned(context.Background())).To(BeAssignableToTypeOf(actionContinue{}))

			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypePowerRebootTriggered))
			robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypePower)
		})

		It("clears the power cycle from errorType when the reboot annotation is gone", func() {
			host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerRebootTriggered, time.Now().Add(-10*time.Second))
			host.Spec.Status.NodeBootID = fakeBootID
			service := newTestService(host, newRobotMock("running"), nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))

			Expect(service.actionProvisioned(context.Background())).To(BeAssignableToTypeOf(actionFinished{}))

			Expect(host.Spec.Status.ErrorType).To(BeEmpty())
		})

		It("sends a hardware reset when the node does not come back in time after power", func() {
			host := newPowerCycleHost(powerCycleRebootTypes, infrav1.ErrorTypePowerRebootTriggered, time.Now().Add(-6*time.Minute))
			host.SetAnnotations(map[string]string{infrav1.RebootAnnotation: "reboot"})
			host.Spec.Status.NodeBootID = fakeBootID
			host.Spec.Status.Rebooted = true
			host.Spec.Status.SSHSpec.NoSSHAfterInstallImage = true
			robotMock := newRobotMock("running")
			service := newTestService(host, robotMock, nil, helpers.GetDefaultSSHSecret(osSSHKeyName, "default"), helpers.GetDefaultSSHSecret(rescueSSHKeyName, "default"))
			// the hardware reset must not need the workload cluster, which might not answer
			service.scope.WorkloadClusterClientFactory = nil

			Expect(service.actionProvisioned(context.Background())).To(BeAssignableToTypeOf(actionContinue{}))

			Expect(host.Spec.Status.ErrorType).To(Equal(infrav1.ErrorTypeHardwareRebootTriggered))
			Expect(host.Spec.Status.HasFatalError()).To(BeFalse())
			robotMock.AssertCalled(GinkgoT(), "RebootBMServer", mock.Anything, infrav1.RebootTypeHardware)
		})
	})
})
