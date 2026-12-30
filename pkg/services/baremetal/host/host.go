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

// Package host manages the state and reconcilement of bare metal host objects.
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stoewer/go-strcase"
	"github.com/syself/hrobot-go/models"
	"golang.org/x/crypto/ssh"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	conditions "sigs.k8s.io/cluster-api/util/conditions"
	deprecatedv1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
	"github.com/syself/cluster-api-provider-hetzner/pkg/scope"
	sshclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/client/ssh"
	"github.com/syself/cluster-api-provider-hetzner/pkg/services/customprovisioner"
	"github.com/syself/cluster-api-provider-hetzner/pkg/utils"
)

const (
	rebootWaitTime           time.Duration = 15 * time.Second
	sshResetTimeout          time.Duration = 8 * time.Minute
	softwareResetTimeout     time.Duration = 10 * time.Minute
	hardwareResetTimeout     time.Duration = 10 * time.Minute
	connectionRefusedTimeout time.Duration = 10 * time.Minute
	rescue                   string        = "rescue"
	rescuePort               int           = 22
	gbToMebiBytes            int           = 1000
	gbToBytes                int           = 1000000 * gbToMebiBytes
	kikiToMebiBytes          int           = 1024

	errMsgFailedReboot                 = "failed to reboot bare metal server: %w"
	errMsgInvalidSSHStdOut             = "invalid output in stdOut: %w"
	errMsgFailedHandlingIncompleteBoot = "failed to handle incomplete boot: %w"
	rebootServerStr                    = "RebootBMServer"

	// PostInstallScriptFinished is a marker in the output of installimage. If it is not present,
	// then install-image failed.
	PostInstallScriptFinished = "POST_INSTALL_SCRIPT_FINISHED"

	// powerOffWaitTime is the minimum time between power_long and power. We send power once Robot
	// reports "shut off" and this time has passed since power_long. Robot's answer to power_long
	// usually reports "shut off" already. In that case the server is off for at least this long.
	powerOffWaitTime time.Duration = 5 * time.Second
	// powerOffTimeout is how long after power_long we try to send power. When Robot does not report
	// "shut off" in time, or the Robot calls keep failing, we send a hardware reset.
	powerOffTimeout time.Duration = 2 * time.Minute
	// robotOperatingStatusShutOff is the operating_status that Robot's GET /reset/{server-number}
	// reports for a server that is off.
	robotOperatingStatusShutOff = "shut off"
)

var (
	baremetalCustomProvisionerDir = "/shared"

	errNilSSHSecret         = fmt.Errorf("ssh secret is nil")
	errWrongSSHKey          = fmt.Errorf("wrong ssh key")
	errSSHConnectionRefused = fmt.Errorf("ssh connection refused")
	errUnexpectedRebootType = fmt.Errorf("unexpected reboot type")
	errSSHGetHostname       = fmt.Errorf("failed to get hostname via ssh")
	errEmptyHostName        = fmt.Errorf("hostname is empty")
	errUnexpectedHostName   = fmt.Errorf("unexpected hostname")
	errMissingStorageDevice = fmt.Errorf("missing storage device")
	errUnknownRota          = fmt.Errorf("unknown rota")
	errSSHStderr            = fmt.Errorf("ssh cmd returned non-empty StdErr")
)

// Service defines struct with machine scope to reconcile HetznerBareMetalHosts.
type Service struct {
	scope *scope.BareMetalHostScope
}

// NewService outs a new service with machine scope.
func NewService(s *scope.BareMetalHostScope) *Service {
	return &Service{
		scope: s,
	}
}

// Reconcile implements reconcilement of HetznerBareMetalHosts.
func (s *Service) Reconcile(ctx context.Context) (result reconcile.Result, err error) {
	initialState := s.scope.HetznerBareMetalHost.Status.ProvisioningState

	if !s.scope.HetznerBareMetalHost.DeletionTimestamp.IsZero() {
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.HostReadyV1Beta1Condition,
			infrav1.DeletionInProgressV1Beta1Reason,
			clusterv1.ConditionSeverityWarning,
			"Host is not ready because it is being deleted",
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostDeletingCondition,
			Status:  metav1.ConditionTrue,
			Reason:  infrav1.HetznerBareMetalHostDeletingReason,
			Message: "Host is being deleted",
		})
	}

	hostStateMachine := newHostStateMachine(s.scope.HetznerBareMetalHost, s, s.scope.Logger)

	// reconcile state
	actResult := hostStateMachine.ReconcileState(ctx)

	result, err = actResult.Result()
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("action %q failed: %w", initialState, err)
	}

	return result, nil
}

// setHostError updates the host's error status and, if the error is permanent, emits the
// corresponding warning event.
func (s *Service) setHostError(errType infrav1.ErrorType, errMessage string) {
	if permanentErrorSet, message := s.scope.HetznerBareMetalHost.SetError(errType, errMessage); permanentErrorSet {
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"PermanentErrorSet",
			message,
		)
	}
}

// previous: None
// next: Registering
func (s *Service) actionPreparing(ctx context.Context) actionResult {
	markProvisionPending(s.scope.HetznerBareMetalHost, infrav1.StatePreparing)

	server, err := s.scope.RobotClient.GetBMServer(int(s.scope.HetznerBareMetalHost.Spec.ServerID))
	if err != nil {
		// If Robot API returned "unauthorized" error - mark condition RobotCredentialsAvailable as false
		// with reason RobotCredentialsInvalid and stop reconciling.
		if models.IsError(err, models.ErrorCodeUnauthorized) {
			msg := "Robot API returned unauthorized; verify the credentials in the referenced secret are correct"
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.RobotCredentialsAvailableV1Beta1Condition,
				infrav1.RobotCredentialsInvalidV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostRobotCredentialsAvailableCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostRobotCredentialsInvalidReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"RobotCredentialsInvalid",
				msg,
			)

			return actionStop{}
		}

		s.handleRobotRateLimitExceeded(err, "GetBMServer")
		if models.IsError(err, models.ErrorCodeServerNotFound) {
			msg := "GetBMServer (Robot API) replied: ServerNotFound"
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.ProvisionSucceededV1Beta1Condition,
				infrav1.ServerNotFoundV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostServerNotFoundReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				infrav1.HetznerBareMetalHostServerNotFoundReason,
				msg,
			)
			s.setHostError(infrav1.ErrorTypePermanent, msg)
			return actionStop{}
		}
		if sshclient.IsTimeoutError(err) {
			return s.handleRobotTimeout(err, "GetBMServer")
		}
		return actionError{err: fmt.Errorf("failed to get bare metal server: %w", err)}
	}

	deprecatedv1beta1conditions.MarkTrue(s.scope.HetznerBareMetalHost, infrav1.RobotCredentialsAvailableV1Beta1Condition)
	conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
		Type:   infrav1.HetznerBareMetalHostRobotCredentialsAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.HetznerBareMetalHostRobotCredentialsAvailableReason,
	})

	s.scope.HetznerBareMetalHost.Status.RobotProduct = server.Product

	if server.ServerIP == "" {
		msg := fmt.Sprintf("bare metal server %d has no IPv4 address assigned", s.scope.HetznerBareMetalHost.Spec.ServerID)
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.ServerHasNoIPv4V1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostServerHasNoIPv4Reason,
			Message: msg,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			infrav1.HetznerBareMetalHostServerHasNoIPv4Reason,
			msg,
		)
		s.setHostError(infrav1.ErrorTypePermanent, msg)
		return actionStop{}
	}

	s.scope.HetznerBareMetalHost.Status.IPv4 = server.ServerIP
	s.scope.HetznerBareMetalHost.Status.IPv6 = server.ServerIPv6Net + "1"

	sshKey, actResult := s.ensureSSHKey(ptr.Deref(s.scope.HetznerCluster.Spec.SSHKeys.RescueSecretRef, infrav1.SSHSecretRef{}), s.scope.RescueSSHSecret)
	if _, isComplete := actResult.(actionComplete); !isComplete {
		return actResult
	}

	s.scope.HetznerBareMetalHost.Status.SSHStatus.RescueKey = sshKey

	reboot, err := s.scope.RobotClient.GetReboot(int(s.scope.HetznerBareMetalHost.Spec.ServerID))
	if err != nil {
		s.handleRobotRateLimitExceeded(err, "GetReboot")
		return actionError{err: fmt.Errorf("failed to get reboot: %w", err)}
	}

	rebootTypes, err := rebootTypesFromStringList(reboot.Type)
	if err != nil {
		return actionError{err: fmt.Errorf("failed to unmarshal: %w", err)}
	}
	s.scope.HetznerBareMetalHost.Status.RebootTypes = rebootTypes

	if err := s.enforceRescueMode(); err != nil {
		return actionError{err: fmt.Errorf("failed to enforce rescue mode: %w", err)}
	}

	if s.scope.SSHAfterInstallImageEnabled() {
		// We have ssh access to running nodes. Maybe we can reboot via ssh instead of
		// using the robot API.
		sshClient := s.scope.SSHClientFactory.NewClient(sshclient.Input{
			PrivateKey: sshclient.CredentialsFromSecret(s.scope.OSSSHSecret, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.Name, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PublicKey, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PrivateKey).PrivateKey,
			Port:       int(ptr.Deref(s.scope.HetznerBareMetalMachine.Spec.SSHSpec.PortAfterInstallImage, infrav1.DefaultPortAfterInstallImage)),
			IP:         s.scope.HetznerBareMetalHost.Status.GetIPAddress(),
		})

		// Check hostname with sshClient
		out := sshClient.GetHostName(ctx)
		if trimLineBreak(out.StdOut) != "" {
			// we managed access with ssh - we can do an ssh reboot
			if err := handleSSHError(sshClient.Reboot(ctx)); err != nil {
				return actionError{err: fmt.Errorf("failed to reboot server via ssh (actionPreparing): %w", err)}
			}
			msg := "Rebooting into rescue mode."
			s.createSSHRebootEvent(ctx, s.scope.HetznerBareMetalHost, msg)
			setOngoingReboot(s.scope.HetznerBareMetalHost, infrav1.RebootTypeSSH, fmt.Sprintf("Phase %s, reboot via ssh: %s",
				s.scope.HetznerBareMetalHost.Status.ProvisioningState, msg))
			return actionComplete{} // next: Registering
		}
	}

	// rebootTypeAfterTimeout picks a software reboot, a power cycle or a hardware reboot.
	rebootType := rebootTypeAfterTimeout(s.scope.HetznerBareMetalHost)

	if _, err := s.scope.RobotClient.RebootBMServer(int(s.scope.HetznerBareMetalHost.Spec.ServerID), rebootType); err != nil {
		s.handleRobotRateLimitExceeded(err, rebootServerStr)
		return actionError{err: fmt.Errorf(errMsgFailedReboot, err)}
	}

	msg := s.createRebootEvent(ctx, s.scope.HetznerBareMetalHost, rebootType, "Reboot into rescue system.")
	setOngoingReboot(s.scope.HetznerBareMetalHost, rebootType, msg)
	return actionComplete{} // next: Registering
}

func (s *Service) enforceRescueMode() error {
	// delete old rescue activations if exist, as the ssh key might have changed in between
	if _, err := s.scope.RobotClient.DeleteBootRescue(int(s.scope.HetznerBareMetalHost.Spec.ServerID)); err != nil {
		s.handleRobotRateLimitExceeded(err, "DeleteBootRescue")
		return fmt.Errorf("failed to delete boot rescue: %w", err)
	}
	// Rescue system is still not active - activate again
	if _, err := s.scope.RobotClient.SetBootRescue(
		int(s.scope.HetznerBareMetalHost.Spec.ServerID),
		s.scope.HetznerBareMetalHost.Status.SSHStatus.RescueKey.Fingerprint,
	); err != nil {
		s.handleRobotRateLimitExceeded(err, "SetBootRescue")
		return fmt.Errorf("failed to set boot rescue: %w", err)
	}
	return nil
}

func rebootTypesFromStringList(rebootTypeStringList []string) ([]infrav1.RebootType, error) {
	var rebootTypes []infrav1.RebootType
	b, err := json.Marshal(rebootTypeStringList)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal: %w", err)
	}
	if err := json.Unmarshal(b, &rebootTypes); err != nil {
		return nil, fmt.Errorf("failed to unmarshal: %w", err)
	}
	return rebootTypes, nil
}

// ensureSSHKey ensures that the given ssh key is known to the Robot-API.
// s.scope.RobotClient.SetSSHKey() gets used to upload the public-key, if it is not there yet.
func (s *Service) ensureSSHKey(sshSecretRef infrav1.SSHSecretRef, sshSecret *corev1.Secret) (infrav1.SSHKey, actionResult) {
	if sshSecret == nil {
		return infrav1.SSHKey{}, actionError{err: errNilSSHSecret}
	}
	hetznerSSHKeys, err := s.scope.RobotClient.ListSSHKeys()
	if err != nil {
		s.handleRobotRateLimitExceeded(err, "ListSSHKeys")
		if !models.IsError(err, models.ErrorCodeNotFound) {
			return infrav1.SSHKey{}, actionError{err: fmt.Errorf("failed to list ssh keys: %w", err)}
		}
	}

	foundSSHKey := false
	var sshKey infrav1.SSHKey
	for _, hetznerSSHKey := range hetznerSSHKeys {
		if strings.TrimSuffix(string(sshSecret.Data[sshSecretRef.Key.Name]), "\n") == hetznerSSHKey.Name {
			foundSSHKey = true
			sshKey.Name = hetznerSSHKey.Name
			sshKey.Fingerprint = hetznerSSHKey.Fingerprint
		}
	}

	// Upload SSH key if not found
	if !foundSSHKey {
		publicKey := string(sshSecret.Data[sshSecretRef.Key.PublicKey])
		hetznerSSHKey, err := s.scope.RobotClient.SetSSHKey(string(sshSecret.Data[sshSecretRef.Key.Name]), publicKey)
		if err != nil {
			s.handleRobotRateLimitExceeded(err, "SetSSHKey")
			if models.IsError(err, models.ErrorCodeKeyAlreadyExists) {
				// Robot SSH-keys API is a bit strange: the public key value must be unique; you
				// can’t add the same key twice. Uniqueness is checked by key value, not by the
				// key’s name.
				msg := fmt.Sprintf("cannot upload ssh key %q (from secret %q) - exists already under a different name: %s",
					string(sshSecret.Data[sshSecretRef.Key.Name]), sshSecretRef.Name, err.Error())
				deprecatedv1beta1conditions.MarkFalse(
					s.scope.HetznerBareMetalHost,
					infrav1.CredentialsAvailableV1Beta1Condition,
					infrav1.SSHKeyAlreadyExistsV1Beta1Reason,
					clusterv1.ConditionSeverityError,
					"%s",
					msg,
				)
				conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
					Type:    infrav1.HetznerBareMetalHostSSHKeysAvailableCondition,
					Status:  metav1.ConditionFalse,
					Reason:  infrav1.HetznerBareMetalHostSSHKeyAlreadyExistsReason,
					Message: msg,
				})
				s.scope.EventRecorder.Event(
					s.scope.HetznerBareMetalHost,
					corev1.EventTypeWarning,
					"SSHKeyAlreadyExists",
					msg,
				)
				return infrav1.SSHKey{}, actionContinue{delay: 5 * time.Minute}
			}
			return infrav1.SSHKey{}, actionError{err: fmt.Errorf("failed to set ssh key: %w", err)}
		}

		sshKey.Name = hetznerSSHKey.Name
		sshKey.Fingerprint = hetznerSSHKey.Fingerprint
	}
	return sshKey, actionComplete{}
}

