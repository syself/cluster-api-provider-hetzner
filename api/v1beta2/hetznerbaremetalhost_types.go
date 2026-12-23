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

package v1beta2

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	conditions "sigs.k8s.io/cluster-api/util/conditions"
	deprecatedv1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
)

const (
	// HetznerBareMetalHostFinalizer is the name of the finalizer added to
	// hosts to block delete operations until the physical host can be
	// deprovisioned.
	HetznerBareMetalHostFinalizer = "infrastructure.cluster.x-k8s.io/hetznerbaremetalhost"

	// HostAnnotation is the key for an annotation that should go on a HetznerBareMetalMachine to
	// reference what HetznerBareMetalHost it corresponds to. The annotation is a string in the
	// format "namespace/hbmh-name". Note: We should remove the namespace, as cross-namespace
	// references are not allowed.
	HostAnnotation = "infrastructure.cluster.x-k8s.io/HetznerBareMetalHost"

	// WipeDiskAnnotation indicates which Disks (WWNs) to erase before provisioning
	// The value is a list of WWNS or "all".
	WipeDiskAnnotation = "capi.syself.com/wipe-disk"

	// IgnoreCheckDiskAnnotation indicates that the machine should get provisioned, even if CheckDisk fails.
	IgnoreCheckDiskAnnotation = "capi.syself.com/ignore-check-disk"
)

// RootDeviceHints holds the hints for specifying the storage location
// for the root filesystem for the image. Need to specify either WWN or raid
// to provision the host machine successfully. It is important to find the correct root device.
// If none are specified, the host will stop provisioning in between to wait for
// the details to be specified. HardwareDetails in the host's status can be used to find the correct device.
// Currently, you can specify one disk or a raid setup.
type RootDeviceHints struct {
	// wwn is a unique storage identifier used for non-raid setups. The hint
	// must match the actual value exactly.
	// The limit is far above the longest WWN that Linux reports, which has 140 characters.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	WWN string `json:"wwn,omitempty"`
	// raid is used to specify multiple storage devices. It provides the controller with information
	// on which disks a raid can be established.
	// +optional
	Raid Raid `json:"raid,omitempty,omitzero"`
}

// IsValid checks whether rootDeviceHint is valid.
func (rdh *RootDeviceHints) IsValid() bool {
	return rdh.IsValidWithMessage() == ""
}

// IsValidWithMessage checks whether rootDeviceHint is valid.
// If valid, an empty string gets returned.
func (rdh *RootDeviceHints) IsValidWithMessage() string {
	if rdh.WWN == "" && len(rdh.Raid.WWN) == 0 {
		return "rootDeviceHint.wwn and rootDeviceHint.raid.wwn are empty. Please specify one or the other."
	}
	if rdh.WWN == "" && len(rdh.Raid.WWN) == 1 {
		return "rootDeviceHint.raid.wwn contains only one entry. At least two entries are needed."
	}
	if rdh.WWN != "" && len(rdh.Raid.WWN) > 0 {
		return "WWN specified twice (rootDeviceHint.wwn and rootDeviceHint.raid.wwn). Please specify only one or the other."
	}
	return ""
}

// ListOfWWN gives the list of WWNs - no matter if it's in WWN or Raid.
func (rdh *RootDeviceHints) ListOfWWN() []string {
	if rdh.WWN == "" {
		return rdh.Raid.WWN
	}
	return []string{rdh.WWN}
}

// Raid can be used instead of WWN to point to multiple storage devices.
// +kubebuilder:validation:MinProperties=1
type Raid struct {
	// wwn defines a list of unique storage identifiers used for raid setups.
	// The limits are the same as in status.hardwareDetails.storage, because each entry must be the wwn of a disk from that list.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=256
	WWN []string `json:"wwn,omitempty"`
}

// ErrorType is an error that the controllers act on.
type ErrorType string

const (
	// ErrorTypeFatal leads to the CAPI Machine being replaced. Deprovisioning clears it.
	ErrorTypeFatal ErrorType = "fatal error"

	// ErrorTypePermanent is like ErrorTypeFatal, but deprovisioning keeps it on the
	// HetznerBareMetalHost. It stays until someone removes the permanent error annotation.
	ErrorTypePermanent ErrorType = "permanent error"
)

// OngoingReboot represents a reboot request we sent and are waiting to complete.
type OngoingReboot struct {
	// type is the kind of reboot we sent.
	// +required
	// +kubebuilder:validation:Enum=ssh;sw;hw;power_long;power
	Type RebootType `json:"type,omitempty"`

	// triggeredAt is when we sent the reboot.
	// +required
	TriggeredAt metav1.Time `json:"triggeredAt,omitempty,omitzero"`
}

// IsDefined returns true if the OngoingReboot is set.
func (r *OngoingReboot) IsDefined() bool {
	if r == nil {
		return false
	}
	return r.Type != "" || !r.TriggeredAt.IsZero()
}