// handleIncompleteBoot checks if the reboot was successful.
// If it was not successful, it tries other reboot methods.
// Order: SSH -> Software -> Power cycle -> Hardware. We skip the reboot methods that Robot does not
// offer for the server.
// It returns failed=true when the server cannot be reached in time and the caller should
// record a fatal error on the host.
func (s *Service) handleIncompleteBoot(ctx context.Context, isRebootIntoRescue, isTimeout, isConnectionRefused bool) (failed bool, err error) {
	// Connection refused error might be a sign that the ssh port is wrong - but might also come
	// right after a reboot and is expected then. Therefore, we wait for some time and if the
	// error keeps coming, we give an error.
	if isConnectionRefused {
		if hasTimedOut(s.scope.HetznerBareMetalHost.Status.OngoingReboot, connectionRefusedTimeout) {
			msg := "Connection error when targeting server with ssh that might be due to a wrong ssh port. Please check."
			if isRebootIntoRescue {
				msg = "Connection error. Can't reach rescue system via ssh."
			}
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.ProvisionSucceededV1Beta1Condition,
				infrav1.SSHConnectionRefusedV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostSSHConnectionRefusedReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"SSHConnectionError",
				msg,
			)
			return true, fmt.Errorf("%w - might be due to wrong port", errSSHConnectionRefused)
		}
		return false, nil
	}

	// Check whether we are already waiting for a reboot, meaning that the reboot did not finish in time.
	// Then take action accordingly. For example, if a reboot via ssh timed out, we opt for a (software) reboot
	// via API instead. If a software reboot fails / takes too long, then we trigger a hardware reboot.
	ongoingReboot := s.scope.HetznerBareMetalHost.Status.OngoingReboot
	if !ongoingReboot.IsDefined() {
		if isTimeout {
			// A timeout error from SSH indicates that the server did not yet finish rebooting.
			// No reboot is recorded, so record this one as an ssh reboot. Then the ssh reboot timeout
			// applies to it.
			setOngoingReboot(s.scope.HetznerBareMetalHost, infrav1.RebootTypeSSH, "ssh timeout error - server has not restarted yet")
			return false, nil
		}

		// We did not get an error with ssh - but also not the expected hostname. Therefore,
		// the (ssh) reboot did not start. We trigger an API reboot instead.
		return false, s.handleSSHRebootFailed(ctx, isTimeout, isRebootIntoRescue)
	}

	switch ongoingReboot.Type {
	case infrav1.RebootTypeSSH:
		return false, s.handleSSHRebootFailed(ctx, isTimeout, isRebootIntoRescue)

	case infrav1.RebootTypeSoftware:
		return false, s.handleSoftwareRebootFailed(ctx, isTimeout, isRebootIntoRescue)

	case infrav1.RebootTypePower:
		return s.handlePowerRebootFailed(ctx, isTimeout, isRebootIntoRescue)

	case infrav1.RebootTypeHardware:
		return s.handleHardwareRebootFailed(isTimeout, isRebootIntoRescue)
	}

	return false, fmt.Errorf("%w: %s", errUnexpectedRebootType, ongoingReboot.Type)
}

func (s *Service) handleSSHRebootFailed(ctx context.Context, isSSHTimeoutError, wantsRescue bool) error {
	// If it is not a timeout error, then the ssh command (get hostname) worked, but didn't give us the
	// right hostname. This means that the server has not been rebooted and we need to escalate.
	// If we got a timeout error from ssh, it means that the server has not yet finished rebooting.
	// If the timeout for ssh reboots has been reached, then escalate.
	rebootInto := "node"
	if wantsRescue {
		rebootInto = "rescue mode"
	}
	if !isSSHTimeoutError || hasTimedOut(s.scope.HetznerBareMetalHost.Status.OngoingReboot, sshResetTimeout) {
		if wantsRescue {
			// make sure hat we boot into rescue mode if that is necessary
			if err := s.ensureRescueMode(); err != nil {
				return fmt.Errorf("failed to ensure rescue mode: %w", err)
			}
		}

		// rebootTypeAfterTimeout picks a software reboot, a power cycle or a hardware reboot.
		rebootType := rebootTypeAfterTimeout(s.scope.HetznerBareMetalHost)

		if _, err := s.scope.RobotClient.RebootBMServer(int(s.scope.HetznerBareMetalHost.Spec.ServerID), rebootType); err != nil {
			s.handleRobotRateLimitExceeded(err, rebootServerStr)
			return fmt.Errorf(errMsgFailedReboot, err)
		}
		msg := fmt.Sprintf("Reboot via ssh into %s failed. Now using rebootType %q.",
			rebootInto, rebootType)
		msg = s.createRebootEvent(ctx, s.scope.HetznerBareMetalHost, rebootType, msg)
		setOngoingReboot(s.scope.HetznerBareMetalHost, rebootType, msg)
	}
	return nil
}

// rebootTypeAfterTimeout returns the reboot type we send through Robot. It returns sw if Robot offers
// it. Otherwise it returns power_long, the first step of a power cycle, if Robot offers power_long and
// power. Otherwise it returns hw.
// We prefer a power cycle to hw, because hw keeps the power on. Some GPUs, e.g. the NVIDIA RTX PRO
// 6000 Blackwell, are sometimes missing from the PCI bus after hw. They come back after a power cycle.
func rebootTypeAfterTimeout(host *infrav1.HetznerBareMetalHost) infrav1.RebootType {
	switch {
	case host.HasSoftwareReboot():
		return infrav1.RebootTypeSoftware
	case host.HasPowerCycle():
		return infrav1.RebootTypePowerLong
	case host.HasHardwareReboot():
		return infrav1.RebootTypeHardware
	default:
		// this is very unexpected and indicates something to be seriously wrong
		panic("no software or hardware reboot available for host")
	}
}

func (s *Service) handleSoftwareRebootFailed(ctx context.Context, isSSHTimeoutError, wantsRescue bool) error {
	rebootInto := "node"
	if wantsRescue {
		rebootInto = "rescue mode"
	}
	// If it is not a timeout error, then the ssh command (get hostname) worked, but didn't give us the
	// right hostname. This means that the server has not been rebooted and we need to escalate.
	// If we got a timeout error from ssh, it means that the server has not yet finished rebooting.
	// If the timeout for software reboots has been reached, then escalate.
	if !isSSHTimeoutError || hasTimedOut(s.scope.HetznerBareMetalHost.Status.OngoingReboot, softwareResetTimeout) {
		if wantsRescue {
			// make sure hat we boot into rescue mode if that is necessary
			if err := s.ensureRescueMode(); err != nil {
				return fmt.Errorf("failed to ensure rescue mode: %w", err)
			}
		}
		rebootType := infrav1.RebootTypeHardware
		if s.scope.HetznerBareMetalHost.HasPowerCycle() {
			rebootType = infrav1.RebootTypePowerLong
		}
		if _, err := s.scope.RobotClient.RebootBMServer(int(s.scope.HetznerBareMetalHost.Spec.ServerID), rebootType); err != nil {
			s.handleRobotRateLimitExceeded(err, rebootServerStr)
			return fmt.Errorf(errMsgFailedReboot, err)
		}
		msg := fmt.Sprintf("Reboot via type 'software' into %s failed. Now using rebootType %q.",
			rebootInto, rebootType)
		msg = s.createRebootEvent(ctx, s.scope.HetznerBareMetalHost, rebootType, msg)
		setOngoingReboot(s.scope.HetznerBareMetalHost, rebootType, msg)
	}

	return nil
}

// handleHardwareRebootFailed is called when the hostname check fails after we sent a hardware reset.
// The hardware reset is the last reboot we send. This function does not send another one. It returns
// true when the caller should record a fatal error on the host.
//
// There are only two possibilities here. Either ssh timed out (isSSHTimeoutError is true), or ssh
// returned a wrong hostname (isSSHTimeoutError is false). Note that handleIncompleteBoot handles
// connection refused before it calls this function, so connection refused never reaches this function.
func (s *Service) handleHardwareRebootFailed(isSSHTimeoutError, wantsRescue bool) (bool, error) {
	rebootInto := "node"
	if wantsRescue {
		rebootInto = "rescue mode"
	}

	// ssh returned a wrong hostname. This means server finished booting, but booted into the wrong system.
	// Waiting longer does not change this. We give up right away.
	if !isSSHTimeoutError {
		msg := "The server did not boot into the installed operating system after the hardware reboot. Please check if the server is working properly."
		if wantsRescue {
			msg = "The server did not boot into the rescue system after the hardware reboot. Please ensure that the machine tries to boot from network before booting from disk. This setting needs to be enabled permanently in the BIOS."
		}
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.BootedIntoWrongSystemV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostBootedIntoWrongSystemReason,
			Message: msg,
		})

		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			infrav1.HetznerBareMetalHostBootedIntoWrongSystemReason,
			msg,
		)

		return true, fmt.Errorf("server did not boot into %s after hardware reboot", rebootInto)
	}

	// ssh timed out. The server is probably still booting. We give up only when hardwareResetTimeout
	// has passed since we sent the hardware reset.
	if hasTimedOut(s.scope.HetznerBareMetalHost.Status.OngoingReboot, hardwareResetTimeout) {
		msg := "reboot to node timed out - please check if server is working properly"
		if wantsRescue {
			msg = "The rescue system could not be reached. Please ensure that the machine tries to boot from network before booting from disk. This setting needs to be enabled permanently in the BIOS."
		}
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.RebootTimedOutV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostRebootTimeoutReachedReason,
			Message: msg,
		})

		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"HardwareRebootTimedOut",
			msg,
		)

		return true, fmt.Errorf("hardware reboot (to %s) timed out", rebootInto)
	}

	// the server still has time to boot. The caller checks the hostname again later.
	return false, nil
}

// handlePowerRebootFailed is called when the hostname check fails after a power cycle. It sends a
// hardware reset when the server does not come back in time. It returns true when the caller should
// record a fatal error on the host.
func (s *Service) handlePowerRebootFailed(ctx context.Context, isSSHTimeoutError, wantsRescue bool) (bool, error) {
	rebootInto := "node"
	if wantsRescue {
		rebootInto = "rescue mode"
	}

	// ssh returned a wrong hostname. The server booted into the wrong system. A hardware reset uses the
	// same boot order. We give up right away.
	if !isSSHTimeoutError {
		msg := "The server did not boot into the installed operating system after the power cycle. Please check if the server is working properly."
		if wantsRescue {
			msg = "The server did not boot into the rescue system after the power cycle. Please ensure that the server tries to boot from network before booting from disk. This setting needs to be enabled permanently in the BIOS."
		}
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.BootedIntoWrongSystemV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostBootedIntoWrongSystemReason,
			Message: msg,
		})

		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			infrav1.HetznerBareMetalHostBootedIntoWrongSystemReason,
			msg,
		)

		return true, fmt.Errorf("server did not boot into %s after power cycle", rebootInto)
	}

	// ssh timed out. The server is probably still booting. We wait hardwareResetTimeout, as we do after
	// a hardware reset.
	if !hasTimedOut(s.scope.HetznerBareMetalHost.Status.OngoingReboot, hardwareResetTimeout) {
		return false, nil
	}

	msg := fmt.Sprintf("Power cycle into %s timed out. Now using rebootType %q.", rebootInto, infrav1.RebootTypeHardware)
	return false, s.sendHardwareResetAfterPowerCycle(ctx, wantsRescue, msg)
}

// continuePowerCycle sends power once Robot reports the server as off and powerOffWaitTime has passed
// since power_long. power on a running server would shut it down. It sends a hardware reset when it
// could not send power within powerOffTimeout.
func (s *Service) continuePowerCycle(ctx context.Context, wantsRescue bool) actionResult {
	host := s.scope.HetznerBareMetalHost

	// 1. Wait until powerOffWaitTime has passed since power_long.
	if !hasTimedOut(host.Status.OngoingReboot, powerOffWaitTime) {
		return actionContinue{delay: powerOffWaitTime}
	}

	// 2. We could not send power in time. Send a hardware reset. We check this before the Robot calls
	// below, so that a Robot call that keeps failing does not leave the server off.
	if hasTimedOut(host.Status.OngoingReboot, powerOffTimeout) {
		msg := fmt.Sprintf("Could not send power within %s after power_long. Now using rebootType %q.",
			powerOffTimeout, infrav1.RebootTypeHardware)
		if err := s.sendHardwareResetAfterPowerCycle(ctx, wantsRescue, msg); err != nil {
			return actionError{err: err}
		}
		return actionContinue{delay: 10 * time.Second}
	}

	// 3. Ask Robot whether the server is off.
	reset, err := s.scope.RobotClient.GetReboot(int(host.Spec.ServerID))
	if err != nil {
		s.handleRobotRateLimitExceeded(err, "GetReboot")
		return actionError{err: fmt.Errorf("failed to get reboot: %w", err)}
	}

	// 4. The server is off. Turn it on.
	if reset.OperatingStatus == robotOperatingStatusShutOff {
		if _, err := s.scope.RobotClient.RebootBMServer(int(host.Spec.ServerID), infrav1.RebootTypePower); err != nil {
			s.handleRobotRateLimitExceeded(err, rebootServerStr)
			return actionError{err: fmt.Errorf(errMsgFailedReboot, err)}
		}
		msg := s.createRebootEvent(ctx, host, infrav1.RebootTypePower, "Robot reports the server as shut off. Turning it on.")
		setOngoingReboot(host, infrav1.RebootTypePower, msg)
		return actionContinue{delay: 10 * time.Second}
	}

	// 5. Robot does not report the server as off yet. Ask again in 15 seconds.
	return actionContinue{delay: 15 * time.Second}
}

// sendHardwareResetAfterPowerCycle sends a hardware reset when the power cycle did not work, and
// records it as the ongoing reboot.
func (s *Service) sendHardwareResetAfterPowerCycle(ctx context.Context, wantsRescue bool, msg string) error {
	host := s.scope.HetznerBareMetalHost
	if wantsRescue {
		if err := s.ensureRescueMode(); err != nil {
			return fmt.Errorf("failed to ensure rescue mode: %w", err)
		}
	}
	if _, err := s.scope.RobotClient.RebootBMServer(int(host.Spec.ServerID), infrav1.RebootTypeHardware); err != nil {
		s.handleRobotRateLimitExceeded(err, rebootServerStr)
		return fmt.Errorf(errMsgFailedReboot, err)
	}
	msg = s.createRebootEvent(ctx, host, infrav1.RebootTypeHardware, msg)
	setOngoingReboot(host, infrav1.RebootTypeHardware, msg)
	return nil
}

// hasTimedOut returns true if we sent the ongoing reboot more than timeout ago. It returns false when
// there is no ongoing reboot.
func hasTimedOut(ongoingReboot infrav1.OngoingReboot, timeout time.Duration) bool {
	if !ongoingReboot.IsDefined() {
		return false
	}
	return ongoingReboot.TriggeredAt.Add(timeout).Before(time.Now())
}

func (s *Service) ensureRescueMode() error {
	rescue, err := s.scope.RobotClient.GetBootRescue(int(s.scope.HetznerBareMetalHost.Spec.ServerID))
	if err != nil {
		s.handleRobotRateLimitExceeded(err, "GetBootRescue")
		return fmt.Errorf("failed to get boot rescue: %w", err)
	}
	if !rescue.Active {
		// Rescue system is still not active - activate again
		if _, err := s.scope.RobotClient.SetBootRescue(
			int(s.scope.HetznerBareMetalHost.Spec.ServerID),
			s.scope.HetznerBareMetalHost.Status.SSHStatus.RescueKey.Fingerprint,
		); err != nil {
			s.handleRobotRateLimitExceeded(err, "SetBootRescue")
			return fmt.Errorf("failed to set boot rescue: %w", err)
		}
	}
	return nil
}

// previous: Preparing
// next: PreProvisioning
func (s *Service) actionRegistering(ctx context.Context) actionResult {
	// Do nothing for a host with a fatal or permanent error, because its CAPI Machine gets replaced.
	// Running this step again would send new reboots and replace the ProvisionSucceeded reason that
	// tells the user why the host failed.
	if s.scope.HetznerBareMetalHost.Status.HasFatalError() {
		return actionStop{}
	}

	markProvisionPending(s.scope.HetznerBareMetalHost, infrav1.StateRegistering)

	// ssh cannot reach the server while it is off after power_long. Turn it on first.
	if s.scope.HetznerBareMetalHost.Status.OngoingReboot.Type == infrav1.RebootTypePowerLong {
		return s.continuePowerCycle(ctx, true)
	}

	rescueSecretRef := ptr.Deref(s.scope.HetznerCluster.Spec.SSHKeys.RescueSecretRef, infrav1.SSHSecretRef{})
	creds := sshclient.CredentialsFromSecret(s.scope.RescueSSHSecret, rescueSecretRef.Key.Name, rescueSecretRef.Key.PublicKey, rescueSecretRef.Key.PrivateKey)
	in := sshclient.Input{
		PrivateKey: creds.PrivateKey,
		Port:       rescuePort,
		IP:         s.scope.HetznerBareMetalHost.Status.GetIPAddress(),
	}
	sshClient := s.scope.SSHClientFactory.NewClient(in)

	// Check hostname with sshClient
	out := sshClient.GetHostName(ctx)
	hostName := trimLineBreak(out.StdOut)

	if hostName != rescue {
		// give the reboot some time until it takes effect
		if s.hasJustRebooted() {
			return actionContinue{delay: 2 * time.Second}
		}

		isSSHTimeoutError, isSSHConnectionRefusedError, err := s.analyzeSSHOutputRegistering(out)
		if err != nil {
			// This can happen if the bare-metal server was taken by another mgt-cluster.
			// Check in https://robot.hetzner.com/server for the "History" of the server.
			return actionError{err: fmt.Errorf("failed to handle incomplete boot - registering: %w", err)}
		}

		failed, err := s.handleIncompleteBoot(ctx, true, isSSHTimeoutError, isSSHConnectionRefusedError)
		if failed {
			s.scope.SetHostError(infrav1.ErrorTypeFatal, err.Error())
			return actionStop{}
		}
		if err != nil {
			return actionError{err: fmt.Errorf(errMsgFailedHandlingIncompleteBoot, err)}
		}

		timeSinceReboot := "unknown"
		if ongoingReboot := s.scope.HetznerBareMetalHost.Status.OngoingReboot; ongoingReboot.IsDefined() {
			timeSinceReboot = time.Since(ongoingReboot.TriggeredAt.Time).Round(time.Second).String()
		}

		s.scope.Info("Could not reach rescue system. Will retry some seconds later.", "out", out.String(), "hostName", hostName,
			"isSSHTimeoutError", isSSHTimeoutError, "isSSHConnectionRefusedError", isSSHConnectionRefusedError, "timeSinceReboot", timeSinceReboot)
		return actionContinue{delay: 10 * time.Second}
	}

	// we are in rescue mode i.e. reboot was successful, now clear the ongoing reboot.
	clearOngoingReboot(s.scope.HetznerBareMetalHost)

	output := sshClient.GetHardwareDetailsDebug(ctx)
	if output.Err != nil {
		return actionError{err: fmt.Errorf("failed to obtain hardware for debugging: %w", output.Err)}
	}

	msg := fmt.Sprintf("%s\n\n", output.StdOut)
	if output.StdErr != "" {
		msg += fmt.Sprintf("stderr:\n%s\n\n", output.StdErr)
	}
	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"GetHardwareDetails",
		msg,
	)

	hardwareDetails, err := getHardwareDetails(ctx, sshClient)
	if err != nil {
		return actionError{err: fmt.Errorf("failed to get hardware details: %w", err)}
	}

	s.addHardwareInfo(ctx, sshClient, s.scope.HetznerBareMetalHost.Status.HardwareDetails, &hardwareDetails)

	if s.scope.HetznerBareMetalHost.Status.HardwareDetails != nil {
		diff := cmp.Diff(*s.scope.HetznerBareMetalHost.Status.HardwareDetails, hardwareDetails)
		if diff != "" {
			s.scope.Info("HardwareDetails changed", "diff", diff)
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeNormal,
				"HardwareDetails changed",
				diff,
			)
		}
	}
	// In case of a change in the disks, the WWNs got updated. This might lead to an outdated
	// RootDeviceHints, which the user sets to decide which disk to use for provisioning, even if
	// the server was already provisioned before. This will get caught by validateRootDeviceHints below.
	s.scope.HetznerBareMetalHost.Status.HardwareDetails = &hardwareDetails

	if s.scope.HetznerBareMetalHost.Spec.RootDeviceHints == nil {
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.RootDeviceHintsValidatedV1Beta1Condition,
			infrav1.ValidationFailedV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			infrav1.ErrorMessageMissingRootDeviceHints,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostRootDeviceHintsValidatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostRootDeviceHintsValidationFailedReason,
			Message: infrav1.ErrorMessageMissingRootDeviceHints,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"RootDeviceHintsInvalid",
			infrav1.ErrorMessageMissingRootDeviceHints,
		)
		// The user has to set spec.rootDeviceHints. We reconcile again when the spec changes.
		return actionStop{}
	}
	errMsg := s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.IsValidWithMessage()
	if errMsg != "" {
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.RootDeviceHintsValidatedV1Beta1Condition,
			infrav1.ValidationFailedV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			errMsg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostRootDeviceHintsValidatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostRootDeviceHintsValidationFailedReason,
			Message: errMsg,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"RootDeviceHintsInvalid",
			errMsg,
		)
		// The user has to correct spec.rootDeviceHints. We reconcile again when the spec changes.
		return actionStop{}
	}

	if err := validateRootDeviceWwnsAreSubsetOfExistingWwns(s.scope.HetznerBareMetalHost.Spec.RootDeviceHints,
		s.scope.HetznerBareMetalHost.Status.HardwareDetails.Storage); err != nil {
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.RootDeviceHintsValidatedV1Beta1Condition,
			infrav1.ValidationFailedV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			err.Error(),
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostRootDeviceHintsValidatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostRootDeviceHintsValidationFailedReason,
			Message: err.Error(),
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"RootDeviceHintsInvalid",
			err.Error(),
		)
		// The user has to point spec.rootDeviceHints at a wwn the server reports. We reconcile
		// again when the spec changes.
		return actionStop{}
	}

	// Check RAID for the second time.
	// See "tworaidchecks" for the other place.
	swraid := s.scope.HetznerBareMetalMachine.Swraid()
	msg = ""
	if swraid != 0 &&
		len(s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.Raid.WWN) < 2 {
		msg = "Invalid HetznerBareMetalHost: swraid of the HetznerBareMetalMachine is active. Use at least two WWNs in spec.rootDevideHints.raid.wwn."
	} else if swraid == 0 &&
		s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.WWN == "" {
		msg = "Invalid HetznerBareMetalHost: swraid of the HetznerBareMetalMachine is not active. Use spec.rootDevideHints.wwn and leave raid.wwn empty."
	}
	if msg != "" {
		// The fatal error set below makes the HetznerBareMetalMachine controller remediate the CAPI
		// Machine, and CAPI then deletes it. Another HetznerBareMetalMachine (with the same swraid
		// setting) will not take the same host anymore, because the rootDeviceHints don't fit.
		s.scope.Info(msg)
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.RootDeviceHintsValidatedV1Beta1Condition,
			infrav1.ValidationFailedV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostRootDeviceHintsValidatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostRootDeviceHintsValidationFailedReason,
			Message: msg,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"RootDeviceHintsInvalid",
			msg,
		)
		s.scope.SetHostError(infrav1.ErrorTypeFatal, msg)
		return actionStop{}
	}

	deprecatedv1beta1conditions.MarkTrue(s.scope.HetznerBareMetalHost, infrav1.RootDeviceHintsValidatedV1Beta1Condition)
	conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
		Type:   infrav1.HetznerBareMetalHostRootDeviceHintsValidatedCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.HetznerBareMetalHostRootDeviceHintsValidatedReason,
	})
	s.scope.HetznerBareMetalHost.ClearError()
	return actionComplete{}
}

func validateRootDeviceWwnsAreSubsetOfExistingWwns(rootDeviceHints *infrav1.RootDeviceHints, storageDevices []infrav1.Storage) error {
	knownWWNs := make([]string, 0, len(storageDevices))
	for _, sd := range storageDevices {
		knownWWNs = append(knownWWNs, sd.WWN)
	}

	for _, wwn := range rootDeviceHints.ListOfWWN() {
		if slices.Contains(knownWWNs, wwn) {
			continue
		}
		return fmt.Errorf("%w for root device hint %q. Known WWNs: %v", errMissingStorageDevice, wwn, knownWWNs)
	}
	return nil
}

func getHardwareDetails(ctx context.Context, sshClient sshclient.Client) (infrav1.HardwareDetails, error) {
	mebiBytes, err := obtainHardwareDetailsRAM(ctx, sshClient)
	if err != nil {
		return infrav1.HardwareDetails{}, fmt.Errorf("failed to obtain hardware details RAM: %w", err)
	}

	nics, err := obtainHardwareDetailsNics(ctx, sshClient)
	if err != nil {
		return infrav1.HardwareDetails{}, fmt.Errorf("failed to obtain hardware details Nics: %w", err)
	}

	storage, err := obtainHardwareDetailsStorage(ctx, sshClient)
	if err != nil {
		return infrav1.HardwareDetails{}, fmt.Errorf("failed to obtain hardware details storage: %w", err)
	}

	// remove names of storage devices because they might change
	for i := range storage {
		storage[i].Name = ""
	}

	cpu, err := obtainHardwareDetailsCPU(ctx, sshClient)
	if err != nil {
		return infrav1.HardwareDetails{}, fmt.Errorf("failed to obtain hardware details CPU: %w", err)
	}

	return infrav1.HardwareDetails{
		RAMGB:   int32(mebiBytes / gbToMebiBytes), //nolint:gosec // the RAM of a server in GB is far below the int32 limit
		NIC:     nics,
		Storage: storage,
		CPU:     cpu,
	}, nil
}

func (s *Service) analyzeSSHOutputRegistering(out sshclient.Output) (isSSHTimeoutError, isConnectionRefused bool, reterr error) {
	if out.Err != nil {
		return s.analyzeSSHErrorRegistering(out.Err)
	}

	// check stderr
	if out.StdErr != "" {
		// This is an unexpected error
		return false, false, fmt.Errorf("%w: StdErr: %s", errSSHGetHostname, out.StdErr)
	}

	if trimLineBreak(out.StdOut) == "" {
		// Hostname should not be empty. This is unexpected.
		return false, false, errEmptyHostName
	}

	// wrong hostname
	return false, false, nil
}

func (s *Service) analyzeSSHErrorRegistering(sshErr error) (isSSHTimeoutError, isConnectionRefused bool, reterr error) {
	switch {
	case sshclient.IsTimeoutError(sshErr):
		isSSHTimeoutError = true
	case sshclient.IsAuthenticationFailedError(sshErr):
		// check if the reboot triggered
		rebootTriggered, err := s.rebootTriggered()
		if err != nil {
			return false, false, fmt.Errorf("failed to check whether reboot triggered: %w", err)
		}

		if !rebootTriggered {
			return false, false, nil
		}
		reterr = fmt.Errorf("wrong ssh key: %w", sshErr)
	case sshclient.IsConnectionRefusedError(sshErr):
		isConnectionRefused = true

	default:
		reterr = fmt.Errorf("unhandled ssh error while getting hostname: %w", sshErr)
	}
	return isSSHTimeoutError, isConnectionRefused, reterr
}

func (s *Service) rebootTriggered() (bool, error) {
	rescue, err := s.scope.RobotClient.GetBootRescue(int(s.scope.HetznerBareMetalHost.Spec.ServerID))
	if err != nil {
		s.handleRobotRateLimitExceeded(err, "GetBootRescue")
		return false, fmt.Errorf("failed to get boot rescue: %w", err)
	}
	return !rescue.Active, nil
}

func obtainHardwareDetailsRAM(ctx context.Context, sshClient sshclient.Client) (int, error) {
	out := sshClient.GetHardwareDetailsRAM(ctx)
	if err := handleSSHError(out); err != nil {
		return 0, err
	}
	stdOut := trimLineBreak(out.StdOut)
	if stdOut == "" {
		return 0, sshclient.ErrEmptyStdOut
	}

	kibiBytes, err := strconv.Atoi(stdOut)
	if err != nil {
		return 0, fmt.Errorf("failed to parse ssh output to memory int. StdOut %s: %w", stdOut, err)
	}
	mebiBytes := kibiBytes / kikiToMebiBytes

	return mebiBytes, nil
}

func obtainHardwareDetailsNics(ctx context.Context, sshClient sshclient.Client) ([]infrav1.NIC, error) {
	type originalNic struct {
		Name      string `json:"name,omitempty"`
		Model     string `json:"model,omitempty"`
		MAC       string `json:"mac,omitempty"`
		IP        string `json:"ip,omitempty"`
		SpeedMbps string `json:"speedMbps,omitempty"`
	}

	out := sshClient.GetHardwareDetailsNics(ctx)
	if err := handleSSHError(out); err != nil {
		return nil, err
	}
	stdOut := trimLineBreak(out.StdOut)
	if stdOut == "" {
		return nil, sshclient.ErrEmptyStdOut
	}

	stringArray := strings.Split(stdOut, "\n")
	nicsArray := make([]infrav1.NIC, 0, len(stringArray))

	ipFound := false
	for _, str := range stringArray {
		validJSONString := validJSONFromSSHOutput(str)

		var nic originalNic
		if err := json.Unmarshal([]byte(validJSONString), &nic); err != nil {
			return nil, fmt.Errorf("failed to unmarshal %v. Original ssh output %s: %w", validJSONString, stdOut, err)
		}

		// speedMbps can be empty
		if nic.SpeedMbps == "" {
			nic.SpeedMbps = "0"
		}
		speedMbps, err := strconv.Atoi(nic.SpeedMbps)
		if err != nil {
			return nil, fmt.Errorf("failed to parse int from string %s: %w", nic.SpeedMbps, err)
		}

		nicsArray = append(nicsArray, infrav1.NIC{
			Name:      nic.Name,
			Model:     nic.Model,
			MAC:       nic.MAC,
			IP:        nic.IP,
			SpeedMbps: int32(speedMbps), //nolint:gosec // a NIC speed in Mbps is far below the int32 limit
		})

		if nic.IP != "" {
			ipFound = true
		}
	}
	// if no IP was found, we return an error
	// See nodeAddresses()
	if !ipFound {
		return nil, fmt.Errorf("no IP found in NICs: %+v", nicsArray)
	}

	return nicsArray, nil
}