const (
	// ErrorMessageMissingRootDeviceHints specifies the error message when no root device hints are specified.
	ErrorMessageMissingRootDeviceHints = "no root device hints specified"
	// ErrorMessageMissingHetznerSecret specifies the error message when no Hetzner secret is found.
	ErrorMessageMissingHetznerSecret = "could not find HetznerSecret"
	// ErrorMessageMissingRescueSSHSecret specifies the error message when no RescueSSH secret is found.
	ErrorMessageMissingRescueSSHSecret = "could not find RescueSSHSecret"
	// ErrorMessageMissingOSSSHSecret specifies the error message when no OSSSH secret is found.
	ErrorMessageMissingOSSSHSecret = "could not find OSSSHSecret"
	// ErrorMessageMissingOrInvalidSecretData specifies the error message when no data in secret is missing or invalid.
	ErrorMessageMissingOrInvalidSecretData = "invalid or not specified information in secret"
)

// ProvisioningState defines the states of provisioning of the host.
// A new constant must also be added to the Enum marker. TestStateEnumsMatchConstants checks this.
// +kubebuilder:validation:Enum=preparing;registering;pre-provisioning;image-installing;ensure-provisioned;provisioned;deprovisioning;deleting
type ProvisioningState string

const (
	// StateNone means the state is unknown.
	StateNone ProvisioningState = ""

	// StatePreparing means we are checking if the server exists and preparing it.
	StatePreparing ProvisioningState = "preparing"

	// StateRegistering means we are getting hardware details.
	StateRegistering ProvisioningState = "registering"

	// StatePreProvisioning means we run the pre-provisioning-command (if given).
	StatePreProvisioning ProvisioningState = "pre-provisioning"

	// StateImageInstalling means we install a new image.
	StateImageInstalling ProvisioningState = "image-installing"

	// StateEnsureProvisioned means we are ensuring the reboot worked and cloud-init was executed successfully.
	StateEnsureProvisioned ProvisioningState = "ensure-provisioned"

	// StateProvisioned means we have sent userData to the host and booted the machine.
	StateProvisioned ProvisioningState = "provisioned"

	// StateDeprovisioning means we are removing all machine-specific information from the host.
	StateDeprovisioning ProvisioningState = "deprovisioning"

	// StateDeleting means we are deleting the host.
	StateDeleting ProvisioningState = "deleting"
)

// RebootType defines the reboot type of servers via Hetzner robot API.
// +kubebuilder:validation:MaxLength=64
type RebootType string

const (
	// RebootTypePower defines the power reboot. "Press power button of server".
	RebootTypePower RebootType = "power"
	// RebootTypePowerLong defines a long press of the power button. It turns the server off.
	RebootTypePowerLong RebootType = "power_long"
	// RebootTypeSoftware defines the software reboot. "Send CTRL+ALT+DEL to the server".
	RebootTypeSoftware RebootType = "sw"
	// RebootTypeHardware defines the hardware reboot. "Execute an automatic hardware reset".
	// The RebootTypeHardware is supported by all servers.
	RebootTypeHardware RebootType = "hw"
	// RebootTypeManual defines the manual reboot. "Order a manual power cycle".
	RebootTypeManual RebootType = "man"
	// RebootTypeSSH defines the ssh reboot. This is done via caph, not via the robot-API.
	RebootTypeSSH RebootType = "ssh"
)

// VerboseRebootType returns the verbose name of a reboot Type.
// The string is CamelCase.
func VerboseRebootType(rebootType RebootType) string {
	return map[RebootType]string{
		RebootTypePower:     "Power",
		RebootTypePowerLong: "PowerLong",
		RebootTypeSoftware:  "Software",
		RebootTypeHardware:  "Hardware",
		RebootTypeManual:    "Manual",
		RebootTypeSSH:       "SSH",
	}[rebootType]
}

// RebootAnnotationArguments defines the arguments of the RebootAnnotation type.
type RebootAnnotationArguments struct {
	// type is the requested reboot type. The HetznerBareMetalHost controller does not read it and
	// chooses the reboot type itself.
	// +required
	// +kubebuilder:validation:MinLength=1
	Type RebootType `json:"type,omitempty"`
}

// HetznerBareMetalHostConsumerReference is a reference to the HetznerBareMetalMachine
// that is using a HetznerBareMetalHost.
type HetznerBareMetalHostConsumerReference struct {
	// kind is the kind of the resource being referenced.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z]([-a-zA-Z0-9]*[a-zA-Z0-9])?$`
	Kind string `json:"kind,omitempty"`

	// name is the name of the resource being referenced.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name,omitempty"`

	// apiGroup is the group of the resource being referenced.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	APIGroup string `json:"apiGroup,omitempty"`
}

// IsDefined returns true if the HetznerBareMetalHostConsumerReference is set.
func (r *HetznerBareMetalHostConsumerReference) IsDefined() bool {
	if r == nil {
		return false
	}
	return r.Kind != "" || r.Name != "" || r.APIGroup != ""
}

// HetznerBareMetalHostSpec defines the desired state of HetznerBareMetalHost.
type HetznerBareMetalHostSpec struct {
	// serverID defines the ID of the server provided by Hetzner.
	// Find it on your Hetzner robot dashboard.
	// +required
	// +kubebuilder:validation:Minimum=1
	ServerID int64 `json:"serverID,omitempty"`

	// rootDeviceHints provides guidance about how to choose the device for the image
	// being provisioned. They need to be specified to provision the host.
	// +optional
	RootDeviceHints *RootDeviceHints `json:"rootDeviceHints,omitempty"`

	// consumerRef is a reference to the HetznerBareMetalMachine
	// that is using this host. When it is not empty, the host is considered "in use".
	// +optional
	ConsumerRef HetznerBareMetalHostConsumerReference `json:"consumerRef,omitempty,omitzero"`

	// maintenanceMode indicates that a machine is supposed to be deprovisioned. The CAPI Machine
	// will get the cluster.x-k8s.io/remediate-machine annotation, and CAPI will deprovision the
	// machine. Additionally, the host won't be selected by any Hetzner bare metal machine.
	// +optional
	MaintenanceMode *bool `json:"maintenanceMode,omitempty"`

	// description is a human-entered text used to help identify the host.
	// It can be used to store some valuable information about the host.
	// 1024 characters are enough for a short note about the host.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description,omitempty"`
}

// HetznerBareMetalHostStatus defines the observed state of HetznerBareMetalHost.
// +kubebuilder:validation:MinProperties=1
type HetznerBareMetalHostStatus struct {
	// conditions represents the observations of a HetznerBareMetalHost's current state.
	// Known condition types are Ready, SSHKeysAvailable, RobotCredentialsAvailable, RootDeviceHintsValidated, ProvisionSucceeded, NodeBootIDRetrieved, RebootSucceeded, Deleting, RobotRateLimitExceeded, ActionCompleted.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// hardwareDetails are automatically gathered and should not be modified by the user.
	// +optional
	HardwareDetails *HardwareDetails `json:"hardwareDetails,omitempty"`

	// robotProduct is the product name of the server in Hetzner Robot, for example "EX44".
	// For a server from the server auction, Robot returns "Server Auction".
	// The controller reads it from the Robot API in the preparing state, before registering sets hardwareDetails.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	RobotProduct string `json:"robotProduct,omitempty"`

	// ipv4 address of the server.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=45
	IPv4 string `json:"ipv4,omitempty"`

	// ipv6 address of the server.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=45
	IPv6 string `json:"ipv6,omitempty"`

	// rebootTypes is a list of all available reboot types for API reboots.
	// The limit is more than twice the 5 reboot types that Hetzner Robot offers. New reboot types then do not break status updates.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=16
	RebootTypes []RebootType `json:"rebootTypes,omitempty"`

	// sshStatus contains the name and fingerprint of the SSH keys that have been used.
	// +optional
	SSHStatus SSHStatus `json:"sshStatus,omitempty,omitzero"`

	// errorType is the fatal or permanent error of the host. It is empty when the host has neither.
	// +kubebuilder:validation:Enum="fatal error";"permanent error"
	// +optional
	ErrorType ErrorType `json:"errorType,omitempty"`

	// provisioningState is the current state tracked by the provisioner.
	// +optional
	ProvisioningState ProvisioningState `json:"provisioningState,omitempty"`

	// ongoingReboot is the reboot request we sent and are waiting to complete. It is empty when we
	// are not waiting for a reboot.
	// +optional
	OngoingReboot OngoingReboot `json:"ongoingReboot,omitempty,omitzero"`

	// rebooted shows whether the server is currently being rebooted. Not set means false.
	// +optional
	Rebooted *bool `json:"rebooted,omitempty"`

	// nodeBootID reflects the BootID of the corresponding Node resource in the workload-cluster.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	NodeBootID string `json:"nodeBootID,omitempty"`

	// deprecated groups all the status fields that are deprecated and will be removed when support for v1beta1 will be dropped.
	// +optional
	Deprecated *HetznerBareMetalHostDeprecatedStatus `json:"deprecated,omitempty"`
}

// HetznerBareMetalHostDeprecatedStatus groups all the status fields that are deprecated and will be removed when support for v1beta1 will be dropped.
// See https://github.com/kubernetes-sigs/cluster-api/blob/main/docs/proposals/20240916-improve-status-in-CAPI-resources.md for more context.
type HetznerBareMetalHostDeprecatedStatus struct {
	// v1beta1 groups all the status fields that are deprecated and will be removed when support for v1beta1 will be dropped.
	// +optional
	V1Beta1 *HetznerBareMetalHostV1Beta1DeprecatedStatus `json:"v1beta1,omitempty"`
}

// HetznerBareMetalHostV1Beta1DeprecatedStatus groups all the status fields that are deprecated and will be removed when support for v1beta1 will be dropped.
// See https://github.com/kubernetes-sigs/cluster-api/blob/main/docs/proposals/20240916-improve-status-in-CAPI-resources.md for more context.
type HetznerBareMetalHostV1Beta1DeprecatedStatus struct {
	// conditions define the current service state of the HetznerBareMetalHost.
	//
	// +optional
	//
	// Deprecated: This field is deprecated and is going to be removed when support for v1beta1 is dropped.
	Conditions clusterv1.Conditions `json:"conditions,omitempty"`
}