func obtainHardwareDetailsStorage(ctx context.Context, sshClient sshclient.Client) ([]infrav1.Storage, error) {
	type originalStorage struct {
		Name         string `json:"name,omitempty"`
		Type         string `json:"type,omitempty"`
		FsType       string `json:"fsType,omitempty"`
		Label        string `json:"label,omitempty"`
		SizeBytes    string `json:"size,omitempty"`
		Vendor       string `json:"vendor,omitempty"`
		Model        string `json:"model,omitempty"`
		SerialNumber string `json:"serial,omitempty"`
		WWN          string `json:"wwn,omitempty"`
		HCTL         string `json:"hctl,omitempty"`
		Rota         string `json:"rota,omitempty"`
	}

	out := sshClient.GetHardwareDetailsStorage(ctx)
	if err := handleSSHError(out); err != nil {
		return nil, err
	}
	stdOut := trimLineBreak(out.StdOut)
	if stdOut == "" {
		return nil, sshclient.ErrEmptyStdOut
	}

	stringArray := strings.Split(stdOut, "\n")
	storageArray := make([]infrav1.Storage, 0, len(stringArray))

	for _, str := range stringArray {
		validJSONString := validJSONFromSSHOutput(str)

		var storage originalStorage
		if err := json.Unmarshal([]byte(validJSONString), &storage); err != nil {
			return nil, fmt.Errorf("failed to unmarshal %v. Original ssh output %s: %w", validJSONString, stdOut, err)
		}
		sizeBytes, err := strconv.Atoi(storage.SizeBytes)
		if err != nil {
			return nil, fmt.Errorf("failed to parse int from string %s: %w", storage.SizeBytes, err)
		}

		var rota bool
		switch storage.Rota {
		case "1":
			rota = true
		case "0":
			rota = false
		default:
			return nil, fmt.Errorf("%w: Got %s. Expect either 1 or 0", errUnknownRota, storage.Rota)
		}

		sizeGB := sizeBytes / gbToBytes
		capacityGB := infrav1.Capacity(sizeGB)

		if storage.Type == "disk" {
			storageArray = append(storageArray, infrav1.Storage{
				Name:         storage.Name,
				SizeBytes:    infrav1.Capacity(sizeBytes),
				SizeGB:       capacityGB,
				Vendor:       strings.TrimSpace(storage.Vendor),
				Model:        storage.Model,
				SerialNumber: storage.SerialNumber,
				WWN:          storage.WWN,
				HCTL:         storage.HCTL,
				Rota:         ptr.To(rota),
			})
		}
	}

	return storageArray, nil
}

func obtainHardwareDetailsCPU(ctx context.Context, sshClient sshclient.Client) (cpu infrav1.CPU, err error) {
	cpu.Arch, err = getCPUArch(ctx, sshClient)
	if err != nil {
		return infrav1.CPU{}, fmt.Errorf("failed to get CPU arch: %w", err)
	}

	cpu.Model, err = getCPUModel(ctx, sshClient)
	if err != nil {
		return infrav1.CPU{}, fmt.Errorf("failed to get CPU model: %w", err)
	}

	cpu.ClockGigahertz, err = getCPUClockGigahertz(ctx, sshClient)
	if err != nil {
		return infrav1.CPU{}, fmt.Errorf("failed to get CPU clock speed: %w", err)
	}

	cpu.Threads, err = getCPUThreads(ctx, sshClient)
	if err != nil {
		return infrav1.CPU{}, fmt.Errorf("failed to get CPU threads: %w", err)
	}

	return cpu, nil
}

func getCPUArch(ctx context.Context, sshClient sshclient.Client) (string, error) {
	out := sshClient.GetHardwareDetailsCPUArch(ctx)
	if err := handleSSHError(out); err != nil {
		return "", err
	}

	stdOut, err := validateStdOut(out.StdOut)
	if err != nil {
		return "", fmt.Errorf(errMsgInvalidSSHStdOut, err)
	}

	return stdOut, nil
}

func getCPUModel(ctx context.Context, sshClient sshclient.Client) (string, error) {
	out := sshClient.GetHardwareDetailsCPUModel(ctx)
	if err := handleSSHError(out); err != nil {
		return "", err
	}

	stdOut, err := validateStdOut(out.StdOut)
	if err != nil {
		return "", fmt.Errorf(errMsgInvalidSSHStdOut, err)
	}
	return stdOut, nil
}

func getCPUClockGigahertz(ctx context.Context, sshClient sshclient.Client) (infrav1.ClockSpeed, error) {
	out := sshClient.GetHardwareDetailsCPUClockGigahertz(ctx)
	if err := handleSSHError(out); err != nil {
		return infrav1.ClockSpeed(""), err
	}

	stdOut, err := validateStdOut(out.StdOut)
	if err != nil {
		return infrav1.ClockSpeed(""), fmt.Errorf(errMsgInvalidSSHStdOut, err)
	}

	return infrav1.ClockSpeed(stdOut), nil
}

func getCPUThreads(ctx context.Context, sshClient sshclient.Client) (int32, error) {
	out := sshClient.GetHardwareDetailsCPUThreads(ctx)
	if err := handleSSHError(out); err != nil {
		return 0, err
	}

	stdOut, err := validateStdOut(out.StdOut)
	if err != nil {
		return 0, fmt.Errorf(errMsgInvalidSSHStdOut, err)
	}

	threads, err := strconv.ParseInt(stdOut, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("failed to parse string to int. Stdout %s: %w", stdOut, err)
	}

	return int32(threads), nil
}

func handleSSHError(out sshclient.Output) error {
	if out.Err != nil {
		return fmt.Errorf("failed to perform ssh command: stdout %q. stderr %q. %w", out.StdOut, out.StdErr, out.Err)
	}
	if out.StdErr != "" {
		return fmt.Errorf("%w: StdErr: %s", errSSHStderr, out.StdErr)
	}
	return nil
}

func validateStdOut(stdOut string) (string, error) {
	stdOut = trimLineBreak(stdOut)
	if stdOut == "" {
		return "", sshclient.ErrEmptyStdOut
	}
	return stdOut, nil
}

// previous: Registering
// next: ImageInstalling
func (s *Service) actionPreProvisioning(ctx context.Context) actionResult {
	markProvisionPending(s.scope.HetznerBareMetalHost, infrav1.StatePreProvisioning)

	// Ensure os ssh secret
	sshKey, actResult := s.ensureSSHKey(s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef, s.scope.OSSSHSecret)
	if _, isComplete := actResult.(actionComplete); !isComplete {
		return actResult
	}
	s.scope.HetznerBareMetalHost.Status.SSHStatus.OSKey = sshKey

	if s.scope.PreProvisionCommand == "" {
		return actionComplete{}
	}

	rescueSecretRef := ptr.Deref(s.scope.HetznerCluster.Spec.SSHKeys.RescueSecretRef, infrav1.SSHSecretRef{})
	creds := sshclient.CredentialsFromSecret(s.scope.RescueSSHSecret, rescueSecretRef.Key.Name, rescueSecretRef.Key.PublicKey, rescueSecretRef.Key.PrivateKey)
	in := sshclient.Input{
		PrivateKey: creds.PrivateKey,
		Port:       rescuePort,
		IP:         s.scope.HetznerBareMetalHost.Status.GetIPAddress(),
	}
	sshClient := s.scope.SSHClientFactory.NewClient(in)

	out := sshClient.GetHostName(ctx)
	if out.Err != nil || out.StdErr != "" {
		ctrl.LoggerFrom(ctx).Info("pre-provision: rescue system not reachable. Will try again",
			"sshOutput", out.String())
		return actionContinue{delay: 10 * time.Second}
	}

	hostName := trimLineBreak(out.StdOut)
	if hostName != rescue {
		// This is unexpected. We should be in rescue mode.
		msg := fmt.Sprintf("expected rescue system, but found different hostname %q", hostName)
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"PreProvisioningFailed",
			msg,
		)
		ctrl.LoggerFrom(ctx).Error(errors.New("PreProvisioningFailed"), msg)
		s.setHostError(infrav1.ErrorTypePermanent, msg)
		return actionStop{}
	}

	exitStatus, output, err := sshClient.ExecutePreProvisionCommand(ctx, s.scope.PreProvisionCommand)
	if err != nil {
		return actionError{err: fmt.Errorf("failed to execute pre-provision command: %w", err)}
	}

	if exitStatus != 0 {
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"PreProvisionCommandFailed",
			"%s: %s",
			filepath.Base(s.scope.PreProvisionCommand),
			output,
		)
		s.setHostError(infrav1.ErrorTypePermanent, output)
		return actionStop{}
	}

	s.scope.EventRecorder.Eventf(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"PreProvisionCommandSucceeded",
		"%s: %s",
		filepath.Base(s.scope.PreProvisionCommand),
		output,
	)

	return actionComplete{}
}

// previous: PreProvisioning
// next: EnsureProvisioned
func (s *Service) actionImageInstalling(ctx context.Context) actionResult {
	markProvisionPending(s.scope.HetznerBareMetalHost, infrav1.StateImageInstalling)

	rescueSecretRef := ptr.Deref(s.scope.HetznerCluster.Spec.SSHKeys.RescueSecretRef, infrav1.SSHSecretRef{})
	creds := sshclient.CredentialsFromSecret(s.scope.RescueSSHSecret, rescueSecretRef.Key.Name, rescueSecretRef.Key.PublicKey, rescueSecretRef.Key.PrivateKey)
	in := sshclient.Input{
		PrivateKey: creds.PrivateKey,
		Port:       rescuePort,
		IP:         s.scope.HetznerBareMetalHost.Status.GetIPAddress(),
	}
	sshClient := s.scope.SSHClientFactory.NewClient(in)

	out := sshClient.GetHostName(ctx)
	if out.Err != nil || out.StdErr != "" {
		ctrl.LoggerFrom(ctx).Info("image-installing: rescue system not reachable. Will try again",
			"sshOutput", out.String())
		return actionContinue{delay: 10 * time.Second}
	}

	hostName := trimLineBreak(out.StdOut)
	realHostName := s.scope.Hostname()
	if hostName != rescue && hostName != realHostName {
		// During InstallImage the hostname changes from "rescue" to the realHostName.
		// If it is not one of these two, then this is unexpected.
		// This is unexpected. We should be in rescue mode.
		msg := fmt.Sprintf("expected rescue system (%q or %q), but found different hostname %q",
			rescue, realHostName, hostName)
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"ImageInstallingFailed",
			msg,
		)
		ctrl.LoggerFrom(ctx).Error(errors.New("ImageInstallingFailed"), msg)
		s.setHostError(infrav1.ErrorTypePermanent, msg)
		return actionStop{}
	}

	// A HetznerBareMetalMachine sets exactly one of customProvisioner or installImage. When
	// customProvisioner is set, provision with the custom command instead of installimage.
	if s.scope.HetznerBareMetalMachine.Spec.CustomProvisioner.IsDefined() {
		return s.actionImageInstallingCustomProvisioner(ctx, sshClient)
	}
	state, err := sshClient.GetInstallImageState(ctx)
	if err != nil {
		return actionError{err: fmt.Errorf("failed to get state of installimage processes: %w", err)}
	}

	switch state {
	case sshclient.InstallImageStateRunning:
		s.scope.Info("installimage is still running. Checking again in some seconds.")
		return actionContinue{delay: 10 * time.Second}
	case sshclient.InstallImageStateFinished:
		s.scope.Info("installimage is finished.")
		return s.actionImageInstallingFinished(ctx, sshClient)
	case sshclient.InstallImageStateNotStartedYet:
		s.scope.Info("installimage is not started yet. Starting it now")
		return s.actionImageInstallingStartBackgroundProcess(ctx, sshClient)
	default:
		panic(fmt.Sprintf("Unknown InstallImageState %+v", state))
	}
}

func (s *Service) actionImageInstallingCustomProvisioner(ctx context.Context, sshClient sshclient.Client) actionResult {
	host := s.scope.HetznerBareMetalHost

	state, logFile, err := sshClient.StateOfCustomProvisioner(ctx)
	if err != nil {
		return actionError{err: fmt.Errorf("StateOfCustomProvisioner failed: %w", err)}
	}

	var duration time.Duration
	if host.Status.OngoingReboot.IsDefined() {
		duration = time.Since(host.Status.OngoingReboot.TriggeredAt.Time)
	}

	// Please keep the number (20) in sync with the docstring of CustomProvisioner.URL.
	if duration > 20*time.Minute {
		// timeout. Something has failed.
		msg := fmt.Sprintf("custom provisioner timed out after %s. Deleting machine",
			duration.Round(time.Second).String())
		s.scope.Error(nil, msg, "logFile", logFile)
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"CustomProvisionerTimedOut",
			msg,
		)

		deprecatedv1beta1conditions.MarkFalse(host, infrav1.ProvisionSucceededV1Beta1Condition,
			"CustomProvisionerTimedOut", clusterv1.ConditionSeverityWarning,
			"%s", msg)
		conditions.Set(host, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "CustomProvisionerTimeoutReached",
			Message: msg,
		})
		s.scope.SetHostError(infrav1.ErrorTypeFatal, msg)
		return actionStop{}
	}

	switch state {
	case sshclient.CustomProvisionerStateRunning:
		outputJSON, err := sshClient.ReadOutputJSON(ctx)
		if err != nil {
			s.scope.Error(err, "failed to read output.json")
			return actionContinue{delay: 10 * time.Second}
		}
		msg := "custom provisioner running"

		// If outputJSON is empty, the custom provisioner is still running and output.json was
		// either not created yet, or the command does not create it at all.
		if outputJSON != "" {
			output, err := customprovisioner.Parse(outputJSON)
			if err != nil {
				s.scope.Error(err, "failed to parse custom provisioner output")
				return actionContinue{delay: 10 * time.Second}
			}

			if output.Message != "" {
				msg = output.Message
			}
		}

		deprecatedv1beta1conditions.MarkFalse(host, infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.StillProvisioningV1Beta1Reason, clusterv1.ConditionSeverityInfo, "%s", msg)
		conditions.Set(host, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostProvisioningReason,
			Message: msg,
		})
		return actionContinue{delay: 10 * time.Second}

	case sshclient.CustomProvisionerStateFinishedSuccessfully:
		// IMAGE_URL_DONE was found in the stdout.
		outputJSON, err := sshClient.ReadOutputJSON(ctx)
		if err != nil {
			s.scope.Error(err, "failed to read output.json")
			return actionContinue{delay: 10 * time.Second}
		}

		actResult := s.setServerNameAfterInstall()
		if _, isContinue := actResult.(actionContinue); isContinue {
			// Robot did not answer in time. We log the output below only after Robot answered, because
			// otherwise we would log it again on every retry.
			return actResult
		}

		s.scope.Info("CustomProvisionerOutput", "logFile", logFile)
		s.scope.Info("CustomProvisionerOutputJSON", "outputJSON", outputJSON)

		if _, isComplete := actResult.(actionComplete); !isComplete {
			return actResult
		}

		// Reboot via SSH
		if err := sshClient.Reboot(ctx).Err; err != nil {
			err = fmt.Errorf("failed to reboot server (after install-image): %w", err)
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"RebootFailed",
				err.Error(),
			)
			return actionError{err: err}
		}

		msg := "machine image and cloud-init data got installed (via custom provisioner)"
		s.createSSHRebootEvent(ctx, s.scope.HetznerBareMetalHost, msg)

		// clear potential errors, then record the reboot we just sent
		s.scope.HetznerBareMetalHost.ClearError()
		setOngoingReboot(s.scope.HetznerBareMetalHost, infrav1.RebootTypeSSH, msg)
		return actionComplete{}

	case sshclient.CustomProvisionerStateFailed:
		s.scope.Error(nil, "custom provisioner failed", "logFile", logFile)

		outputJSON, err := sshClient.ReadOutputJSON(ctx)
		if err != nil {
			s.scope.Error(err, "failed to read output.json")
			return actionContinue{delay: 10 * time.Second}
		}

		msg := "custom provisioner failed"
		if outputJSON != "" {
			output, err := customprovisioner.Parse(outputJSON)
			if err != nil {
				s.scope.Error(err, "failed to parse output.json", "outputJSON", outputJSON)
				return actionError{err: fmt.Errorf("failed to parse: %w", err)}
			}
			s.scope.Error(nil, "CustomProvisionerOutputJSON", "outputJSON", outputJSON)
			if output.Message != "" {
				msg = output.Message
			}
		}
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"CustomProvisionerFailed",
			msg,
		)
		deprecatedv1beta1conditions.MarkFalse(host, infrav1.ProvisionSucceededV1Beta1Condition,
			"CustomProvisionerFailed", clusterv1.ConditionSeverityWarning,
			"%s", msg)
		conditions.Set(host, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "CustomProvisionerFailed",
			Message: msg,
		})
		s.scope.SetHostError(infrav1.ErrorTypeFatal, msg)
		return actionStop{}

	case sshclient.CustomProvisionerStateNotStarted:
		data, err := s.scope.GetRawBootstrapData(ctx)
		if err != nil {
			return actionError{err: fmt.Errorf("baremetal GetRawBootstrapData failed: %w", err)}
		}

		command := s.scope.HetznerBareMetalMachine.Spec.CustomProvisioner.Command

		commandPath, err := utils.ResolveCustomProvisionerCommandPath(baremetalCustomProvisionerDir, command)
		if err != nil {
			err = fmt.Errorf("custom provisioner command %q is invalid or not accessible by the controller pod: %w", command, err)
			s.scope.Error(err, "")
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"CustomProvisionerCommandNotAccessible",
				err.Error(),
			)

			deprecatedv1beta1conditions.MarkFalse(s.scope.HetznerBareMetalHost, infrav1.ProvisionSucceededV1Beta1Condition,
				"CustomProvisionerCommandNotAccessible",
				clusterv1.ConditionSeverityWarning,
				"%s", err.Error())
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  "CustomProvisionerCommandNotAccessible",
				Message: err.Error(),
			})
			return actionStop{}
		}

		// get device names from storage device
		var deviceNames []string
		switch s.scope.HetznerBareMetalMachine.Spec.CustomProvisioner.DeviceStringType {
		case infrav1.DeviceStringTypeWWN:
			// WWN examples: "eui.00253885910c8cec" or "0x500a07511bb48b25"
			deviceNames = s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.ListOfWWN()
			if len(deviceNames) == 0 {
				// this is not expected, because it is already validated.
				return actionError{err: fmt.Errorf("DeviceStringType is %q but no WWN is configured in rootDeviceHints", infrav1.DeviceStringTypeWWN)}
			}
		default:
			// Short device name examples: "sda", "sdb"
			// Get the information about storage devices again to have the latest names.
			// Device names can change during restart.
			storage, err := obtainHardwareDetailsStorage(ctx, sshClient)
			if err != nil {
				return actionError{err: fmt.Errorf("failed to obtain hardware details storage: %w", err)}
			}
			deviceNames = getDeviceNames(s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.ListOfWWN(), storage)
		}

		exitStatus, stdoutStderr, err := sshClient.StartCustomProvisioner(ctx, commandPath, s.scope.HetznerBareMetalMachine.Spec.CustomProvisioner.URL, data, s.scope.Hostname(), deviceNames)
		if err != nil {
			err := fmt.Errorf("StartCustomProvisioner failed (retrying): %w", err)
			// This could be a temporary network error. Retry.
			s.scope.Error(err, "",
				"customProvisionerCommand", command,
				"exitStatus", exitStatus,
				"stdoutStderr", stdoutStderr)
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"CustomProvisionerFailedToStart",
				err.Error(),
			)

			deprecatedv1beta1conditions.MarkFalse(s.scope.HetznerBareMetalHost, infrav1.ProvisionSucceededV1Beta1Condition,
				"CustomProvisionerFailedToStart",
				clusterv1.ConditionSeverityWarning,
				"%s", err.Error())
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  "CustomProvisionerFailedToStart",
				Message: err.Error(),
			})
			return actionError{err: err}
		}

		if exitStatus != 0 {
			msg := "StartCustomProvisioner failed with non-zero exit status. Deleting machine"
			s.scope.Error(nil, msg,
				"customProvisionerCommand", command,
				"exitStatus", exitStatus,
				"stdoutStderr", stdoutStderr)
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"CustomProvisionerFailedToStart",
				msg,
			)

			deprecatedv1beta1conditions.MarkFalse(s.scope.HetznerBareMetalHost, infrav1.ProvisionSucceededV1Beta1Condition,
				"CustomProvisionerFailedToStart",
				clusterv1.ConditionSeverityWarning,
				"%s", msg)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  "CustomProvisionerFailedToStart",
				Message: msg,
			})
			return actionContinue{delay: time.Minute}
		}

		deprecatedv1beta1conditions.MarkFalse(s.scope.HetznerBareMetalHost, infrav1.ProvisionSucceededV1Beta1Condition,
			"CustomProvisionerStarted",
			clusterv1.ConditionSeverityInfo,
			"custom provisioner started")
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  "CustomProvisionerStarted",
			Message: "custom provisioner started",
		})

		return actionContinue{delay: 55 * time.Second}

	default:
		return actionError{err: fmt.Errorf("unknown CustomProvisionerState: %q", state)}
	}
}