// GetIPAddress returns the IPv4 if set, otherwise the IPv6.
func (sts HetznerBareMetalHostStatus) GetIPAddress() string {
	if sts.IPv4 == "" {
		return sts.IPv6
	}
	return sts.IPv4
}

// HasFatalError returns true, if the corresponding capi machine should get deleted.
func (sts HetznerBareMetalHostStatus) HasFatalError() bool {
	return sts.ErrorType == ErrorTypeFatal || sts.ErrorType == ErrorTypePermanent
}

// IsConsumedByOther returns true if the consumerRef references another HetznerBareMetalMachine than
// the given one.
func (host *HetznerBareMetalHost) IsConsumedByOther(hbmmName string) bool {
	return host.Spec.ConsumerRef.IsDefined() && host.Spec.ConsumerRef.Name != hbmmName
}

// GetConditions returns the conditions for the HetznerBareMetalHost object.
func (host *HetznerBareMetalHost) GetConditions() []metav1.Condition {
	return host.Status.Conditions
}

// SetConditions sets the conditions on the HetznerBareMetalHost object.
func (host *HetznerBareMetalHost) SetConditions(conditions []metav1.Condition) {
	host.Status.Conditions = conditions
}

// GetV1Beta1Conditions returns the deprecated v1beta1 conditions of the HetznerBareMetalHost object.
func (host *HetznerBareMetalHost) GetV1Beta1Conditions() clusterv1.Conditions {
	if host.Status.Deprecated == nil || host.Status.Deprecated.V1Beta1 == nil {
		return nil
	}
	return host.Status.Deprecated.V1Beta1.Conditions
}

// SetV1Beta1Conditions sets the deprecated v1beta1 conditions on the HetznerBareMetalHost object.
func (host *HetznerBareMetalHost) SetV1Beta1Conditions(conditions clusterv1.Conditions) {
	if host.Status.Deprecated == nil {
		host.Status.Deprecated = &HetznerBareMetalHostDeprecatedStatus{}
	}
	if host.Status.Deprecated.V1Beta1 == nil {
		host.Status.Deprecated.V1Beta1 = &HetznerBareMetalHostV1Beta1DeprecatedStatus{}
	}
	host.Status.Deprecated.V1Beta1.Conditions = conditions
}

// HetznerBareMetalHostSummaryOpts returns the summary options for a HetznerBareMetalHost.
//
// The order of conditions in ForConditionTypes defines the priority for the Ready summary:
// when multiple conditions are unhealthy, the summary lists all of them in priority
// order (highest-priority first). Credentials and provisioning problems must outrank
// Deleting, since deletion may itself need credentials to succeed.
//  1. RobotCredentialsAvailable - invalid Robot credentials block every Robot API call.
//  2. RobotRateLimitExceeded    - a rate limit blocks every Robot API call (negative polarity).
//  3. SSHKeysAvailable          - missing/invalid SSH keys block (de)provisioning.
//  4. RootDeviceHintsValidated  - device hints must validate before provisioning.
//  5. ActionCompleted           - the action the host is running did not complete.
//  6. ProvisionSucceeded        - provisioning state (rescue -> image -> OS).
//  7. RebootSucceeded           - post-provision reboot via annotation.
//  8. NodeBootIDRetrieved       - workload-cluster Node check after provisioning.
//  9. Deleting                  - deletion state (negative polarity).
func HetznerBareMetalHostSummaryOpts() []conditions.SummaryOption {
	return []conditions.SummaryOption{
		// ForConditionTypes lists every condition that contributes to Ready, in
		// priority order. When multiple conditions are unhealthy the summary
		// surfaces them in this order, so the most important issue is listed first.
		conditions.ForConditionTypes{
			HetznerBareMetalHostRobotCredentialsAvailableCondition,
			HetznerBareMetalHostRobotRateLimitExceededCondition,
			HetznerBareMetalHostSSHKeysAvailableCondition,
			HetznerBareMetalHostRootDeviceHintsValidatedCondition,
			HetznerBareMetalHostActionCompletedCondition,
			HetznerBareMetalHostProvisionSucceededCondition,
			HetznerBareMetalHostRebootSucceededCondition,
			HetznerBareMetalHostNodeBootIDRetrievedCondition,
			HetznerBareMetalHostDeletingCondition,
		},
		// IgnoreTypesIfMissing tells the summary not to treat the absence of a
		// listed condition as Unknown. Several reconcile paths exit before every
		// condition has been set (for example, before Robot credentials are
		// checked or before the host has been provisioned), and we don't want
		// those early exits to flip Ready to Unknown.
		conditions.IgnoreTypesIfMissing{
			HetznerBareMetalHostRobotRateLimitExceededCondition,
			HetznerBareMetalHostSSHKeysAvailableCondition,
			HetznerBareMetalHostRootDeviceHintsValidatedCondition,
			HetznerBareMetalHostActionCompletedCondition,
			HetznerBareMetalHostProvisionSucceededCondition,
			HetznerBareMetalHostRebootSucceededCondition,
			HetznerBareMetalHostNodeBootIDRetrievedCondition,
			HetznerBareMetalHostDeletingCondition,
		},
		// CustomMergeStrategy is used only to override the merge reasons, so
		// the Ready summary uses CAPI's standard Ready reasons (Ready /
		// NotReady / ReadyUnknown) instead of the generic merge defaults
		// (IssuesReported / UnknownReported / InfoReported).
		//
		// Negative polarity is passed directly into GetDefaultMergePriorityFunc
		// here. When a CustomMergeStrategy is provided, NewSummaryCondition
		// skips the path that wires up the NegativePolarityConditionTypes
		// SummaryOption into the default strategy, so the negative-polarity
		// types must be specified explicitly inside the strategy.
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.GetPriorityFunc(conditions.GetDefaultMergePriorityFunc(
					// conditions with negative polarity
					HetznerBareMetalHostRobotRateLimitExceededCondition,
					HetznerBareMetalHostDeletingCondition,
				)),
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					clusterv1.NotReadyReason,
					clusterv1.ReadyUnknownReason,
					clusterv1.ReadyReason,
				)),
			),
		},
	}
}