func (s *Service) actionImageInstallingStartBackgroundProcess(ctx context.Context, sshClient sshclient.Client) actionResult {
	// CheckDisk before accessing the disk
	info, err := sshClient.CheckDisk(ctx, s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.ListOfWWN())
	if err != nil {
		_, annotationOk := s.scope.HetznerBareMetalHost.Annotations[infrav1.IgnoreCheckDiskAnnotation]
		machineSkipsCheckDisk := ptr.Deref(s.scope.HetznerBareMetalMachine.Spec.SkipCheckDisk, false)
		if !annotationOk && !machineSkipsCheckDisk {
			// Neither the annotation nor the machine spec field is set. This is a permanent error.
			msg := fmt.Sprintf(
				"CheckDisk failed (permanent error): %s (set annotation %q on hbmh or skipCheckDisk on HetznerBareMetalMachine to skip)",
				err.Error(), infrav1.IgnoreCheckDiskAnnotation,
			)
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.ProvisionSucceededV1Beta1Condition,
				infrav1.CheckDiskFailedV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostCheckingDiskFailedReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				infrav1.HetznerBareMetalHostCheckingDiskFailedReason,
				msg,
			)
			s.setHostError(infrav1.ErrorTypePermanent, msg)
			return actionStop{}
		}
		// The annotation or machine spec field was set. Just create a warning and move on.
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			infrav1.HetznerBareMetalHostCheckingDiskFailedReason,
			"CheckDisk failed. Skipping because %q is set or skipCheckDisk is true on HetznerBareMetalMachine: %s",
			infrav1.IgnoreCheckDiskAnnotation,
			err.Error(),
		)
	} else {
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeNormal,
			"DiskHealthy",
			"Disk looks healthy: %s",
			info,
		)
	}

	// Call WipeDisk if the corresponding annotation is set.
	sliceOfWwns := strings.Fields(s.scope.HetznerBareMetalHost.Annotations[infrav1.WipeDiskAnnotation])
	if len(sliceOfWwns) > 0 {
		output, err := sshClient.WipeDisk(ctx, sliceOfWwns)
		if err != nil {
			var exitErr *ssh.ExitError
			if errors.As(err, &exitErr) || errors.Is(err, sshclient.ErrInvalidWWN) {
				// The script was executed, but an error occurred.
				// Do not retry. This needs manual intervention.
				msg := fmt.Sprintf("WipeDisk failed (permanent error): %s",
					err.Error())
				deprecatedv1beta1conditions.MarkFalse(
					s.scope.HetznerBareMetalHost,
					infrav1.ProvisionSucceededV1Beta1Condition,
					infrav1.WipeDiskFailedV1Beta1Reason,
					clusterv1.ConditionSeverityError,
					"%s",
					msg,
				)
				conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
					Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
					Status:  metav1.ConditionFalse,
					Reason:  infrav1.HetznerBareMetalHostWipingDiskFailedReason,
					Message: msg,
				})
				s.scope.EventRecorder.Event(
					s.scope.HetznerBareMetalHost,
					corev1.EventTypeWarning,
					infrav1.HetznerBareMetalHostWipingDiskFailedReason,
					msg,
				)
				s.setHostError(infrav1.ErrorTypePermanent, msg)
				return actionStop{}
			}
			// some other error happened. It is likely that the ssh connection failed.
			msg := fmt.Sprintf("WipeDisk failed (Will retry): %s",
				err.Error())
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.ProvisionSucceededV1Beta1Condition,
				infrav1.WipeDiskFailedV1Beta1Reason,
				clusterv1.ConditionSeverityWarning,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostWipingDiskFailedReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				infrav1.HetznerBareMetalHostWipingDiskFailedReason,
				msg,
			)
			return actionContinue{
				delay: 10 * time.Second,
			}
		}
		delete(s.scope.HetznerBareMetalHost.Annotations, infrav1.WipeDiskAnnotation)
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeNormal,
			"WipeDiskDone",
			"WipeDisk %v was done. Annotation %q was removed.\n%s",
			sliceOfWwns, infrav1.WipeDiskAnnotation, output,
		)
	}

	// If there is a Linux OS on an other disk, then the reboot after the provisioning
	// will likely fail, because the machine boots into the other operating system.
	// We want detect that early, and not start the provisioning process.
	out := sshClient.DetectLinuxOnAnotherDisk(ctx, s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.ListOfWWN())
	if out.Err != nil {
		var exitErr *ssh.ExitError
		if errors.As(out.Err, &exitErr) && exitErr.ExitStatus() > 0 {
			// The script detected Linux on an other disk. This is a permanent error.
			msg := fmt.Sprintf("DetectLinuxOnAnotherDisk failed (permanent error): %s. StdErr: %s (%s)",
				out.StdOut, out.StdErr, out.Err.Error())
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.ProvisionSucceededV1Beta1Condition,
				infrav1.LinuxOnOtherDiskFoundV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostLinuxOnOtherDiskFoundReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				infrav1.HetznerBareMetalHostLinuxOnOtherDiskFoundReason,
				msg,
			)
			s.setHostError(infrav1.ErrorTypePermanent, msg)
			return actionStop{}
		}

		// Some other error like connection timeout. Retry again later.
		// This often during provisioning.
		msg := fmt.Sprintf("will retry: %s. StdErr: %s (%s)",
			out.StdOut, out.StdErr, out.Err.Error())
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.SSHToRescueSystemFailedV1Beta1Reason,
			clusterv1.ConditionSeverityInfo,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostSSHToRescueSystemFailedReason,
			Message: msg,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			infrav1.HetznerBareMetalHostSSHToRescueSystemFailedReason,
			msg,
		)
		return actionContinue{
			delay: 10 * time.Second,
		}
	}
	s.scope.EventRecorder.Eventf(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"NoLinuxOnAnotherDisk",
		"OK, no Linux on another disk:\n%s\n\n%s",
		out.StdOut, out.StdErr,
	)

	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"InstallImagePreflightCheckSuccessful",
		"Rescue system reachable, disks look good.",
	)

	autoSetupInput, actionRes := s.createAutoSetupInput(ctx, sshClient)
	if actionRes != nil {
		return actionRes
	}

	autoSetup := buildAutoSetup(&s.scope.HetznerBareMetalMachine.Spec.InstallImage, autoSetupInput)

	out = sshClient.CreateAutoSetup(ctx, autoSetup)
	if out.Err != nil {
		return actionError{err: fmt.Errorf("failed to create autosetup: %q %q %w", out.StdOut, out.StdErr, out.Err)}
	}

	if out.StdErr != "" {
		return actionError{err: fmt.Errorf("failed to create autosetup: %q %q %w. Content: %s", out.StdOut, out.StdErr, out.Err, autoSetup)}
	}

	// create post install script
	postInstallScript := s.scope.HetznerBareMetalMachine.Spec.InstallImage.PostInstallScript

	if !strings.HasPrefix(postInstallScript, "#!/bin/bash") {
		postInstallScript = fmt.Sprintf("#!/bin/bash\n%s", postInstallScript)
	}

	cloudInitData, err := s.scope.GetRawBootstrapData(ctx)
	if err != nil {
		return actionError{err: fmt.Errorf("failed to get user data: %w", err)}
	}

	postInstallScript = fmt.Sprintf(`%s

# install cloud-init data

trap 'echo "ERROR: A command has failed. Exiting the script. Line was ($0:$LINENO): $(sed -n "${LINENO}p" "$0")"; exit 3' ERR
set -Eeuo pipefail

mkdir -p /var/lib/cloud/seed/nocloud-net

cat << 'EOF_POST_INSTALL_SCRIPT' > /var/lib/cloud/seed/nocloud-net/meta-data
local-hostname: %s
EOF_POST_INSTALL_SCRIPT

cat << 'EOF_POST_INSTALL_SCRIPT' > /var/lib/cloud/seed/nocloud-net/user-data
%s
EOF_POST_INSTALL_SCRIPT

echo %q
# end of install cloud-init data
`, postInstallScript, s.scope.Hostname(), cloudInitData, PostInstallScriptFinished)

	if err := handleSSHError(sshClient.CreatePostInstallScript(ctx, postInstallScript)); err != nil {
		return actionError{err: fmt.Errorf("failed to create post install script %s: %w", postInstallScript, err)}
	}

	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"InstallingMachineImageStarted",
		s.scope.HetznerBareMetalMachine.Spec.InstallImage.Image.String(),
	)

	out = sshClient.UntarTGZ(ctx)
	if out.Err != nil {
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"UntarInstallimageTgzFailed",
			"err: %s, stderr: %s",
			out.Err.Error(), out.StdErr,
		)
		return actionError{err: fmt.Errorf("UntarInstallimageTgzFailed: %w", out.Err)}
	}
	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"ExecuteInstallImageStarted",
		s.scope.HetznerBareMetalMachine.Spec.InstallImage.Image.String(),
	)

	// Execute install image
	out = sshClient.ExecuteInstallImage(ctx, postInstallScript != "")
	if out.Err != nil {
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"ExecuteInstallImageFailed",
			out.String(),
		)
		return actionError{err: fmt.Errorf("failed to execute installimage: %w", out.Err)}
	}
	s.scope.Info("ExecuteInstallImage started successfully", "out", out.String())
	return actionContinue{delay: 10 * time.Second}
}

func (s *Service) actionImageInstallingFinished(ctx context.Context, sshClient sshclient.Client) actionResult {
	output, err := sshClient.GetResultOfInstallImage(ctx)
	if err != nil {
		return actionError{
			err: fmt.Errorf("GetResultOfInstallImage failed: %w", err),
		}
	}
	if !strings.Contains(output, PostInstallScriptFinished) {
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"InstallImageNotSuccessful",
			output,
		)
		return actionError{err: fmt.Errorf("did not find marker %q in stdout. Installimage was not successful: %s",
			PostInstallScriptFinished, output)}
	}

	actResult := s.setServerNameAfterInstall()
	if _, isContinue := actResult.(actionContinue); isContinue {
		// Robot did not answer in time. We report the output below only after Robot answered, because
		// otherwise we would send the event again on every retry.
		return actResult
	}

	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"InstallImageOutput",
		output,
	)
	s.scope.Info("InstallImageOutput", "output", output)

	if _, isComplete := actResult.(actionComplete); !isComplete {
		return actResult
	}

	out := sshClient.Reboot(ctx)
	if err := handleSSHError(out); err != nil {
		err = fmt.Errorf("failed to reboot server (after install-image): %w", err)
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"RebootFailed",
			err.Error(),
		)
		return actionError{err: err}
	}
	msg := "machine image and cloud-init data got installed"
	s.createSSHRebootEvent(ctx, s.scope.HetznerBareMetalHost, msg)

	s.scope.Info("RebootAfterInstallimageSucceeded", "stdout", out.StdOut, "stderr", out.StdErr)

	// clear potential errors, then record the reboot we just sent
	s.scope.HetznerBareMetalHost.ClearError()
	setOngoingReboot(s.scope.HetznerBareMetalHost, infrav1.RebootTypeSSH, msg)
	return actionComplete{}
}