// SSHStatus contains all status information about SSHStatus.
// +kubebuilder:validation:MinProperties=1
type SSHStatus struct {
	// currentRescue gives information about the secret where the rescue ssh key is stored.
	// +optional
	CurrentRescue *SecretStatus `json:"currentRescue,omitempty"`
	// currentOS gives information about the secret where the os ssh key is stored.
	// +optional
	CurrentOS *SecretStatus `json:"currentOS,omitempty"`
	// osKey contains name and fingerprint of the in HetznerBareMetalMachine spec specified SSH key.
	// +optional
	OSKey SSHKey `json:"osKey,omitempty,omitzero"`
	// rescueKey contains name and fingerprint of the in HetznerCluster spec specified SSH key.
	// +optional
	RescueKey SSHKey `json:"rescueKey,omitempty,omitzero"`
}

// SecretStatus contains the reference and the data hash of the last secret that was used.
type SecretStatus struct {
	// credentialsRef is the name and namespace of the secret.
	// +optional
	CredentialsRef *corev1.SecretReference `json:"credentialsRef,omitempty"`

	// credentialsDataHash is the SHA256 hash of the secret data.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	DataHash []byte `json:"credentialsDataHash,omitempty"`
}

// Match compares the saved status information with the name and
// content of a secret object. Returns false if an error occurred.
func (cs SecretStatus) Match(secret corev1.Secret) bool {
	switch {
	case cs.CredentialsRef == nil:
		return false
	case cs.CredentialsRef.Name != secret.Name:
		return false
	case cs.CredentialsRef.Namespace != secret.Namespace:
		return false
	}

	hash, err := HashOfSecretData(secret.Data)
	if err != nil {
		return false
	}

	return bytes.Equal(cs.DataHash, hash)
}

// Capacity is a disk size in Bytes.
type Capacity int64

// ClockSpeed is a clock speed in MHz
// +kubebuilder:validation:Format=double
// +kubebuilder:validation:MaxLength=32
type ClockSpeed string

// CPU describes one processor on the host.
// +kubebuilder:validation:MinProperties=1
type CPU struct {
	// arch is the CPU architecture, for example x86_64.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Arch string `json:"arch,omitempty"`

	// model is the CPU model name.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Model string `json:"model,omitempty"`

	// clockGigahertz is the maximum clock speed of the CPU in GHz.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ClockGigahertz ClockSpeed `json:"clockGigahertz,omitempty"`

	// threads is the number of logical CPUs of the host.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Threads int32 `json:"threads,omitempty"`

	// cores is the number of CPU cores. The controller does not set it.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Cores int32 `json:"cores,omitempty"`

	// family is the CPU family number from /proc/cpuinfo, for example 6 for most Intel CPUs.
	// +optional
	// +kubebuilder:validation:Minimum=1
	Family int32 `json:"family,omitempty"`

	// modelID is the CPU model number from /proc/cpuinfo. Together with family and stepping, it
	// names the CPU generation and the microcode file for this CPU.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ModelID *int32 `json:"modelID,omitempty"`

	// stepping is the CPU stepping number from /proc/cpuinfo.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Stepping *int32 `json:"stepping,omitempty"`

	// microcode is the microcode revision that the CPU runs, for example "0x3d".
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	Microcode string `json:"microcode,omitempty"`

	// x86Level is the x86-64 microarchitecture level of the CPU, from 1 to 4.
	// Level 4 means that the CPU has AVX-512.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4
	X86Level int32 `json:"x86Level,omitempty"`

	// amx tells whether the CPU has AMX (Advanced Matrix Extensions).
	// +optional
	AMX CPUFeatureSupport `json:"amx,omitempty"`
}

// CPUFeatureSupport tells whether the CPU has a feature.
// +kubebuilder:validation:Enum=Supported;Unsupported
type CPUFeatureSupport string

const (
	// CPUFeatureSupported means that the CPU has the feature.
	CPUFeatureSupported CPUFeatureSupport = "Supported"

	// CPUFeatureUnsupported means that the CPU does not have the feature.
	CPUFeatureUnsupported CPUFeatureSupport = "Unsupported"
)

// Board describes the mainboard of the host, as the firmware reports it.
// +kubebuilder:validation:MinProperties=1
type Board struct {
	// vendor is the manufacturer of the mainboard.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Vendor string `json:"vendor,omitempty"`

	// name is the product name of the mainboard.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Name string `json:"name,omitempty"`

	// version is the revision of the mainboard.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Version string `json:"version,omitempty"`
}

// Firmware describes the firmware (BIOS or UEFI) of the host.
// +kubebuilder:validation:MinProperties=1
type Firmware struct {
	// vendor is the vendor of the firmware.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Vendor string `json:"vendor,omitempty"`

	// version is the version of the firmware.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Version string `json:"version,omitempty"`

	// bootMode is the mode in which the firmware booted the rescue system.
	// +optional
	BootMode BootMode `json:"bootMode,omitempty"`
}

// BootMode is the mode in which the firmware boots the host.
// +kubebuilder:validation:Enum=UEFI;Legacy
type BootMode string

const (
	// BootModeUEFI means that the firmware boots in UEFI mode.
	BootModeUEFI BootMode = "UEFI"

	// BootModeLegacy means that the firmware boots in legacy BIOS mode.
	BootModeLegacy BootMode = "Legacy"
)

// Memory describes the memory modules of the host.
// +kubebuilder:validation:MinProperties=1
type Memory struct {
	// type is the memory type of the first installed module, for example DDR4 or DDR5.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Type string `json:"type,omitempty"`

	// ecc tells whether ECC memory is installed and whether error correction is on.
	// +optional
	ECC ECCState `json:"ecc,omitempty"`
}

// ECCState tells whether ECC memory is installed and whether error correction is on.
// +kubebuilder:validation:Enum=Active;Inactive;NotInstalled
type ECCState string

const (
	// ECCActive means that ECC memory is installed and error correction is on.
	ECCActive ECCState = "Active"

	// ECCInactive means that ECC memory is installed, but the firmware reports that error correction is off.
	ECCInactive ECCState = "Inactive"

	// ECCNotInstalled means that the installed memory modules do not have ECC.
	ECCNotInstalled ECCState = "NotInstalled"
)

// PCIDevice describes one storage, network or display device on the PCI bus of the host.
type PCIDevice struct {
	// address is the PCI address of the device, for example "0000:05:00.0".
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	Address string `json:"address,omitempty"`

	// vendorID is the PCI vendor ID, for example "0x10ec".
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16
	VendorID string `json:"vendorID,omitempty"`

	// deviceID is the PCI device ID, for example "0x8125".
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16
	DeviceID string `json:"deviceID,omitempty"`

	// class is the PCI class code, for example "0x020000" for an Ethernet controller.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=16
	Class string `json:"class,omitempty"`

	// driver is the Linux driver that the rescue system uses for the device. It is empty when no driver is loaded.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Driver string `json:"driver,omitempty"`
}

// Storage describes one storage device (disk, SSD, etc.) on the host.
type Storage struct {
	// name is the Linux device name of the disk, e.g. "/dev/sda". Note that this
	// may not be stable across reboots.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name,omitempty"`

	// sizeBytes is the size of the disk in Bytes.
	// +optional
	// +kubebuilder:validation:Minimum=1
	SizeBytes Capacity `json:"sizeBytes,omitempty"`

	// sizeGB is the size of the disk in GB.
	// +optional
	// +kubebuilder:validation:Minimum=1
	SizeGB Capacity `json:"sizeGB,omitempty"`

	// vendor is the name of the vendor of the device.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Vendor string `json:"vendor,omitempty"`

	// model represents the Hardware model.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Model string `json:"model,omitempty"`

	// serialNumber denotes the serial number of the device.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	SerialNumber string `json:"serialNumber,omitempty"`

	// wwn defines the WWN of the device.
	// The limit is far above the longest WWN that Linux reports, which has 140 characters.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	WWN string `json:"wwn,omitempty"`

	// hctl defines the SCSI location of the device.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	HCTL string `json:"hctl,omitempty"`

	// rota defines if it's an HDD device or not. Not set means false.
	// +optional
	Rota *bool `json:"rota,omitempty"`
}

// NIC describes one network interface on the host.
type NIC struct {
	// name is the name of the network interface, e.g. "en0"
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	Name string `json:"name,omitempty"`

	// model is the lspci description of the NIC, e.g. "Intel Corporation I210 Gigabit Network Connection (rev 03)"
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Model string `json:"model,omitempty"`

	// mac is the device MAC address.
	// The limit is the longest hardware address in Linux, 32 bytes written as hex pairs with colons.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`[0-9a-fA-F]{2}(:[0-9a-fA-F]{2}){5}`
	// +kubebuilder:validation:MaxLength=95
	MAC string `json:"mac,omitempty"`

	// ip is the IP address of the interface. This will be an IPv4 or IPv6 address
	// if one is present.  If both IPv4 and IPv6 addresses are present in a
	// dual-stack environment, two nics will be output, one with each IP.
	// The value includes the prefix length, for example 10.0.0.5/26. For this reason the limit is 49,
	// the 45 characters of the longest IP address plus /128.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=49
	IP string `json:"ip,omitempty"`

	// speedMbps is the speed of the device in Megabits per second
	// +optional
	// +kubebuilder:validation:Minimum=1
	SpeedMbps int32 `json:"speedMbps,omitempty"`
}