// setServerNameAfterInstall changes the name of the server in Robot after the image is installed. It
// returns actionContinue if Robot does not answer in time. The host then stays in image-installing and we
// change the name again later. An actionError would send the host back to preparing, and we would install
// the image a second time.
func (s *Service) setServerNameAfterInstall() actionResult {
	_, err := s.scope.RobotClient.SetBMServerName(int(s.scope.HetznerBareMetalHost.Spec.ServerID), s.scope.Hostname())
	if err == nil {
		return actionComplete{}
	}
	if sshclient.IsTimeoutError(err) {
		return s.handleRobotTimeout(err, "SetBMServerName")
	}
	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeWarning,
		"SetBMServerNameFailed",
		err.Error(),
	)
	s.handleRobotRateLimitExceeded(err, "SetBMServerName")
	return actionError{err: fmt.Errorf("failed to update name of host in robot API: %w", err)}
}

func (s *Service) createAutoSetupInput(ctx context.Context, sshClient sshclient.Client) (autoSetupInput, actionResult) {
	image := s.scope.HetznerBareMetalMachine.Spec.InstallImage.Image
	imagePath, needsDownload, errorMessage := image.GetDetails()
	if errorMessage != "" {
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.ImageSpecInvalidV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			errorMessage,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostImageSpecInvalidReason,
			Message: errorMessage,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			infrav1.HetznerBareMetalHostImageSpecInvalidReason,
			errorMessage,
		)
		return autoSetupInput{}, actionContinue{delay: time.Minute}
	}
	if needsDownload {
		// DownloadImage is a synchronous process. This means the controller waits until the
		// download is finished. Note: We should use StartCustomProvisioner(), similar to the handling
		// of the custom provisioner.
		out := sshClient.DownloadImage(ctx, imagePath, image.URL)
		if err := handleSSHError(out); err != nil {
			err := fmt.Errorf("failed to download image: %s %s %w", out.StdOut, out.StdErr, err)
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.ProvisionSucceededV1Beta1Condition,
				infrav1.ImageDownloadFailedV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"%s",
				err.Error(),
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostDownloadingImageFailedReason,
				Message: err.Error(),
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				infrav1.HetznerBareMetalHostDownloadingImageFailedReason,
				err.Error(),
			)
			return autoSetupInput{}, actionError{err: err}
		}
	}

	// get the information about storage devices again to have the latest names which are then taken for installimage
	// Device names can change during restart.
	storage, err := obtainHardwareDetailsStorage(ctx, sshClient)
	if err != nil {
		return autoSetupInput{}, actionError{err: fmt.Errorf("failed to obtain hardware details storage: %w", err)}
	}

	// get device names from storage device
	deviceNames := getDeviceNames(s.scope.HetznerBareMetalHost.Spec.RootDeviceHints.ListOfWWN(), storage)

	// we need at least one storage device
	if len(deviceNames) == 0 {
		msg := "no suitable storage device found"
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.ProvisionSucceededV1Beta1Condition,
			infrav1.NoStorageDeviceFoundV1Beta1Reason,
			clusterv1.ConditionSeverityError,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostNoStorageDeviceFoundReason,
			Message: msg,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			infrav1.HetznerBareMetalHostNoStorageDeviceFoundReason,
			msg,
		)
		return autoSetupInput{}, actionContinue{delay: time.Minute}
	}

	// Create autosetup file
	return autoSetupInput{
		osDevices: deviceNames,
		hostName:  s.scope.Hostname(),
		image:     imagePath,
	}, nil
}

func getDeviceNames(wwn []string, storageDevices []infrav1.Storage) []string {
	deviceNames := make([]string, 0, len(storageDevices))
	for _, device := range storageDevices {
		if utils.StringInList(wwn, device.WWN) {
			deviceNames = append(deviceNames, device.Name)
		}
	}
	return deviceNames
}

func analyzeSSHOutputInstallImage(ctx context.Context, out sshclient.Output, sshClient sshclient.Client, port int) (isTimeout, isConnectionRefused bool, reterr error) {
	// check err
	if out.Err != nil {
		switch {
		case sshclient.IsTimeoutError(out.Err):
			isTimeout = true
			return isTimeout, false, nil
		case sshclient.IsAuthenticationFailedError(out.Err):
			if err := handleAuthenticationFailed(ctx, sshClient, port); err != nil {
				return false, false, fmt.Errorf("original ssh error: %w. err: %w", out.Err, err)
			}
			return false, false, nil
		case sshclient.IsConnectionRefusedError(out.Err):
			return false, verifyConnectionRefused(ctx, sshClient, port), nil
		}

		return false, false, fmt.Errorf("unhandled ssh error while getting hostname: %w", out.Err)
	}

	// check stderr
	if out.StdErr != "" {
		// This is an unexpected error
		return false, false, fmt.Errorf("%w: StdErr: %s", errSSHGetHostname, out.StdErr)
	}

	// check stdout
	hostname := trimLineBreak(out.StdOut)
	switch hostname {
	case "":
		// Hostname should not be empty. This is unexpected.
		return false, false, errEmptyHostName
	case rescue: // We are in wrong boot, nothing has to be done to trigger reboot
		return false, false, nil
	}

	// We are in the case that hostName != rescue && StdOut != hostName
	// This is unexpected
	return false, false, fmt.Errorf("%w: %s", errUnexpectedHostName, hostname)
}

func handleAuthenticationFailed(ctx context.Context, sshClient sshclient.Client, port int) error {
	// Check whether we are in the wrong system in the case that rescue and os system might be running on the same port.
	if port == rescuePort {
		if sshClient.GetHostName(ctx).Err == nil {
			// We are in the wrong system, so return false, false, nil
			return nil
		}
	}
	return errWrongSSHKey
}

func verifyConnectionRefused(ctx context.Context, sshClient sshclient.Client, port int) bool {
	// Check whether we are in the wrong system in the case that rescue and os system might be running on the same port.
	if port != rescuePort {
		// Check whether we are in the wrong system
		if sshClient.GetHostName(ctx).Err == nil {
			// We are in the wrong system - this error is not temporary
			return false
		}
	}
	return true
}

// prev: ImageInstalling
// next: Provisioned
func (s *Service) actionEnsureProvisioned(ctx context.Context) (ar actionResult) {
	// Do nothing for a host with a fatal or permanent error, because its CAPI Machine gets replaced.
	// Running this step again would send new reboots and replace the ProvisionSucceeded reason that
	// tells the user why the host failed.
	if s.scope.HetznerBareMetalHost.Status.HasFatalError() {
		return actionStop{}
	}

	markProvisionPending(s.scope.HetznerBareMetalHost, infrav1.StateEnsureProvisioned)

	if !s.scope.SSHAfterInstallImageEnabled() {
		// SSH after installimage is disabled for this machine, so we skip the verification phase.
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeNormal,
			"ServerProvisioned",
			"server successfully provisioned ('ensure-provisioned' was skipped)",
		)
		deprecatedv1beta1conditions.MarkTrue(s.scope.HetznerBareMetalHost, infrav1.ProvisionSucceededV1Beta1Condition)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:   infrav1.HetznerBareMetalHostProvisionSucceededCondition,
			Status: metav1.ConditionTrue,
			Reason: infrav1.HetznerBareMetalHostProvisionSucceededReason,
		})
		s.scope.HetznerBareMetalHost.ClearError()
		s.scope.HetznerBareMetalHost.Status.OngoingReboot = infrav1.OngoingReboot{}
		return actionComplete{}
	}

	// ssh cannot reach the server while it is off after power_long. Turn it on first.
	if s.scope.HetznerBareMetalHost.Status.OngoingReboot.Type == infrav1.RebootTypePowerLong {
		return s.continuePowerCycle(ctx, false)
	}

	sshClient := s.scope.SSHClientFactory.NewClient(sshclient.Input{
		PrivateKey: sshclient.CredentialsFromSecret(s.scope.OSSSHSecret, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.Name, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PublicKey, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PrivateKey).PrivateKey,
		Port:       int(ptr.Deref(s.scope.HetznerBareMetalMachine.Spec.SSHSpec.PortAfterInstallImage, infrav1.DefaultPortAfterInstallImage)),
		IP:         s.scope.HetznerBareMetalHost.Status.GetIPAddress(),
	})

	// Check hostname with sshClient
	wantHostName := s.scope.Hostname()

	out := sshClient.GetHostName(ctx)
	hostname := trimLineBreak(out.StdOut)
	if hostname != wantHostName {
		// give the reboot some time until it takes effect
		if s.hasJustRebooted() {
			s.scope.Info("ensureProvisioned: hasJustRebooted. Retrying...", "hostname", hostname)
			markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
				infrav1.StateEnsureProvisioned, "host has just rebooted")
			return actionContinue{delay: 2 * time.Second}
		}

		isTimeout, isSSHConnectionRefusedError, err := analyzeSSHOutputProvisioned(out)
		if err != nil {
			if errors.Is(err, errUnexpectedHostName) {
				// One possible reason: The machine gets used by a second wl-cluster.
				s.scope.EventRecorder.Eventf(
					s.scope.HetznerBareMetalHost,
					corev1.EventTypeWarning,
					"UnexpectedHostName",
					"EnsureProvision: wanted %q. %s",
					wantHostName, err.Error(),
				)
			}
			markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
				infrav1.StateEnsureProvisioned, err.Error())
			return actionError{err: fmt.Errorf("failed to handle incomplete boot - actionEnsureProvisioned: %w", err)}
		}

		failed, err := s.handleIncompleteBoot(ctx, false, isTimeout, isSSHConnectionRefusedError)
		if failed {
			msg := "reboot handling failed"
			if err != nil {
				msg = err.Error()
			}
			s.scope.SetHostError(infrav1.ErrorTypeFatal, msg)
			return actionStop{}
		}
		if err != nil {
			markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
				infrav1.StateEnsureProvisioned, err.Error())
			return actionError{err: fmt.Errorf(errMsgFailedHandlingIncompleteBoot, err)}
		}
		markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
			infrav1.StateEnsureProvisioned, "will retry")
		return actionContinue{delay: 10 * time.Second}
	}

	// from now on we know that the machine is reachable and
	// is no longer in the rescue system.

	clearOngoingReboot(s.scope.HetznerBareMetalHost)

	createEventWithCloudInitOutput := func(ar actionResult) actionResult {
		// Create an Event which contains the cloud-init-output.
		var err error
		switch v := ar.(type) {
		case actionContinue:
			// Do not create and event containing the output, wait until finished.
			return ar
		case actionComplete:
			err = nil
		case actionError:
			err = v.err
		default:
			s.scope.Info("Unhandled type of actionResult",
				"actionResult", ar)
		}
		out := sshClient.GetCloudInitOutput(ctx)
		exitStatus, exitError := out.ExitStatus()
		if exitError != nil {
			err = fmt.Errorf("failed to get cloud init output (ssh connection failed): %w", errors.Join(exitError, err))
			markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
				infrav1.StateEnsureProvisioned, err.Error())
			return actionError{err: err}
		}
		if exitStatus != 0 || out.StdErr != "" {
			err = errors.Join(err, fmt.Errorf("failed to get cloud init output (ssh connection worked): %s",
				out.String()))
			s.scope.EventRecorder.Eventf(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"GetCloudInitOutputFailed",
				"GetCloudInitOutput failed to get /var/log/cloud-init-output.log: %s",
				err,
			)
			err = fmt.Errorf("failed to get cloud init output: %w", err)
			markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
				infrav1.StateEnsureProvisioned, err.Error())
			return actionError{err: err}
		}

		s.scope.EventRecorder.Eventf(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeNormal,
			"CloudInitOutput",
			"cloud init output:\n%s",
			out.StdOut,
		)
		return ar
	}

	// Check the status of cloud init
	actResult, msg := s.checkCloudInitStatus(ctx, sshClient)
	if _, complete := actResult.(actionComplete); !complete {
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeNormal,
			"CloudInitStillRunning",
			msg,
		)
		markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
			infrav1.StateEnsureProvisioned, "cloud-init is still running")
		return createEventWithCloudInitOutput(actResult)
	}

	actResult = s.handleCloudInitNotStarted(ctx)
	if _, complete := actResult.(actionComplete); !complete {
		s.scope.Info("ensureProvisioned: handleCloudInitNotStarted", "actResult", actResult)
		markProvisionPendingWithInfo(s.scope.HetznerBareMetalHost,
			infrav1.StateEnsureProvisioned, "cloud-init has not started yet")
		return createEventWithCloudInitOutput(actResult)
	}

	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeNormal,
		"ServerProvisioned",
		"server successfully provisioned",
	)
	deprecatedv1beta1conditions.MarkTrue(s.scope.HetznerBareMetalHost, infrav1.ProvisionSucceededV1Beta1Condition)
	conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
		Type:   infrav1.HetznerBareMetalHostProvisionSucceededCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.HetznerBareMetalHostProvisionSucceededReason,
	})
	s.scope.HetznerBareMetalHost.ClearError()
	return createEventWithCloudInitOutput(actionComplete{})
}

func (s *Service) checkCloudInitStatus(ctx context.Context, sshClient sshclient.Client) (actionResult, string) {
	out := sshClient.CloudInitStatus(ctx)

	status, err := out.ExitStatus()
	if err != nil {
		err = fmt.Errorf("getting CloudInitStatus failed (ssh connection failed): %w", err)
		return actionContinue{delay: 5 * time.Second}, err.Error()
	}

	if status != 0 {
		err = fmt.Errorf("command of CloudInitStatus failed (ssh connection worked): %s",
			out.String())
		return actionError{err: err}, err.Error()
	}

	stdOut := trimLineBreak(out.StdOut)
	switch {
	case strings.Contains(stdOut, "status: running"):
		// Cloud init is still running
		return actionContinue{delay: 5 * time.Second}, "cloud-init still running"

	case strings.Contains(stdOut, "status: disabled"):
		// Reboot needs to be triggered again - did not start yet
		out = sshClient.Reboot(ctx)
		msg := "cloud-init-status was 'disabled'"
		if err := handleSSHError(out); err != nil {
			return actionError{err: fmt.Errorf("failed to reboot (%s): %w", msg, err)}, ""
		}
		s.createSSHRebootEvent(ctx, s.scope.HetznerBareMetalHost, msg)
		setOngoingReboot(s.scope.HetznerBareMetalHost, infrav1.RebootTypeSSH, "ssh reboot just triggered")
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"SSHRebootAfterCloudInitStatusDisabled",
			msg,
		)
		return actionContinue{delay: 5 * time.Second}, "cloud-init was disabled. Triggered a reboot again"

	case strings.Contains(stdOut, "status: done"):
		s.scope.HetznerBareMetalHost.ClearError()
		return actionComplete{}, "cloud-init is done"

	case strings.Contains(stdOut, "status: error"):
		msg := fmt.Sprintf("cloud init returned status error: %s", out.String())
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"CloudInitFailed",
			msg,
		)
		s.scope.SetHostError(infrav1.ErrorTypeFatal, msg)
		return actionStop{}, msg

	default:
		err = fmt.Errorf("unknown cloud-init output: %s", out.String())
		return actionError{err: err}, err.Error()
	}
}