// HardwareDetails collects all of the information about hardware
// discovered on the host.
type HardwareDetails struct {
	// ramGB is the total memory of the host in GB.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RAMGB int32 `json:"ramGB,omitempty"`

	// nics is the list of network interfaces of the host that are up, with one entry for each IP address.
	// With this limit, the HetznerBareMetalMachine addresses, one for each entry here plus two, stay below the Cluster API limit of 256 addresses.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=128
	NIC []NIC `json:"nics,omitempty"`

	// storage is the list of storage devices of the host.
	// The limit is far above the number of disks that a Hetzner dedicated server has.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	Storage []Storage `json:"storage,omitempty"`

	// cpu describes the CPU of the host.
	// +optional
	CPU CPU `json:"cpu,omitempty,omitzero"`

	// board describes the mainboard of the host.
	// +optional
	Board Board `json:"board,omitempty,omitzero"`

	// firmware describes the firmware of the host.
	// +optional
	Firmware Firmware `json:"firmware,omitempty,omitzero"`

	// memory describes the memory modules of the host.
	// +optional
	Memory Memory `json:"memory,omitempty,omitzero"`

	// watchdogDriver is the Linux driver of the hardware watchdog, for example iTCO_wdt or sp5100-tco.
	// It is empty when the rescue system did not find a hardware watchdog.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	WatchdogDriver string `json:"watchdogDriver,omitempty"`

	// pciDevices is the list of storage, network and display devices on the PCI bus of the host.
	// It also lists network devices without a link, which nics leaves out.
	// The limit is far above the number of such devices that a Hetzner dedicated server has.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=128
	PCIDevices []PCIDevice `json:"pciDevices,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=hbmh
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.provisioningState",description="Phase of provisioning"
// +kubebuilder:printcolumn:name="HetznerBareMetalMachine",type="string",JSONPath=".spec.consumerRef.name",description="HetznerBareMetalMachine using this host"
// +kubebuilder:printcolumn:name="Maintenance",type="boolean",JSONPath=".spec.maintenanceMode",description="Maintenance Mode"
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status",description="HetznerBareMetalHost is ready"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time duration since creation of BaremetalHost"
// +kubebuilder:printcolumn:name="IPv4",type="string",JSONPath=".status.ipv4",description="IPv4 of the host",priority=1
// +kubebuilder:printcolumn:name="IPv6",type="string",JSONPath=".status.ipv6",description="IPv6 of the host",priority=1
// +kubebuilder:printcolumn:name="CPU",type=integer,JSONPath=".status.hardwareDetails.cpu.threads",description="CPU threads",priority=1
// +kubebuilder:printcolumn:name="RAM",type=integer,JSONPath=".status.hardwareDetails.ramGB",description="RAM in GB",priority=1
// +kubebuilder:printcolumn:name="Server ID",type="integer",JSONPath=".spec.serverID",description="Server ID of the host",priority=1
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].reason",priority=1
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].message",priority=1
// +k8s:defaulter-gen=true

// HetznerBareMetalHost is the Schema for the hetznerbaremetalhosts API.
type HetznerBareMetalHost struct {
	metav1.TypeMeta `json:",inline"`
	// metadata is the standard object's metadata.
	// More info: https://git.k8s.io/community/contributors/devel/sig-architecture/api-conventions.md#metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// spec is the desired state of HetznerBareMetalHost.
	// +optional
	Spec HetznerBareMetalHostSpec `json:"spec,omitempty,omitzero"`
	// status is the observed state of HetznerBareMetalHost.
	// +optional
	Status HetznerBareMetalHostStatus `json:"status,omitempty,omitzero"`
}

// UpdateRescueSSHStatus modifies the ssh status with the last chosen ssh secret.
func (host *HetznerBareMetalHost) UpdateRescueSSHStatus(secret corev1.Secret) error {
	status, err := statusFromSecret(secret)
	if err != nil {
		return fmt.Errorf("failed get status from secret: %w", err)
	}
	host.Status.SSHStatus.CurrentRescue = status
	return nil
}

// UpdateOSSSHStatus modifies the ssh status with the last chosen ssh secret.
func (host *HetznerBareMetalHost) UpdateOSSSHStatus(secret corev1.Secret) error {
	status, err := statusFromSecret(secret)
	if err != nil {
		return fmt.Errorf("failed get status from secret: %w", err)
	}
	host.Status.SSHStatus.CurrentOS = status
	return nil
}

// statusFromSecret modifies the ssh status with information from ssh secret.
func statusFromSecret(secret corev1.Secret) (*SecretStatus, error) {
	hash, err := HashOfSecretData(secret.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to calculate hash of data")
	}
	return &SecretStatus{
		CredentialsRef: &corev1.SecretReference{
			Name:      secret.Name,
			Namespace: secret.Namespace,
		},
		DataHash: hash,
	}, nil
}

// HashOfSecretData returns the sha256 of secret data.
func HashOfSecretData(data map[string][]byte) ([]byte, error) {
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	hash := sha256.New()
	if _, err := hash.Write(b); err != nil {
		return nil, err
	}

	return hash.Sum(nil), nil
}

// HasSoftwareReboot returns a boolean indicating whether software reboot exists for server.
func (host *HetznerBareMetalHost) HasSoftwareReboot() bool {
	for _, rt := range host.Status.RebootTypes {
		if rt == RebootTypeSoftware {
			return true
		}
	}
	return false
}

// HasPowerCycle returns true if Robot offers power_long and power for the server. power_long turns
// the server off and power turns it on again.
func (host *HetznerBareMetalHost) HasPowerCycle() bool {
	return slices.Contains(host.Status.RebootTypes, RebootTypePowerLong) &&
		slices.Contains(host.Status.RebootTypes, RebootTypePower)
}

// HasHardwareReboot returns a boolean indicating whether hardware reboot exists for the server.
func (host *HetznerBareMetalHost) HasHardwareReboot() bool {
	for _, rt := range host.Status.RebootTypes {
		if rt == RebootTypeHardware {
			return true
		}
	}
	return false
}

// SetError sets the error type on the status and puts errorMessage on the ActionCompleted condition.
// It also clears the ongoing reboot, because the controllers stop waiting for a reboot when the host
// has a fatal or permanent error. For a permanent error the message also names the annotation that
// an operator has to remove.
//
// When errorType is ErrorTypePermanent, it returns permanentErrorSet as true along with the message
// that callers holding an EventRecorder should emit as a "PermanentErrorSet" warning event.
func (host *HetznerBareMetalHost) SetError(errorType ErrorType, errorMessage string) (permanentErrorSet bool, message string) {
	host.Status.ErrorType = errorType
	host.Status.OngoingReboot = OngoingReboot{}

	message = errorMessage
	if errorType == ErrorTypePermanent {
		// A permanent error stays on the host until someone removes the annotation. The condition has
		// to name the annotation.
		message = fmt.Sprintf("%s. Remove annotation %q, if you want the controller to use the hbmh again.",
			errorMessage, PermanentErrorAnnotation)
	}

	var reason, v1beta1Reason string
	switch errorType {
	case ErrorTypeFatal:
		reason = HetznerBareMetalHostActionCompletedFatalErrorReason
		v1beta1Reason = ActionCompletedFatalErrorV1Beta1Reason
	case ErrorTypePermanent:
		reason = HetznerBareMetalHostActionCompletedPermanentErrorReason
		v1beta1Reason = ActionCompletedPermanentErrorV1Beta1Reason
	default:
		reason = HetznerBareMetalHostActionCompletedUnknownErrorReason
		v1beta1Reason = ActionCompletedUnknownErrorV1Beta1Reason
	}

	conditions.Set(host, metav1.Condition{
		Type:    HetznerBareMetalHostActionCompletedCondition,
		Status:  metav1.ConditionFalse,
		Reason:  reason,
		Message: message,
	})

	// Clients that read the host through the v1beta1 API see the same condition in status.conditions.
	deprecatedv1beta1conditions.MarkFalse(host, ActionCompletedV1Beta1Condition,
		v1beta1Reason, clusterv1.ConditionSeverityError, "%s", message)

	if errorType != ErrorTypePermanent {
		return false, ""
	}

	if host.Annotations == nil {
		host.Annotations = make(map[string]string, 1)
	}
	host.Annotations[PermanentErrorAnnotation] = time.Now().Format(time.RFC3339)

	return true, message
}

// ClearError clears the error type and removes the ActionCompleted condition from both surfaces.
func (host *HetznerBareMetalHost) ClearError() {
	host.Status.ErrorType = ""
	conditions.Delete(host, HetznerBareMetalHostActionCompletedCondition)
	deprecatedv1beta1conditions.Delete(host, ActionCompletedV1Beta1Condition)
}

// ErrorMessage returns the message of the ActionCompleted condition. It returns an empty string
// when the host does not have an ActionCompleted condition.
func (host *HetznerBareMetalHost) ErrorMessage() string {
	actionCompleted := conditions.Get(host, HetznerBareMetalHostActionCompletedCondition)
	if actionCompleted == nil {
		return ""
	}
	return actionCompleted.Message
}

// HasRebootAnnotation checks for the existence of reboot annotations and returns true if at least one exists.
func (host *HetznerBareMetalHost) HasRebootAnnotation() bool {
	for annotation := range host.GetAnnotations() {
		if isRebootAnnotation(annotation) {
			return true
		}
	}
	return false
}

// ClearRebootAnnotations deletes all reboot annotations that exist on the host.
func (host *HetznerBareMetalHost) ClearRebootAnnotations() {
	for annotation := range host.Annotations {
		if isRebootAnnotation(annotation) {
			delete(host.Annotations, annotation)
		}
	}
}

func isRebootAnnotation(annotation string) bool {
	return annotation == RebootAnnotation
}

//+kubebuilder:object:root=true

// HetznerBareMetalHostList contains a list of HetznerBareMetalHost.
type HetznerBareMetalHostList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HetznerBareMetalHost `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &HetznerBareMetalHost{}, &HetznerBareMetalHostList{})
}