func (s *Service) handleCloudInitNotStarted(ctx context.Context) actionResult {
	// Check whether cloud init really was successfully. Sigterm causes problems there.
	oldSSHClient := s.scope.SSHClientFactory.NewClient(sshclient.Input{
		PrivateKey: sshclient.CredentialsFromSecret(s.scope.OSSSHSecret, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.Name, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PublicKey, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PrivateKey).PrivateKey,
		Port:       int(ptr.Deref(s.scope.HetznerBareMetalMachine.Spec.SSHSpec.PortAfterInstallImage, infrav1.DefaultPortAfterInstallImage)),
		IP:         s.scope.HetznerBareMetalHost.Status.GetIPAddress(),
	})
	out := oldSSHClient.CheckCloudInitLogsForSigTerm(ctx)
	if err := handleSSHError(out); err != nil {
		return actionError{err: fmt.Errorf("failed to CheckCloudInitLogsForSigTerm: %w", err)}
	}

	if trimLineBreak(out.StdOut) != "" {
		// it was not successful. Prepare and reboot again
		out = oldSSHClient.CleanCloudInitLogs(ctx)
		if err := handleSSHError(out); err != nil {
			return actionError{err: fmt.Errorf("failed to CleanCloudInitLogs: %w", err)}
		}
		out = oldSSHClient.CleanCloudInitInstances(ctx)
		if err := handleSSHError(out); err != nil {
			return actionError{err: fmt.Errorf("failed to CleanCloudInitInstances: %w", err)}
		}
		out = oldSSHClient.Reboot(ctx)
		if err := handleSSHError(out); err != nil {
			return actionError{err: fmt.Errorf("failed to reboot (handleCloudInitNotStarted): %w", err)}
		}

		msg := fmt.Sprintf("rebooted via ssh after cloud init logs contained sigterm: %s", trimLineBreak(out.StdOut))
		s.createSSHRebootEvent(ctx, s.scope.HetznerBareMetalHost, msg)
		setOngoingReboot(s.scope.HetznerBareMetalHost, infrav1.RebootTypeSSH, msg)
		return actionContinue{delay: 10 * time.Second}
	}

	return actionComplete{}
}

func analyzeSSHOutputProvisioned(out sshclient.Output) (isTimeout, isConnectionRefused bool, reterr error) {
	// check err
	if out.Err != nil {
		switch {
		case sshclient.IsTimeoutError(out.Err):
			isTimeout = true
		case sshclient.IsAuthenticationFailedError(out.Err):
			// As the same ssh key has been used before and after, something is wrong here.
			reterr = fmt.Errorf("wrong ssh key: %w", out.Err)
		case sshclient.IsConnectionRefusedError(out.Err):
			// We strongly assume that the ssh reboot that has been done before has been triggered. Hence we do nothing specific here.
			isConnectionRefused = true
		default:
			reterr = fmt.Errorf("unhandled ssh error while getting hostname: %w", out.Err)
		}
		return isTimeout, isConnectionRefused, reterr
	}

	// check stderr
	if out.StdErr != "" {
		// This is an unexpected error
		return false, false, fmt.Errorf("%w: StdErr: %s", errSSHGetHostname, out.StdErr)
	}

	// check stdout
	switch trimLineBreak(out.StdOut) {
	case "":
		// Hostname should not be empty. This is unexpected.
		return false, false, errEmptyHostName
	case rescue: // We are in wrong boot, nothing has to be done to trigger reboot
		return false, false, nil
	}

	return false, false, fmt.Errorf("%w: %s", errUnexpectedHostName, trimLineBreak(out.StdOut))
}

// previous: EnsureProvisioned
// next: Stays in Provisioned (final state)
//
// actionProvisioned is the steady-state handler for a fully provisioned host.
// It has two responsibilities:
//
//  1. If no reboot annotation is present: clear any leftover reboot state and
//     return actionComplete{}, which keeps the host in the Provisioned state.
//
//  2. If a reboot annotation is present: execute a two-phase reboot cycle.
//     Phase 1:
//     Read the current BootID from the node in the workload cluster, store it,
//     then send the reboot command.
//     Phase 2:
//     On every subsequent reconcile, compare the live BootID of the node from the workload
//     cluster against the stored one. A change means the node completed a full
//     reboot cycle.
func (s *Service) actionProvisioned(ctx context.Context) actionResult {
	rebootDesired := s.scope.HetznerBareMetalHost.HasRebootAnnotation()

	host := s.scope.HetznerBareMetalHost

	// The server is off after power_long. Turn it on before anything else. The code below reads the
	// Node from the workload cluster, and the API server might not answer while this node is off.
	// If the reboot annotation is removed, the code below clears the ongoing reboot and we never send
	// power.
	if host.Status.OngoingReboot.Type == infrav1.RebootTypePowerLong {
		return s.continuePowerCycle(ctx, false)
	}

	// The node did not come back within 5 minutes after power. Send a hardware reset. This check comes
	// before we read the Node, because the API server might not answer while this node is down.
	if host.Status.OngoingReboot.Type == infrav1.RebootTypePower && hasTimedOut(host.Status.OngoingReboot, 5*time.Minute) {
		rebootDuration := time.Since(host.Status.OngoingReboot.TriggeredAt.Time)
		msg := fmt.Sprintf("Power cycle timed out after: %s. Now using rebootType %q.", rebootDuration.Round(time.Second), infrav1.RebootTypeHardware)
		if err := s.sendHardwareResetAfterPowerCycle(ctx, false, msg); err != nil {
			return actionError{err: err}
		}
		return actionContinue{delay: 30 * time.Second}
	}

	// Connect to the workload cluster to read node state.
	wlClient, err := s.scope.WorkloadClusterClientFactory.NewWorkloadClient(ctx)
	if err != nil {
		err = fmt.Errorf("actionProvisioned, failed to get wlClient: %w", err)
		deprecatedv1beta1conditions.MarkFalse(host,
			infrav1.NodeBootIDRetrievedV1Beta1Condition,
			infrav1.GetWorkloadClusterClientFailedV1Beta1Reason,
			clusterv1.ConditionSeverityWarning, "%s",
			err.Error())
		conditions.Set(host, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostNodeBootIDRetrievedCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  infrav1.HetznerBareMetalHostGettingWorkloadClusterClientFailedReason,
			Message: err.Error(),
		})
		return actionError{err: err}
	}

	// The CAPI Machine that owns the HetznerBareMetalMachine. We need it to
	// look up the Node name in the workload cluster (stored in machine.Status.NodeRef).
	machine := s.scope.Machine
	if machine == nil {
		err := fmt.Errorf("actionProvisioned, owner Machine for HetznerBareMetalMachine not found")
		return actionError{err: err}
	}

	// NodeRef is expected to be set once the Machine has successfully joined the cluster.
	// If it is still nil at this stage, it likely indicates that the node never registered
	// (e.g. kubelet failed to join, bootstrap issues, etc.) which we treat as a fatal error.
	// The machine would be remediated.
	if machine.Status.NodeRef.Name == "" {
		msg := "machine.Status.NodeRef.Name is empty"

		// Without looking at the node object we can't confirm whether a reboot completed, so that is fatal error.
		// When no reboot is requested the boot ID is non-critical; requeue and wait for kubelet to populate it.
		if rebootDesired {
			s.scope.Error(errors.New(msg), "")
			s.setHostError(infrav1.ErrorTypeFatal, msg)
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"NodeRefEmpty",
				msg,
			)
			return actionStop{}
		}

		return actionContinue{}
	}

	nodeName := machine.Status.NodeRef.Name
	node := &corev1.Node{}
	err = wlClient.Get(ctx, client.ObjectKey{Name: nodeName}, node)
	if err != nil {
		// The API server answered, the node just isn't there, so asking again won't help.
		if apierrors.IsNotFound(err) {
			msg := fmt.Sprintf("node %q not found in the workload cluster", nodeName)

			deprecatedv1beta1conditions.MarkFalse(
				host,
				infrav1.NodeBootIDRetrievedV1Beta1Condition,
				infrav1.NodeNotFoundV1Beta1Reason,
				clusterv1.ConditionSeverityWarning,
				"%s",
				msg,
			)
			conditions.Set(host, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostNodeBootIDRetrievedCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostNodeNotFoundReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				host,
				corev1.EventTypeWarning,
				infrav1.HetznerBareMetalHostNodeNotFoundReason,
				msg,
			)

			return actionStop{}
		}

		err = fmt.Errorf("failed to get corresponding Node object from the workload cluster: %w", err)
		deprecatedv1beta1conditions.MarkFalse(
			host,
			infrav1.NodeBootIDRetrievedV1Beta1Condition,
			infrav1.GetNodeInWorkloadClusterFailedV1Beta1Reason,
			clusterv1.ConditionSeverityWarning,
			"%s",
			err.Error(),
		)
		conditions.Set(host, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostNodeBootIDRetrievedCondition,
			Status:  metav1.ConditionUnknown,
			Reason:  infrav1.HetznerBareMetalHostGettingNodeInWorkloadClusterFailedReason,
			Message: err.Error(),
		})
		return actionError{err: err}
	}

	// The BootID is a random UUID the kubelet sets on startup. Comparing the value
	// before and after a reboot is the way to confirm the node rebooted.
	currentBootID := node.Status.NodeInfo.BootID
	if currentBootID == "" {
		msg := "node.Status.NodeInfo.BootID is empty"
		deprecatedv1beta1conditions.MarkFalse(host,
			infrav1.NodeBootIDRetrievedV1Beta1Condition,
			infrav1.BootIDEmptyV1Beta1Reason,
			clusterv1.ConditionSeverityWarning,
			"%s",
			msg)
		conditions.Set(host, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostNodeBootIDRetrievedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostBootIDEmptyReason,
			Message: msg,
		})

		s.scope.Error(errors.New(msg), "")

		// Without a boot ID we can't confirm a reboot completed, so that is fatal error.
		// When no reboot is requested the boot ID is non-critical; requeue and wait for kubelet to populate it.
		if rebootDesired {
			s.setHostError(infrav1.ErrorTypeFatal, msg)
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				infrav1.HetznerBareMetalHostBootIDEmptyReason,
				msg,
			)
			return actionStop{}
		}

		return actionContinue{}
	}

	deprecatedv1beta1conditions.MarkTrue(host, infrav1.NodeBootIDRetrievedV1Beta1Condition)
	conditions.Set(host, metav1.Condition{
		Type:   infrav1.HetznerBareMetalHostNodeBootIDRetrievedCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.HetznerBareMetalHostNodeBootIDRetrievedReason,
	})

	if !rebootDesired {
		// No reboot annotation, ensure all reboot-related state is cleared.
		host.Status.Rebooted = ptr.To(false)
		clearOngoingReboot(host)

		// Populate NodeBootID the first time the host enters Provisioned state.
		if host.Status.NodeBootID == "" {
			host.Status.NodeBootID = currentBootID
		}

		return actionFinished{}
	}

	// --- Reboot via annotation ---

	// Do nothing for a host with a fatal or permanent error, because its CAPI Machine gets replaced.
	// Continuing the reboot below could clear the fatal error when the BootID changes.
	if host.Status.HasFatalError() {
		return actionStop{}
	}

	// The hard part is detecting when the node is back up after the reboot.
	// We do this by watching node.Status.NodeInfo.BootID in the workload cluster:
	// the kubelet sets a fresh random BootID on every boot, so a changed value
	// is a signal that a full reboot cycle completed.

	// Enforce the overall reboot timeout. If the BootID has not changed within
	// 5 minutes of the annotation being set, something went wrong and we return an error.
	if host.Status.OngoingReboot.IsDefined() {
		rebootDuration := time.Since(host.Status.OngoingReboot.TriggeredAt.Time)
		if rebootDuration > 5*time.Minute {
			msg := fmt.Sprintf("Rebooting timed out after: %s", rebootDuration.Round(time.Second))
			s.scope.Info(msg)
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"RebootTimedOut",
				msg,
			)
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.RebootSucceededV1Beta1Condition,
				"TimedOut",
				clusterv1.ConditionSeverityError,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostRebootSucceededCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostRebootSucceededTimeoutReachedReason,
				Message: msg,
			})
			s.scope.SetHostError(infrav1.ErrorTypeFatal, msg)
			return actionStop{}
		}
	}

	if !ptr.Deref(host.Status.Rebooted, false) {
		// --- Phase 1: trigger the reboot ---
		// This branch runs exactly once per reboot annotation. We store the current
		// BootID so Phase 2 can detect when it changes, then send the reboot command.

		msg := fmt.Sprintf("Rebooting because annotation was set. Old BootID: %s", currentBootID)

		rebootType := infrav1.RebootTypeSSH
		if s.scope.SSHAfterInstallImageEnabled() {
			// SSH-based reboot: issue a reboot command directly over SSH.
			creds := sshclient.CredentialsFromSecret(s.scope.OSSSHSecret, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.Name, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PublicKey, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PrivateKey)

			in := sshclient.Input{
				PrivateKey: creds.PrivateKey,
				Port:       int(ptr.Deref(s.scope.HetznerBareMetalMachine.Spec.SSHSpec.PortAfterInstallImage, infrav1.DefaultPortAfterInstallImage)),
				IP:         host.Status.GetIPAddress(),
			}

			sshClient := s.scope.SSHClientFactory.NewClient(in)

			out := sshClient.Reboot(ctx)
			if err := handleSSHError(out); err != nil {
				deprecatedv1beta1conditions.MarkFalse(host, infrav1.RebootSucceededV1Beta1Condition,
					"RebootViaSSHFailed",
					clusterv1.ConditionSeverityWarning, "%s",
					err.Error())
				conditions.Set(host, metav1.Condition{
					Type:    infrav1.HetznerBareMetalHostRebootSucceededCondition,
					Status:  metav1.ConditionFalse,
					Reason:  infrav1.HetznerBareMetalHostRebootingViaSSHFailedReason,
					Message: err.Error(),
				})
				return actionError{err: err}
			}

			s.createSSHRebootEvent(ctx, s.scope.HetznerBareMetalHost, msg)
		} else {
			// Reboot via the Hetzner Robot API, with a power cycle or a hardware reset.
			rebootType = infrav1.RebootTypeHardware
			if host.HasPowerCycle() {
				rebootType = infrav1.RebootTypePowerLong
			}
			if _, err := s.scope.RobotClient.RebootBMServer(int(host.Spec.ServerID), rebootType); err != nil {
				// If Robot API returned "unauthorized" error - mark condition RobotCredentialsAvailable as false
				// with reason RobotCredentialsInvalidReason and stop reconciling.
				if models.IsError(err, models.ErrorCodeUnauthorized) {
					msg := "Robot API returned unauthorized; verify the credentials in the referenced secret are correct"
					deprecatedv1beta1conditions.MarkFalse(
						s.scope.HetznerBareMetalHost,
						infrav1.RobotCredentialsAvailableV1Beta1Condition,
						infrav1.RobotCredentialsInvalidV1Beta1Reason,
						clusterv1.ConditionSeverityError,
						"%s",
						msg,
					)
					conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
						Type:    infrav1.HetznerBareMetalHostRobotCredentialsAvailableCondition,
						Status:  metav1.ConditionFalse,
						Reason:  infrav1.HetznerBareMetalHostRobotCredentialsInvalidReason,
						Message: msg,
					})
					s.scope.EventRecorder.Event(
						s.scope.HetznerBareMetalHost,
						corev1.EventTypeWarning,
						"RobotCredentialsInvalid",
						msg,
					)

					return actionStop{}
				}

				s.handleRobotRateLimitExceeded(err, rebootServerStr)

				err = fmt.Errorf("actionProvisioned (Reboot via Annotation), reboot (%s) failed: %w", rebootType, err)

				deprecatedv1beta1conditions.MarkFalse(host, infrav1.RebootSucceededV1Beta1Condition,
					"RebootBMServerViaAPIFailed",
					clusterv1.ConditionSeverityWarning, "%s",
					err.Error())
				conditions.Set(host, metav1.Condition{
					Type:    infrav1.HetznerBareMetalHostRebootSucceededCondition,
					Status:  metav1.ConditionFalse,
					Reason:  infrav1.HetznerBareMetalHostRebootingViaAPIFailedReason,
					Message: err.Error(),
				})
				return actionError{err: err}
			}

			s.createRebootEvent(ctx, s.scope.HetznerBareMetalHost, rebootType, msg)

			deprecatedv1beta1conditions.MarkTrue(s.scope.HetznerBareMetalHost, infrav1.RobotCredentialsAvailableV1Beta1Condition)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:   infrav1.HetznerBareMetalHostRobotCredentialsAvailableCondition,
				Status: metav1.ConditionTrue,
				Reason: infrav1.HetznerBareMetalHostRobotCredentialsAvailableReason,
			})
		}

		// Persist the pre-reboot BootID. Phase 2 compares the live BootID against this
		// value on every reconcile; a difference means the node completed a reboot.
		host.Status.NodeBootID = currentBootID
		setOngoingReboot(host, rebootType, msg)
		host.Status.Rebooted = ptr.To(true)

		deprecatedv1beta1conditions.MarkFalse(host, infrav1.RebootSucceededV1Beta1Condition,
			"WaitingForNodeToBeRebooted",
			clusterv1.ConditionSeverityInfo, "%s",
			msg)
		conditions.Set(host, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostRebootSucceededCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalHostRebootingReason,
			Message: msg,
		})
		return actionContinue{delay: 30 * time.Second}
	}

	// --- Phase 2: verify the reboot ---
	// The reboot command was already sent in a previous reconcile.
	// Poll until we confirm the node came back up.

	// Compare the current BootID against the one we stored in Phase 1.
	// A change signals that the node completed a full reboot cycle.
	if host.Status.NodeBootID != currentBootID {
		// Reboot has been successful
		s.scope.Info(fmt.Sprintf("BootID changed: %q -> %q", host.Status.NodeBootID, currentBootID))
		clearOngoingReboot(host)
		host.Status.Rebooted = ptr.To(false)

		deprecatedv1beta1conditions.MarkTrue(host, infrav1.RebootSucceededV1Beta1Condition)
		conditions.Set(host, metav1.Condition{
			Type:   infrav1.HetznerBareMetalHostRebootSucceededCondition,
			Status: metav1.ConditionTrue,
			Reason: infrav1.HetznerBareMetalHostRebootSucceededReason,
		})

		host.ClearRebootAnnotations()
		host.ClearError()

		return actionFinished{}
	}

	// BootID has not changed yet. The node is either still rebooting or the reboot
	// command hasn't taken effect yet.
	deprecatedv1beta1conditions.MarkFalse(
		host, infrav1.RebootSucceededV1Beta1Condition,
		"WaitingForNodeToBeRebooted",
		clusterv1.ConditionSeverityInfo,
		"Waiting for the node to be rebooted",
	)
	conditions.Set(host, metav1.Condition{
		Type:    infrav1.HetznerBareMetalHostRebootSucceededCondition,
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.HetznerBareMetalHostRebootingReason,
		Message: "Waiting for the node to be rebooted",
	})

	return actionContinue{delay: 10 * time.Second}
}

// next: None
func (s *Service) actionDeprovisioning(ctx context.Context) actionResult {
	// remove the reboot annotation if present.
	s.scope.HetznerBareMetalHost.ClearRebootAnnotations()

	// remove the RebootSucceeded condition if present.
	deprecatedv1beta1conditions.Delete(s.scope.HetznerBareMetalHost, infrav1.RebootSucceededV1Beta1Condition)
	conditions.Delete(s.scope.HetznerBareMetalHost, infrav1.HetznerBareMetalHostRebootSucceededCondition)

	// Update server name via RobotAPI, strip "bm-" from the desired hostname.
	// Example: If the hostname is "bm-abc-1-2356799" it should be renamed to "abc-1-2356799".
	if _, err := s.scope.RobotClient.SetBMServerName(
		int(s.scope.HetznerBareMetalHost.Spec.ServerID),
		strings.TrimPrefix(s.scope.Hostname(), infrav1.BareMetalHostNamePrefix),
	); err != nil {
		if models.IsError(err, models.ErrorCodeUnauthorized) {
			// If Robot API returned "unauthorized" error while trying to set baremetal server name, then
			// mark condition RobotCredentialsAvailable as false with reason RobotCredentialsInvalid
			// and stop reconciling.
			msg := "Robot API returned unauthorized; verify the credentials in the referenced secret are correct"
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.HetznerBareMetalHost,
				infrav1.RobotCredentialsAvailableV1Beta1Condition,
				infrav1.RobotCredentialsInvalidV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"%s",
				msg,
			)
			conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
				Type:    infrav1.HetznerBareMetalHostRobotCredentialsAvailableCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalHostRobotCredentialsInvalidReason,
				Message: msg,
			})
			s.scope.EventRecorder.Event(
				s.scope.HetznerBareMetalHost,
				corev1.EventTypeWarning,
				"RobotCredentialsInvalid",
				msg,
			)

			return actionStop{}
		}

		s.handleRobotRateLimitExceeded(err, "SetBMServerName")
		if models.IsError(err, models.ErrorCodeServerNotFound) {
			msg := "server not found in Robot API during deprovisioning, assuming already removed"
			s.scope.Info(msg)
			// Clear previous errors so deletion can finish, then run the same host cleanup as the
			// normal path so the next consumer does not inherit stale status of the previous
			// HetznerBareMetalMachine.
			s.scope.HetznerBareMetalHost.ClearError()
			s.cleanupHostAfterDeprovisioning()
			return actionComplete{}
		}
		return actionError{err: fmt.Errorf("failed to update name of host in robot API: %w", err)}
	}

	deprecatedv1beta1conditions.MarkTrue(s.scope.HetznerBareMetalHost, infrav1.RobotCredentialsAvailableV1Beta1Condition)
	conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
		Type:   infrav1.HetznerBareMetalHostRobotCredentialsAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.HetznerBareMetalHostRobotCredentialsAvailableReason,
	})

	if s.scope.SSHAfterInstallImageEnabled() {
		// If it has been provisioned completely, stop all running pods
		if s.scope.OSSSHSecret != nil {
			sshClient := s.scope.SSHClientFactory.NewClient(sshclient.Input{
				PrivateKey: sshclient.CredentialsFromSecret(s.scope.OSSSHSecret, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.Name, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PublicKey, s.scope.HetznerBareMetalMachine.Spec.SSHSpec.SecretRef.Key.PrivateKey).PrivateKey,
				Port:       int(ptr.Deref(s.scope.HetznerBareMetalMachine.Spec.SSHSpec.PortAfterInstallImage, infrav1.DefaultPortAfterInstallImage)),
				IP:         s.scope.HetznerBareMetalHost.Status.GetIPAddress(),
			})
			out := sshClient.ResetKubeadm(ctx)
			s.scope.V(1).Info("Output of ResetKubeadm", "stdout", out.StdOut, "stderr", out.StdErr, "err", out.Err)
			if out.Err != nil {
				s.scope.EventRecorder.Eventf(
					s.scope.HetznerBareMetalHost,
					corev1.EventTypeWarning,
					"FailedResetKubeAdm",
					"failed to reset kubeadm: %s",
					out.Err.Error(),
				)
			} else {
				s.scope.EventRecorder.Event(
					s.scope.HetznerBareMetalHost,
					corev1.EventTypeNormal,
					"SuccessfulResetKubeAdm",
					"Reset was successful.",
				)
			}
		} else {
			s.scope.Info("OS SSH Secret is empty - cannot reset kubeadm")
		}
	}

	// Only keep permanent errors on the host object after deprovisioning.
	// Permanent errors are those ones that do not get solved with de- or re-provisioning.
	if s.scope.HetznerBareMetalHost.Status.ErrorType != infrav1.ErrorTypePermanent {
		s.scope.HetznerBareMetalHost.ClearError()
	}

	s.cleanupHostAfterDeprovisioning()
	return actionComplete{} // next: None
}

// cleanupHostAfterDeprovisioning clears the host status that was filled from the
// HetznerBareMetalMachine once the host has been deprovisioned, so the next consumer starts fresh.
// It runs on both the normal path and the server-not-found early return.
func (s *Service) cleanupHostAfterDeprovisioning() {
	// Clear the SSH status that came from the HetznerBareMetalMachine.
	s.scope.HetznerBareMetalHost.Status.SSHStatus = infrav1.SSHStatus{}

	// Clear the ongoing reboot.
	s.scope.HetznerBareMetalHost.Status.OngoingReboot = infrav1.OngoingReboot{}

	// Always clear the ProvisionSucceeded condition during deprovisioning to avoid a misleading
	// StillProvisioning condition with an empty state when a permanent error occurs.
	// The permanent error remains on status.errorType.
	deprecatedv1beta1conditions.Delete(s.scope.HetznerBareMetalHost, infrav1.ProvisionSucceededV1Beta1Condition)
	conditions.Delete(s.scope.HetznerBareMetalHost, infrav1.HetznerBareMetalHostProvisionSucceededCondition)
}

func (s *Service) handleRobotRateLimitExceeded(err error, functionName string) {
	if models.IsError(err, models.ErrorCodeRateLimitExceeded) || strings.Contains(err.Error(), "server responded with status code 403") {
		msg := fmt.Sprintf("exceeded robot rate limit with calling function %q: %s", functionName, err.Error())
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.HetznerBareMetalHost,
			infrav1.HetznerAPIReachableV1Beta1Condition,
			infrav1.RateLimitExceededV1Beta1Reason,
			clusterv1.ConditionSeverityWarning,
			"%s",
			msg,
		)
		conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
			Type:    infrav1.HetznerBareMetalHostRobotRateLimitExceededCondition,
			Status:  metav1.ConditionTrue,
			Reason:  infrav1.HetznerBareMetalHostRobotRateLimitExceededReason,
			Message: msg,
		})
		s.scope.EventRecorder.Event(
			s.scope.HetznerBareMetalHost,
			corev1.EventTypeWarning,
			"RateLimitExceeded",
			msg,
		)
	}
}

// handleRobotTimeout reports in the ProvisionSucceeded condition and in an event that the Robot API did not
// answer in time. An example of err is
// `Get "https://robot-ws.your-server.de/server/1234": net/http: TLS handshake timeout`.
// The returned actionContinue calls the same action again after 10 seconds.
func (s *Service) handleRobotTimeout(err error, functionName string) actionResult {
	msg := fmt.Sprintf("Robot API did not answer %s in time, will retry: %s", functionName, err.Error())
	deprecatedv1beta1conditions.MarkFalse(
		s.scope.HetznerBareMetalHost,
		infrav1.ProvisionSucceededV1Beta1Condition,
		infrav1.RobotAPITimeoutV1Beta1Reason,
		clusterv1.ConditionSeverityWarning,
		"%s",
		msg,
	)
	conditions.Set(s.scope.HetznerBareMetalHost, metav1.Condition{
		Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.HetznerBareMetalHostRobotAPITimeoutReason,
		Message: msg,
	})
	s.scope.EventRecorder.Event(
		s.scope.HetznerBareMetalHost,
		corev1.EventTypeWarning,
		infrav1.HetznerBareMetalHostRobotAPITimeoutReason,
		msg,
	)
	s.scope.Info(msg)
	return actionContinue{delay: 10 * time.Second}
}

// hasJustRebooted returns true if a reboot was done during the last seconds.
// The method gets used to let the controller wait until the reboot was actually done.
// Imagine the controller triggers a reboot, and reconciles immediately. This would
// mean the controller would do the same reboot immediately again.
func (s *Service) hasJustRebooted() bool {
	ongoingReboot := s.scope.HetznerBareMetalHost.Status.OngoingReboot
	return ongoingReboot.IsDefined() && !hasTimedOut(ongoingReboot, rebootWaitTime)
}

// setOngoingReboot records the reboot we just sent and sets the ActionCompleted condition to False
// with message. The reason names the reboot type.
func setOngoingReboot(host *infrav1.HetznerBareMetalHost, rebootType infrav1.RebootType, message string) {
	host.Status.OngoingReboot = infrav1.OngoingReboot{
		Type:        rebootType,
		TriggeredAt: metav1.Now(),
	}

	var reason, v1beta1Reason string
	switch rebootType {
	case infrav1.RebootTypeSSH:
		reason = infrav1.HetznerBareMetalHostActionCompletedSSHRebootOngoingReason
		v1beta1Reason = infrav1.ActionCompletedSSHRebootTriggeredV1Beta1Reason
	case infrav1.RebootTypeSoftware:
		reason = infrav1.HetznerBareMetalHostActionCompletedSoftwareRebootOngoingReason
		v1beta1Reason = infrav1.ActionCompletedSoftwareRebootTriggeredV1Beta1Reason
	case infrav1.RebootTypeHardware:
		reason = infrav1.HetznerBareMetalHostActionCompletedHardwareRebootOngoingReason
		v1beta1Reason = infrav1.ActionCompletedHardwareRebootTriggeredV1Beta1Reason
	case infrav1.RebootTypePowerLong, infrav1.RebootTypePower:
		reason = infrav1.HetznerBareMetalHostActionCompletedPowerCycleOngoingReason
		v1beta1Reason = infrav1.ActionCompletedPowerCycleTriggeredV1Beta1Reason
	default:
		reason = infrav1.HetznerBareMetalHostActionCompletedUnknownErrorReason
		v1beta1Reason = infrav1.ActionCompletedUnknownErrorV1Beta1Reason
	}

	conditions.Set(host, metav1.Condition{
		Type:    infrav1.HetznerBareMetalHostActionCompletedCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})

	// Clients that read the host through the v1beta1 API see the same condition in status.conditions.
	deprecatedv1beta1conditions.MarkFalse(host, infrav1.ActionCompletedV1Beta1Condition,
		v1beta1Reason, clusterv1.ConditionSeverityError, "%s", message)
}

// clearOngoingReboot clears the ongoing reboot when the reboot is done and removes the
// ActionCompleted condition that setOngoingReboot set. A host with a fatal or permanent error keeps
// the condition, because the condition shows that error.
func clearOngoingReboot(host *infrav1.HetznerBareMetalHost) {
	host.Status.OngoingReboot = infrav1.OngoingReboot{}
	if host.Status.HasFatalError() {
		return
	}
	conditions.Delete(host, infrav1.HetznerBareMetalHostActionCompletedCondition)
	deprecatedv1beta1conditions.Delete(host, infrav1.ActionCompletedV1Beta1Condition)
}

func markProvisionPendingWithInfo(host *infrav1.HetznerBareMetalHost, state infrav1.ProvisioningState, info string) {
	msg := fmt.Sprintf("host (%s) is still provisioning - state %q", host.Name, state)
	if info != "" {
		msg = fmt.Sprintf("%s: %s", msg, info)
	}
	deprecatedv1beta1conditions.MarkFalse(
		host,
		infrav1.ProvisionSucceededV1Beta1Condition,
		infrav1.StillProvisioningV1Beta1Reason,
		clusterv1.ConditionSeverityInfo,
		"%s", msg,
	)
	conditions.Set(host, metav1.Condition{
		Type:    infrav1.HetznerBareMetalHostProvisionSucceededCondition,
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.HetznerBareMetalHostProvisioningReason,
		Message: msg,
	})
}

func markProvisionPending(host *infrav1.HetznerBareMetalHost, state infrav1.ProvisioningState) {
	markProvisionPendingWithInfo(host, state, "")
}

func (s *Service) createSSHRebootEvent(ctx context.Context, host *infrav1.HetznerBareMetalHost, msg string) {
	s.createRebootEvent(ctx, host, infrav1.RebootTypeSSH, msg)
}

func (s *Service) createRebootEvent(ctx context.Context, host *infrav1.HetznerBareMetalHost, rebootType infrav1.RebootType, msg string) string {
	verboseRebootType := infrav1.VerboseRebootType(rebootType)
	reason := fmt.Sprintf("RebootBMServerVia%sProvisioningState%s",
		verboseRebootType,
		strcase.UpperCamelCase(string(host.Status.ProvisioningState)))
	msg = fmt.Sprintf("Phase %s, reboot via %s: %s", host.Status.ProvisioningState, verboseRebootType, msg)
	s.scope.EventRecorder.Event(
		host,
		corev1.EventTypeNormal,
		reason,
		msg,
	)
	logger := ctrl.LoggerFrom(ctx)
	logger.Info(msg, "reason", reason, "host", host.Name)
	return msg
}
