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

// Package baremetal implements functions to manage the lifecycle of baremetal machines as inventory.
package baremetal

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/utils/ptr"
	controlplanev1 "sigs.k8s.io/cluster-api/api/controlplane/kubeadm/v1beta2"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	conditions "sigs.k8s.io/cluster-api/util/conditions"
	deprecatedv1beta1conditions "sigs.k8s.io/cluster-api/util/conditions/deprecated/v1beta1"
	"sigs.k8s.io/cluster-api/util/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta2"
	"github.com/syself/cluster-api-provider-hetzner/pkg/scope"
	"github.com/syself/cluster-api-provider-hetzner/pkg/services/baremetal/host"
	hcloudutil "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/util"
	"github.com/syself/cluster-api-provider-hetzner/pkg/utils"
)

// TODO: Implement logic for removal of unpaid servers.

const (
	// requeueAfter gives the duration of time until the next reconciliation should be performed.
	requeueAfter = time.Second * 30

	requeueAfterNoAvailableHost = time.Minute * 7

	// MaintenanceModeMessage is the remediation message when the host is in maintenance mode.
	MaintenanceModeMessage = "host machine in maintenance mode"

	// prefixRobotLegacy is the prefix used by the Syself ccm.
	prefixRobotLegacy = "hcloud://bm-"

	// prefixRobotNew is the prefix used by the HCloud ccm.
	prefixRobotNew = "hrobot://"
)

// errHostOfOtherMachine means that the machine got marked for remediation, because its host belongs
// to another machine.
var errHostOfOtherMachine = errors.New("host is used by another machine")

// Service defines struct with machine scope to reconcile HetznerBareMetalMachines.
type Service struct {
	scope *scope.BareMetalMachineScope
}

// NewService outs a new service with machine scope.
func NewService(scope *scope.BareMetalMachineScope) *Service {
	return &Service{
		scope: scope,
	}
}

// Reconcile implements reconcilement of HetznerBareMetalMachines.
func (s *Service) Reconcile(ctx context.Context) (res reconcile.Result, err error) {
	// Make sure bootstrap data is available and populated. If not, return, we
	// will get an event from the machine update when the flag is set to true.
	if !s.scope.IsBootstrapReady() {
		s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhasePending
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.BareMetalMachine,
			infrav1.BootstrapReadyV1Beta1Condition,
			infrav1.BootstrapNotReadyV1Beta1Reason,
			clusterv1.ConditionSeverityInfo,
			"bootstrap not ready yet",
		)
		conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
			Type:    infrav1.HetznerBareMetalMachineHostAssociatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalMachineWaitingForBootstrapDataReason,
			Message: "bootstrap not ready yet",
		})
		return res, nil
	}

	deprecatedv1beta1conditions.MarkTrue(s.scope.BareMetalMachine, infrav1.BootstrapReadyV1Beta1Condition)

	// Check if the bareMetalmachine is associated with a host already. If not, associate a new host.
	if !s.scope.BareMetalMachine.HasHostAnnotation() {
		err := s.associate(ctx)
		if err != nil {
			return checkForRequeueError(err, "failed to associate machine to a host")
		}
	}

	// update the machine
	host, err := s.update(ctx)
	if err != nil {
		if errors.Is(err, errHostOfOtherMachine) {
			// The machine is marked for remediation and will be deleted soon.
			return reconcile.Result{}, nil
		}

		if apierrors.IsNotFound(err) {
			// if host doesn't exist, set HostNotFound condition on HetznerBaremetalMachine
			// and mark the machine object for remediation and stop reconciling.
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.BareMetalMachine,
				infrav1.HostReadyV1Beta1Condition,
				infrav1.HostNotFoundV1Beta1Reason,
				clusterv1.ConditionSeverityError,
				"associated host not found",
			)
			conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
				Type:    infrav1.HetznerBareMetalMachineHostReadyCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalMachineHostNotFoundReason,
				Message: "associated host not found",
			})

			return reconcile.Result{}, s.scope.SetRemediateMachineAnnotationToDeleteMachine(ctx, "Reconcile of hbmm: host not found")
		}

		return checkForRequeueError(err, "failed to update machine")
	}

	// Set this only after update, because update sets it to false if the host belongs to another
	// HetznerBareMetalMachine. Otherwise lastTransitionTime would change on every reconcile.
	deprecatedv1beta1conditions.MarkTrue(s.scope.BareMetalMachine, infrav1.HostAssociateSucceededV1Beta1Condition)
	conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
		Type:   infrav1.HetznerBareMetalMachineHostAssociatedCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.HetznerBareMetalMachineHostAssociatedReason,
	})

	if host.Status.HasFatalError() {
		// hbmm will be deleted soon.
		s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhaseDeleting
		return reconcile.Result{}, nil
	}

	// set providerID if necessary
	if err := s.setProviderID(ctx); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to set providerID: %w", err)
	}

	// Set initialization.provisioned before the load balancer attachment below. CAPI copies the
	// ProviderID to the CAPI Machine only after provisioned is true. Without the ProviderID the CAPI
	// Machine never gets its Node, KCP never sets MachineAPIServerPodHealthy, and
	// reconcileLoadBalancerAttachment waits forever. Provisioned is a one-time signal in the CAPI
	// contract and is never set back to false.
	s.scope.BareMetalMachine.Status.Initialization.Provisioned = ptr.To(true)

	// Worker nodes have no further blocking step, so mark the condition true here.
	if !s.scope.IsControlPlane() {
		deprecatedv1beta1conditions.MarkTrue(s.scope.BareMetalMachine, infrav1.ServerAvailableV1Beta1Condition)
		conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
			Type:   infrav1.HetznerBareMetalMachineServerAvailableCondition,
			Status: metav1.ConditionTrue,
			Reason: infrav1.HetznerBareMetalMachineServerAvailableReason,
		})
		return res, nil
	}

	// Control planes must be attached to the load balancer. Do not MarkTrue after
	// this call: on the requeue branch reconcileLoadBalancerAttachment sets
	// ServerAvailableCondition=False/WaitingForAPIServer and a MarkTrue here
	// would overwrite that reason.
	if err := s.reconcileLoadBalancerAttachment(ctx, host); err != nil {
		return checkForRequeueError(err, "failed to reconcile load balancer attachment")
	}

	deprecatedv1beta1conditions.MarkTrue(s.scope.BareMetalMachine, infrav1.ServerAvailableV1Beta1Condition)
	conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
		Type:   infrav1.HetznerBareMetalMachineServerAvailableCondition,
		Status: metav1.ConditionTrue,
		Reason: infrav1.HetznerBareMetalMachineServerAvailableReason,
	})
	return res, nil
}

// Delete implements delete method of bare metal machine.
func (s *Service) Delete(ctx context.Context) (reconcile.Result, error) {
	// get host - ignore if not found
	host, helper, err := s.getAssociatedHostAndPatchHelper(ctx)
	if err != nil && !apierrors.IsNotFound(err) {
		return reconcile.Result{}, fmt.Errorf("failed to get associated host: %w", err)
	}
	if host != nil && host.Spec.ConsumerRef.IsDefined() {
		s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhaseDeleting

		// don't touch the consumerRef or the load balancer target if the host belongs to some other
		// HetznerBareMetalMachine
		if !consumerRefMatches(&host.Spec.ConsumerRef, s.scope.BareMetalMachine) {
			// remove the ownerRef to this host, even if the consumerRef references another machine
			host.OwnerReferences = s.removeOwnerRef(host.OwnerReferences)

			return reconcile.Result{}, nil
		}

		// remove control plane as load balancer target
		if s.scope.IsControlPlane() && ptr.Deref(s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Enabled, false) {
			conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
				Type:    infrav1.HetznerBareMetalMachineDeletingCondition,
				Status:  metav1.ConditionTrue,
				Reason:  infrav1.HetznerBareMetalMachineDeletingReason,
				Message: "Removing server from load balancer",
			})
			if err := s.removeAttachedServerOfLoadBalancer(ctx, host); err != nil {
				return reconcile.Result{}, fmt.Errorf("failed to delete attached server of load balancer: %w", err)
			}
		}

		// The host deprovisions on its own when its HetznerBareMetalMachine is being deleted. It
		// watches the HetznerBareMetalMachine, so there is nothing to trigger here. Wait until it
		// is done.
		if host.Status.ProvisioningState != infrav1.StateNone {
			conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
				Type:    infrav1.HetznerBareMetalMachineDeletingCondition,
				Status:  metav1.ConditionTrue,
				Reason:  infrav1.HetznerBareMetalMachineDeletingReason,
				Message: fmt.Sprintf("Waiting for host to deprovision (state: %s)", host.Status.ProvisioningState),
			})
			s.scope.Info("hbmm is deleting, but host is not deprovisioned yet. Requeueing",
				"ProvisioningState", host.Status.ProvisioningState)
			return reconcile.Result{RequeueAfter: requeueAfter}, nil
		}

		// deprovisiong is done - remove all references of host
		host.Spec.ConsumerRef = infrav1.HetznerBareMetalHostConsumerReference{}
		host.SetDeletionTimestamp(nil)
		host.OwnerReferences = s.removeOwnerRef(host.OwnerReferences)

		// remove labels
		if host.Labels != nil && host.Labels[clusterv1.ClusterNameLabel] == s.scope.Machine.Spec.ClusterName {
			delete(host.Labels, clusterv1.ClusterNameLabel)
		}

		// patch host object
		if err := analyzePatchError(helper.Patch(ctx, host), true); err != nil {
			return checkForRequeueError(err, "failed to patch host")
		}
	}

	s.scope.EventRecorder.Eventf(
		s.scope.BareMetalMachine,
		corev1.EventTypeNormal,
		"BareMetalMachineDeleted",
		"HetznerBareMetalMachine with name %s deleted",
		s.scope.Name(),
	)
	s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhaseDeleted

	return reconcile.Result{}, nil
}

// update updates a machine and is invoked by the Machine Controller.
func (s *Service) update(ctx context.Context) (*infrav1.HetznerBareMetalHost, error) {
	host, helper, err := s.getAssociatedHostAndPatchHelper(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get host: %w", err)
	}

	if host == nil {
		err = errors.Join(s.scope.SetRemediateMachineAnnotationToDeleteMachine(ctx, "Reconcile of hbmm: host not found"))
		return nil, fmt.Errorf("host not found for machine %s: %w", s.scope.Machine.Name, err)
	}

	// Two machines can choose the same host at the same time. Only the one in the consumerRef may use it.
	if host.IsConsumedByOther(s.scope.BareMetalMachine.Name) {
		return nil, s.handleHostOfOtherMachine(ctx, host)
	}

	readyV1Beta1Condition := deprecatedv1beta1conditions.Get(host, clusterv1.ReadyV1Beta1Condition)
	if readyV1Beta1Condition != nil {
		switch readyV1Beta1Condition.Status {
		case corev1.ConditionTrue:
			deprecatedv1beta1conditions.MarkTrue(s.scope.BareMetalMachine, infrav1.HostReadyV1Beta1Condition)
		case corev1.ConditionFalse:
			deprecatedv1beta1conditions.MarkFalse(
				s.scope.BareMetalMachine,
				infrav1.HostReadyV1Beta1Condition,
				readyV1Beta1Condition.Reason,
				readyV1Beta1Condition.Severity,
				"%s",
				readyV1Beta1Condition.Message,
			)
		}
	}

	readyCondition := conditions.Get(host, clusterv1.ReadyCondition)
	if readyCondition != nil {
		switch readyCondition.Status {
		case metav1.ConditionTrue:
			conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
				Type:   infrav1.HetznerBareMetalMachineHostReadyCondition,
				Status: metav1.ConditionTrue,
				Reason: infrav1.HetznerBareMetalMachineHostReadyReason,
			})
		case metav1.ConditionFalse:
			conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
				Type:    infrav1.HetznerBareMetalMachineHostReadyCondition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerBareMetalMachineHostNotReadyReason,
				Message: readyCondition.Message,
			})
		}
	}

	// maintenance mode on the host is a fatal error for the machine object
	if host.Spec.MaintenanceMode != nil && *host.Spec.MaintenanceMode {
		err := s.scope.SetRemediateMachineAnnotationToDeleteMachine(ctx, MaintenanceModeMessage)
		if err != nil {
			return nil, err
		}
		return host, nil
	}

	// If the host has a fatal error, remediate the CAPI Machine, so that CAPI deletes it.
	if host.Status.HasFatalError() {
		err := s.scope.SetRemediateMachineAnnotationToDeleteMachine(ctx, host.ErrorMessage())
		if err != nil {
			return nil, err
		}
		return host, nil
	}

	// ensure that the references are correctly set on host
	s.setReferencesOnHost(host)

	// ensure cluster label on host
	ensureClusterLabel(host, s.scope.Machine.Spec.ClusterName)

	if err := analyzePatchError(helper.Patch(ctx, host), false); err != nil {
		return nil, fmt.Errorf("failed to patch host: %w", err)
	}

	// ensure annotations are correctly set
	s.ensureMachineAnnotation(host)

	// update status of HetznerBareMetalMachine with infos from host
	s.updateMachineAddresses(host)
	return host, nil
}

// handleHostOfOtherMachine gets called if the consumerRef of the associated host references another
// machine. It removes the association, so that the next reconcile chooses a new host. If the machine
// already has a ProviderID, it can't move to another host and gets remediated instead.
// It always returns an error, because the host must not be used.
func (s *Service) handleHostOfOtherMachine(ctx context.Context, cachedHost *infrav1.HetznerBareMetalHost) error {
	// The cache might not contain our own claim yet. Giving up a host which we own would leave it
	// claimed, but unused. Ask the API server before doing that.
	host := &infrav1.HetznerBareMetalHost{}
	if err := s.scope.APIReader.Get(ctx, client.ObjectKeyFromObject(cachedHost), host); err != nil {
		return fmt.Errorf("failed to get host from API server: %w", err)
	}
	if !host.IsConsumedByOther(s.scope.BareMetalMachine.Name) {
		return &scope.RequeueAfterError{}
	}

	msg := fmt.Sprintf("host %s is used by HetznerBareMetalMachine %s", host.Name, host.Spec.ConsumerRef.Name)

	deprecatedv1beta1conditions.MarkFalse(
		s.scope.BareMetalMachine,
		infrav1.HostAssociateSucceededV1Beta1Condition,
		infrav1.HostAssociateFailedV1Beta1Reason,
		clusterv1.ConditionSeverityWarning,
		"%s",
		msg,
	)
	conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
		Type:    infrav1.HetznerBareMetalMachineHostAssociatedCondition,
		Status:  metav1.ConditionFalse,
		Reason:  infrav1.HetznerBareMetalMachineHostAssociationFailedReason,
		Message: msg,
	})

	if s.scope.BareMetalMachine.Spec.ProviderID != "" {
		if err := s.scope.SetRemediateMachineAnnotationToDeleteMachine(ctx, msg); err != nil {
			return fmt.Errorf("failed to remediate machine: %w", err)
		}
		return errHostOfOtherMachine
	}

	s.scope.Info("Host is used by another machine. Choosing a new one.", "host", host.Name, "consumer", host.Spec.ConsumerRef.Name)
	s.scope.EventRecorder.Eventf(
		s.scope.BareMetalMachine,
		corev1.EventTypeWarning,
		"HostUsedByOtherMachine",
		"Choosing another host: %s",
		msg,
	)
	delete(s.scope.BareMetalMachine.Annotations, infrav1.HostAnnotation)
	s.scope.BareMetalMachine.Status.Addresses = nil
	s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhasePending

	return &scope.RequeueAfterError{}
}

func (s *Service) associate(ctx context.Context) error {
	// look for associated host
	associatedHost, _, err := s.getAssociatedHostAndPatchHelper(ctx)
	if err != nil {
		return fmt.Errorf("failed to get associated host: %w", err)
	}

	// if host is found, there is nothing to do
	if associatedHost != nil {
		return nil
	}

	// choose new host

	// get list of hosts scoped to namespace of machine
	hosts := &infrav1.HetznerBareMetalHostList{}
	if err := s.scope.Client.List(ctx, hosts,
		client.InNamespace(s.scope.BareMetalMachine.Namespace)); err != nil {
		return fmt.Errorf("failed to list hosts: %w", err)
	}

	host, reason, err := ChooseHost(s.scope.BareMetalMachine, hosts.Items)
	if err != nil {
		return fmt.Errorf("failed to choose host: %w", err)
	}
	if host == nil {
		s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhasePending
		s.scope.Info("No available host found. Requeuing.", "reason", reason)
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.BareMetalMachine,
			infrav1.HostAssociateSucceededV1Beta1Condition,
			infrav1.NoAvailableHostV1Beta1Reason,
			clusterv1.ConditionSeverityWarning,
			"%s",
			fmt.Sprintf("no available host (%s)", reason),
		)
		conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
			Type:    infrav1.HetznerBareMetalMachineHostAssociatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalMachineNoAvailableHostReason,
			Message: fmt.Sprintf("no available host (%s)", reason),
		})
		return &scope.RequeueAfterError{RequeueAfter: requeueAfterNoAvailableHost}
	}

	helper, err := patch.NewHelper(host, s.scope.Client)
	if err != nil {
		return fmt.Errorf("failed to create patch helper: %w", err)
	}

	// ensure cluster label on host
	ensureClusterLabel(host, s.scope.Machine.Spec.ClusterName)

	// ensure references are set
	s.setReferencesOnHost(host)

	if err := analyzePatchError(helper.Patch(ctx, host), false); err != nil {
		reterr := fmt.Errorf("failed to patch host: %w", err)
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.BareMetalMachine,
			infrav1.HostAssociateSucceededV1Beta1Condition,
			infrav1.HostAssociateFailedV1Beta1Reason,
			clusterv1.ConditionSeverityWarning,
			"%s",
			reterr.Error(),
		)
		conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
			Type:    infrav1.HetznerBareMetalMachineHostAssociatedCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalMachineHostAssociationFailedReason,
			Message: reterr.Error(),
		})
		return reterr
	}

	s.ensureMachineAnnotation(host)

	return nil
}

// getAssociatedHostAndPatchHelper gets the associated host by looking for an annotation on the
// machine that contains a reference to the host. Assumes the host is in
// the same namespace as the machine. Additionally, a PatchHelper gets returned.
func (s *Service) getAssociatedHostAndPatchHelper(ctx context.Context) (*infrav1.HetznerBareMetalHost, *patch.Helper, error) {
	host, err := host.GetAssociatedHost(ctx, s.scope.Client, s.scope.BareMetalMachine)
	if err != nil {
		return nil, nil, err
	}

	if host == nil {
		return nil, nil, nil
	}

	helper, err := patch.NewHelper(host, s.scope.Client)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create patch helper: %w", err)
	}

	return host, helper, nil
}

// ChooseHost tries to find a free hbmh.
// If no hbmh was found, then hbmh and err are nil, and the string
// "reason" contains human readable details.
func ChooseHost(hbmm *infrav1.HetznerBareMetalMachine, hosts []infrav1.HetznerBareMetalHost) (
	hbmh *infrav1.HetznerBareMetalHost, reason string, err error,
) {
	labelSelector := getLabelSelector(hbmm)

	// count all hosts that are not in use already
	unusedHostsCounter := 0

	// hosts are "available" if they are not in use already by some Kubernetes cluster and do not have
	// another reason to not be chosen (labels that don't match the selector, maintenance mode, error state, etc.)
	availableHosts := make([]*infrav1.HetznerBareMetalHost, 0, len(hosts))

	mapOfSkipReasons := make(map[string]int)

	for i, host := range hosts {
		if host.Spec.ConsumerRef.IsDefined() && consumerRefMatches(&host.Spec.ConsumerRef, hbmm) {
			return &hosts[i], "", nil
		}
		if host.Spec.ConsumerRef.IsDefined() {
			continue
		}

		// from now on each "continue" should add an entry
		// to mapOfSkipReasons.
		unusedHostsCounter++
		if skipHost(labelSelector, hbmm, host, mapOfSkipReasons) {
			continue
		}

		availableHosts = append(availableHosts, &hosts[i])
	}

	// return if all hosts are in use with a specific message
	if unusedHostsCounter == 0 {
		return nil, fmt.Sprintf("all hosts are in use - found %d hosts",
			len(hosts)), nil
	}

	// found hosts that are not in use, but all of them had some reason to not be chosen
	if len(availableHosts) == 0 {
		return nil, reasonString(mapOfSkipReasons, unusedHostsCounter), nil
	}

	// Choose HetznerBareMetalHosts with RootDeviceHints set over those ones without
	hostsWithRootDeviceHints := make([]*infrav1.HetznerBareMetalHost, 0, len(availableHosts))
	for _, host := range availableHosts {
		if host.Spec.RootDeviceHints == nil {
			continue
		}
		hostsWithRootDeviceHints = append(hostsWithRootDeviceHints, host)
	}
	if len(hostsWithRootDeviceHints) > 0 {
		availableHosts = hostsWithRootDeviceHints
	}

	// we found available hosts - choose one
	randomNumber, err := rand.Int(rand.Reader, big.NewInt(int64(len(availableHosts))))
	if err != nil {
		return nil, "", fmt.Errorf("failed to create random number: %w", err)
	}

	chosenHost := availableHosts[randomNumber.Int64()]

	return chosenHost, "", nil
}

func skipHost(labelSelector labels.Selector, hbmm *infrav1.HetznerBareMetalMachine, host infrav1.HetznerBareMetalHost, mapOfSkipReasons map[string]int) bool {
	// This comes first, because we should not look too deep into machines
	// which are not in our scope.
	if !labelSelector.Matches(labels.Set(host.Labels)) {
		mapOfSkipReasons["label-selector-does-not-match"]++
		return true
	}

	if host.GetDeletionTimestamp() != nil {
		mapOfSkipReasons["hbmh-has-deletion-timestamp"]++
		return true
	}

	if host.Spec.MaintenanceMode != nil && *host.Spec.MaintenanceMode {
		mapOfSkipReasons["hbmh-in-maintenance-mode"]++
		return true
	}
	if host.Status.ErrorType != "" {
		mapOfSkipReasons["hbmh-has-error-in-status"]++
		return true
	}

	if host.Status.ProvisioningState != infrav1.StateNone {
		mapOfSkipReasons["hbmh-in-wrong-provisioning-state"]++
		return true
	}

	if host.Spec.RootDeviceHints == nil ||
		(host.Spec.RootDeviceHints.WWN == "" && len(host.Spec.RootDeviceHints.Raid.WWN) == 0) {
		// Even if there are no rootDeviceHints specified, the host should be picked.
		// After the phase registering, the process to provision the server stops and
		// waits for the user to specify the rootDeviceHints.
		// Here (RootDeviceHints exists and is valid) we want to check whether
		// the specified rootDeviceHints fit with the InstallImage configuration
		// of the HetznerBareMetalMachine. If not, it is not valid.
		// Doing that without first choosing the hbmh would be nice, there is a feature request:
		// https://github.com/syself/cluster-api-provider-hetzner/issues/1166
		// See "tworaidchecks" for the other place.
		return false
	}

	// IsValid returns false if rootDeviceHints are empty, but this case was handled before
	if !host.Spec.RootDeviceHints.IsValid() {
		mapOfSkipReasons["hbmh-has-invalid-rootDeviceHints"]++
		return true
	}

	if hbmm.Swraid() == 1 {
		// Machine should have RAID. Skip machines which have less than two WWNs
		lenOfWwnSlice := len(host.Spec.RootDeviceHints.Raid.WWN)
		if lenOfWwnSlice < 2 {
			mapOfSkipReasons["machine-should-use-swraid-but-not-enough-RAID-WWNs-in-hbmh"]++
			return true
		}
		return false
	}
	// Machine should have no RAID.
	if host.Spec.RootDeviceHints.WWN == "" {
		mapOfSkipReasons["machine-should-use-no-swraid-and-no-non-raid-WWN-in-hbmh"]++
		return true
	}
	return false
}

func reasonString(mapOfSkipReasons map[string]int, unusedHostsCounter int) string {
	reasons := make([]string, 0, len(mapOfSkipReasons))
	keys := slices.Sorted(maps.Keys(mapOfSkipReasons))
	for _, key := range keys {
		value := mapOfSkipReasons[key]
		if value == 0 {
			continue
		}
		reasons = append(reasons, fmt.Sprintf("%s: %d", key, value))
	}
	return fmt.Sprintf("No available host of %d found: %s", unusedHostsCounter, strings.Join(reasons, ", "))
}

func (s *Service) reconcileLoadBalancerAttachment(ctx context.Context, host *infrav1.HetznerBareMetalHost) error {
	if s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer == nil {
		return nil
	}

	// check whether IPs of host have been added as load balancer targets already.
	var foundIPv4 bool
	var foundIPv6 bool

	if conditions.IsTrue(s.scope.BareMetalMachine, infrav1.HetznerBareMetalMachineServerAvailableCondition) {
		// The status may be slightly outdated but that is acceptable as this check
		// is only a safeguard against unexpected changes (e.g. a user manually removing a target).
		// In the vast majority of reconciles there is nothing to do, so we skip the extra API call
		// to fetch the live load-balancer targets.
		for _, target := range s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.Target {
			if target.Type == infrav1.LoadBalancerTargetTypeIP {
				switch target.IP {
				case host.Status.IPv4:
					foundIPv4 = true
				case host.Status.IPv6:
					foundIPv6 = true
				}
			}
		}
	} else {
		// use the HCloud API.
		clusterTagKey := s.scope.HetznerCluster.ClusterTagKey()
		opts := hcloud.LoadBalancerListOpts{
			ListOpts: hcloud.ListOpts{
				LabelSelector: utils.LabelsToLabelSelector(map[string]string{
					clusterTagKey: string(infrav1.ResourceLifecycleOwned),
				}),
			},
		}

		loadBalancers, err := s.scope.HCloudClient.ListLoadBalancers(ctx, opts)
		if err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, s.scope.EventRecorder, err, "ListLoadBalancers")
			return fmt.Errorf("failed to list load balancers: %w", err)
		}

		if len(loadBalancers) != 1 {
			return fmt.Errorf("found %v loadbalancers in HCloud", len(loadBalancers))
		}

		lb := loadBalancers[0]

		// This should never be the case: the label selector is cluster-scoped,
		// so the only LB it can return is the one we own.
		if lb.ID != s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID {
			return fmt.Errorf("mismatch between the owned loadbalancer ID (%d) and the one specified in HetznerCluster.Status.ControlPlaneLoadBalancer.ID (%d)", lb.ID, s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID)
		}

		for _, target := range lb.Targets {
			if target.Type != hcloud.LoadBalancerTargetTypeIP || target.IP == nil {
				continue
			}
			switch target.IP.IP {
			case host.Status.IPv4:
				foundIPv4 = true
			case host.Status.IPv6:
				foundIPv6 = true
			}
		}
	}

	// The configured address family decides which of the host's addresses belong on the
	// load balancer. An address of the family that is not selected but is still attached
	// is stale and gets detached again. That happens when the address family of an
	// existing cluster is changed.
	//
	// An address the host does not have cannot be attached and is not stale either, so an
	// address that is missing or unusable is never wanted.
	lbSpec := s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer
	hostIPv4 := attachableIP(host.Status.IPv4)
	hostIPv6 := attachableIP(host.Status.IPv6)
	wantIPv4 := lbSpec.WantsIPv4() && hostIPv4 != ""
	wantIPv6 := lbSpec.WantsIPv6() && hostIPv6 != ""

	addressesToAttach := make([]string, 0, 2)
	if wantIPv4 && !foundIPv4 {
		addressesToAttach = append(addressesToAttach, hostIPv4)
	}
	if wantIPv6 && !foundIPv6 {
		addressesToAttach = append(addressesToAttach, hostIPv6)
	}

	// An address can only be found as a target if it is one, so it is usable here.
	addressesToDetach := make([]string, 0, 2)
	if !wantIPv4 && foundIPv4 {
		addressesToDetach = append(addressesToDetach, host.Status.IPv4)
	}
	if !wantIPv6 && foundIPv6 {
		addressesToDetach = append(addressesToDetach, host.Status.IPv6)
	}

	// Nothing to do, which is the case in the vast majority of reconciles.
	if len(addressesToAttach) == 0 && len(addressesToDetach) == 0 {
		return nil
	}

	lb := &hcloud.LoadBalancer{ID: s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID}

	for _, ip := range addressesToDetach {
		if err := s.scope.HCloudClient.DeleteIPTargetOfLoadBalancer(ctx, lb, net.ParseIP(ip)); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, s.scope.EventRecorder, err, "DeleteIPTargetOfLoadBalancer")
			// The address is no longer a target, which is the state we want, so carry on
			// with the next address instead of giving up on it.
			if strings.Contains(err.Error(), "load_balancer_target_not_found") {
				continue
			}
			return fmt.Errorf("failed to remove IP %q as target of load balancer: %w", ip, err)
		}
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerCluster,
			corev1.EventTypeNormal,
			"DeletedIPTargetOfLoadBalancer",
			"Deleted IP %q of server %d as target of the loadbalancer %v, it is not part of the configured address family %q",
			ip, host.Spec.ServerID, s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID, s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.TargetAddressFamilyOrDefault(),
		)
	}

	if len(addressesToAttach) == 0 {
		return nil
	}

	// For non-KCP control planes, we skip the kube-apiserver health gate because
	// MachineAPIServerPodHealthyCondition is KubeadmControlPlane-specific.
	apiServerPodHealthy := !s.scope.Cluster.Spec.ControlPlaneRef.IsDefined() ||
		s.scope.Cluster.Spec.ControlPlaneRef.Kind != "KubeadmControlPlane" ||
		conditions.IsTrue(s.scope.Machine, controlplanev1.KubeadmControlPlaneMachineAPIServerPodHealthyCondition)

	// Attach only nodes with a healthy kube-apiserver once the load balancer already has a target.
	if len(s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.Target) > 0 && !apiServerPodHealthy {
		deprecatedv1beta1conditions.MarkFalse(
			s.scope.BareMetalMachine,
			infrav1.ServerAvailableV1Beta1Condition,
			"WaitingForAPIServer",
			clusterv1.ConditionSeverityInfo,
			"Waiting for API server pod to become healthy before attaching to load balancer",
		)
		conditions.Set(s.scope.BareMetalMachine, metav1.Condition{
			Type:    infrav1.HetznerBareMetalMachineServerAvailableCondition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerBareMetalMachineWaitingForAPIServerReason,
			Message: "Waiting for API server pod to become healthy before attaching to load balancer",
		})
		return &scope.RequeueAfterError{RequeueAfter: requeueAfter}
	}

	for _, ip := range addressesToAttach {
		opts := hcloud.LoadBalancerAddIPTargetOpts{
			IP: net.ParseIP(ip),
		}

		if err := s.scope.HCloudClient.AddIPTargetToLoadBalancer(ctx, opts, lb); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, s.scope.EventRecorder, err, "AddIPTargetToLoadBalancer")
			// The address is already a target, which is the state we want, so carry on
			// with the next address instead of giving up on it.
			if hcloud.IsError(err, hcloud.ErrorCodeTargetAlreadyDefined) {
				continue
			}
			return fmt.Errorf("failed to add IP %q as target to load balancer: %w", ip, err)
		}
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerCluster,
			corev1.EventTypeNormal,
			"AddedIPAsTargetToLoadBalancer",
			"Added IP %q of server %d as targets to the loadbalancer %v",
			ip, host.Spec.ServerID, s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID,
		)
	}

	return nil
}

// attachableIP returns the address unchanged if the HCloud API can accept it as an ip
// target, and the empty string otherwise. The API takes a parsed address, so a value that
// does not parse would reach it as nil. Treating it as a missing address instead keeps
// that out of the request and lets the reconcile continue with the other address.
func attachableIP(address string) string {
	if net.ParseIP(address) == nil {
		return ""
	}
	return address
}

func (s *Service) removeAttachedServerOfLoadBalancer(ctx context.Context, host *infrav1.HetznerBareMetalHost) error {
	lb := &hcloud.LoadBalancer{ID: s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID}

	// remove host IPv4 as target
	if host.Status.IPv4 != "" {
		if err := s.scope.HCloudClient.DeleteIPTargetOfLoadBalancer(ctx, lb, net.ParseIP(host.Status.IPv4)); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, s.scope.EventRecorder, err, "DeleteIPTargetOfLoadBalancer")
			// ignore not found errors
			if !strings.Contains(err.Error(), "load_balancer_target_not_found") {
				return fmt.Errorf("failed to remove IPv4 %v as target of load balancer: %w", host.Status.IPv4, err)
			}
		}
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerCluster,
			corev1.EventTypeNormal,
			"DeletedIPTargetOfLoadBalancer",
			"Deleted IPv4 %q of server %d as targets of the loadbalancer %v",
			host.Status.IPv4, host.Spec.ServerID, s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID,
		)
	}

	// remove host IPv6 as target
	if host.Status.IPv6 != "" {
		if err := s.scope.HCloudClient.DeleteIPTargetOfLoadBalancer(ctx, lb, net.ParseIP(host.Status.IPv6)); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, s.scope.EventRecorder, err, "DeleteIPTargetOfLoadBalancer")
			// ignore not found errors
			if !strings.Contains(err.Error(), "load_balancer_target_not_found") {
				return fmt.Errorf("failed to remove IPv6 %v as target of load balancer: %w", host.Status.IPv6, err)
			}
		}
		s.scope.EventRecorder.Eventf(
			s.scope.HetznerCluster,
			corev1.EventTypeNormal,
			"DeletedTargetOfLoadBalancer",
			"Deleted IPv6 %q of server %d as targets of the loadbalancer %v",
			host.Status.IPv6, host.Spec.ServerID, s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID,
		)
	}
	return nil
}

func getLabelSelector(hbmm *infrav1.HetznerBareMetalMachine) labels.Selector {
	labelSelector := labels.NewSelector()
	var reqs labels.Requirements

	hostSelector := ptr.Deref(hbmm.Spec.HostSelector, infrav1.HostSelector{})
	for labelKey, labelVal := range hostSelector.MatchLabels {
		r, err := labels.NewRequirement(labelKey, selection.Equals, []string{labelVal})
		if err == nil { // ignore invalid host selector
			reqs = append(reqs, *r)
		}
	}
	for _, req := range hostSelector.MatchExpressions {
		lowercaseOperator := selection.Operator(strings.ToLower(string(req.Operator)))
		r, err := labels.NewRequirement(req.Key, lowercaseOperator, req.Values)
		if err == nil { // ignore invalid host selector
			reqs = append(reqs, *r)
		}
	}

	return labelSelector.Add(reqs...)
}

func (s *Service) setProviderID(ctx context.Context) error {
	// nothing to do if providerID is set
	if s.scope.BareMetalMachine.Spec.ProviderID != "" {
		s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhaseRunning
		return nil
	}

	// providerID is based on the ID of the host machine
	host, _, err := s.getAssociatedHostAndPatchHelper(ctx)
	if err != nil {
		return fmt.Errorf("failed to get host: %w", err)
	}

	if host == nil {
		err := s.scope.SetRemediateMachineAnnotationToDeleteMachine(ctx, "setProviderID failed: host not found")
		if err != nil {
			return err
		}
		return fmt.Errorf("host not found for machine %q", s.scope.Machine.Name)
	}

	if host.Status.ProvisioningState != infrav1.StateProvisioned {
		s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhaseProvisioning
		// no need for requeue error since host update will trigger a reconciliation
		return nil
	}
	s.scope.BareMetalMachine.Spec.ProviderID = generateProviderID(s.scope.HetznerCluster, host.Spec.ServerID)
	s.scope.BareMetalMachine.Status.Phase = clusterv1.MachinePhaseRunning

	return nil
}

// setReferencesOnHost will ensure the host is set to link to this HetznerBareMetalMachine.
func (s *Service) setReferencesOnHost(host *infrav1.HetznerBareMetalHost) {
	// set consumer ref if it is nil or pointing to another HetznerBareMetalMachine
	if !host.Spec.ConsumerRef.IsDefined() || host.Spec.ConsumerRef.Name != s.scope.BareMetalMachine.Name {
		host.Spec.ConsumerRef = infrav1.HetznerBareMetalHostConsumerReference{
			Kind:     "HetznerBareMetalMachine",
			Name:     s.scope.BareMetalMachine.Name,
			APIGroup: infrav1.GroupVersion.Group,
		}
	}
	// set owner ref
	host.OwnerReferences = s.setOwnerRef(host.OwnerReferences)
}

func (s *Service) updateMachineAddresses(host *infrav1.HetznerBareMetalHost) {
	// Once a machine has an InternalIP/ExternalIP address with the (invalid) CIDR suffix still
	// attached, keep computing it the same historical, incorrect way for the rest of its
	// lifetime. This avoids silently changing status.addresses of already-running machines,
	// which lives only in the management cluster (it has no effect on the workload cluster or
	// its CNI), but could still surprise management-cluster automation that reads this field.
	hasOldStyle := hasOldStyleIPAddress(s.scope.BareMetalMachine.Status.Addresses)
	addrs := nodeAddresses(host, s.scope.Name(), hasOldStyle)

	bareMetalMachineOld := s.scope.BareMetalMachine.DeepCopy()

	s.scope.BareMetalMachine.Status.Addresses = addrs

	// Update lastUpdated when status changed
	if !equality.Semantic.DeepEqual(s.scope.BareMetalMachine.Status, bareMetalMachineOld.Status) {
		now := metav1.Now()
		s.scope.BareMetalMachine.Status.LastUpdated = now
	}
}

// setOwnerRef adds an owner reference of this HetznerBareMetalMachine.
func (s *Service) setOwnerRef(refList []metav1.OwnerReference) []metav1.OwnerReference {
	return setOwnerRefInList(refList, s.scope.BareMetalMachine.TypeMeta, s.scope.BareMetalMachine.ObjectMeta)
}

// setOwnerRefInList adds an owner reference of a Kubernetes object.
func setOwnerRefInList(refList []metav1.OwnerReference, objType metav1.TypeMeta, objMeta metav1.ObjectMeta) []metav1.OwnerReference {
	isController := true
	index, found := utils.FindOwnerRefFromList(refList, objMeta.Name, objType.Kind, objType.APIVersion)
	if !found {
		// set new owner ref
		refList = append(refList, metav1.OwnerReference{
			APIVersion: objType.APIVersion,
			Kind:       objType.Kind,
			Name:       objMeta.Name,
			UID:        objMeta.UID,
			Controller: ptr.To(isController),
		})
	} else {
		// update existing owner ref because the UID and the APIVersion might change due to move or version upgrade
		refList[index].APIVersion = objType.APIVersion
		refList[index].UID = objMeta.UID
		refList[index].Controller = ptr.To(isController)
	}
	return refList
}

// removeOwnerRef removes the owner reference of this BareMetalMachine.
func (s *Service) removeOwnerRef(refList []metav1.OwnerReference) []metav1.OwnerReference {
	name := s.scope.BareMetalMachine.Name
	kind := s.scope.BareMetalMachine.Kind
	apiVersion := s.scope.BareMetalMachine.APIVersion
	return utils.RemoveOwnerRefFromList(refList, name, kind, apiVersion)
}

// ensureMachineAnnotation makes sure the machine has an annotation that references the
// host and uses the API to update the machine if necessary.
func (s *Service) ensureMachineAnnotation(host *infrav1.HetznerBareMetalHost) {
	annotations := s.scope.BareMetalMachine.GetAnnotations()
	updatedAnnotations := updateHostAnnotation(annotations, hostKey(host), s.scope.Logger)
	s.scope.BareMetalMachine.SetAnnotations(updatedAnnotations)
}

func updateHostAnnotation(annotations map[string]string, hostKey string, log logr.Logger) map[string]string {
	if annotations == nil {
		annotations = make(map[string]string)
	}

	existing, ok := annotations[infrav1.HostAnnotation]
	if ok {
		if existing == hostKey {
			return annotations
		}
		log.V(1).Info("Warning: found stray annotation for host on machine - overwriting", "current annotation", existing)
	}
	annotations[infrav1.HostAnnotation] = hostKey
	return annotations
}

func ensureClusterLabel(host *infrav1.HetznerBareMetalHost, clusterName string) {
	// set cluster label on host
	if host.Labels == nil {
		host.Labels = make(map[string]string)
	}
	host.Labels[clusterv1.ClusterNameLabel] = clusterName
}

// hasOldStyleIPAddress returns true if addrs contains an InternalIP entry whose address still
// carries a CIDR suffix (e.g. "/26"). Only the historical, uncorrected logic ever produces such
// an address - it unconditionally uses InternalIP and never strips the suffix - so this reflects
// which logic last computed the address, not merely that some address is present. ExternalIP
// never needs checking: the old logic never produces it, and the corrected logic always strips
// the suffix, so an ExternalIP address is never old-style.
func hasOldStyleIPAddress(addrs []clusterv1.MachineAddress) bool {
	for _, addr := range addrs {
		if addr.Type == clusterv1.MachineInternalIP && strings.Contains(addr.Address, "/") {
			return true
		}
	}
	return false
}

// nodeAddresses returns a slice of clusterv1.MachineAddress objects for a given host.
//
// If hasOldStyle is true, NIC IPs are reported verbatim (including any CIDR suffix from
// `ip addr show`) and always classified as InternalIP, matching the historical behavior. This
// keeps already-running machines from silently changing their reported address type.
// If hasOldStyle is false, the CIDR suffix is stripped and each address is classified as
// ExternalIP or InternalIP depending on whether it is a public or private IP.
func nodeAddresses(host *infrav1.HetznerBareMetalHost, bareMetalMachineName string, hasOldStyle bool) []clusterv1.MachineAddress {
	// if there are no hw details, return
	if host.Status.HardwareDetails == nil {
		return nil
	}

	addrs := make([]clusterv1.MachineAddress, 0, len(host.Status.HardwareDetails.NIC)+2)

	for _, nic := range host.Status.HardwareDetails.NIC {
		if nic.IP == "" {
			continue
		}

		if hasOldStyle {
			addrs = append(addrs, clusterv1.MachineAddress{
				Type:    clusterv1.MachineInternalIP,
				Address: nic.IP,
			})
			continue
		}

		// `ip addr show` reports addresses in CIDR notation (e.g. "10.0.0.5/26").
		// Machine.status.addresses is documented to hold a bare IP address, so drop the prefix length.
		ip, _, _ := strings.Cut(nic.IP, "/")
		addrs = append(addrs, clusterv1.MachineAddress{
			Type:    machineAddressType(ip),
			Address: ip,
		})
	}

	// Add hostname == bareMetalMachineName as well
	addrs = append(
		addrs,
		clusterv1.MachineAddress{
			Type:    clusterv1.MachineHostName,
			Address: bareMetalMachineName,
		},
		clusterv1.MachineAddress{
			Type:    clusterv1.MachineInternalDNS,
			Address: bareMetalMachineName,
		},
	)

	return addrs
}

// machineAddressType classifies a bare metal NIC address as external (public,
// routable) or internal (private, e.g. RFC1918/ULA), mirroring the
// distinction made for hcloud servers in pkg/services/hcloud/server/server.go.
func machineAddressType(address string) clusterv1.MachineAddressType {
	ip := net.ParseIP(address)
	if ip == nil || ip.IsPrivate() {
		return clusterv1.MachineInternalIP
	}
	return clusterv1.MachineExternalIP
}

// consumerRefMatches returns a boolean based on whether the consumer reference and bare metal machine metadata match.
// The consumer ref has no namespace, as the host and the consuming HetznerBareMetalMachine always live in the same namespace.
func consumerRefMatches(consumer *infrav1.HetznerBareMetalHostConsumerReference, bmMachine *infrav1.HetznerBareMetalMachine) bool {
	if consumer.Name != bmMachine.Name {
		return false
	}
	if consumer.Kind != bmMachine.Kind {
		return false
	}
	if consumer.APIGroup != bmMachine.GroupVersionKind().Group {
		return false
	}
	return true
}

// returns "namespace/hbmh-name". Note: The namespace gets ignored, as cross-namespace references
// are not allowed. We should update the format.
func hostKey(host *infrav1.HetznerBareMetalHost) string {
	return host.GetNamespace() + "/" + host.GetName()
}

func checkForRequeueError(err error, errMessage string) (res reconcile.Result, reterr error) {
	if err == nil {
		return res, nil
	}
	var requeueError *scope.RequeueAfterError
	if ok := errors.As(err, &requeueError); ok {
		return reconcile.Result{Requeue: true, RequeueAfter: requeueError.GetRequeueAfter()}, nil
	}

	return reconcile.Result{}, fmt.Errorf("%s: %w", errMessage, err)
}

func analyzePatchError(err error, ignoreNotFound bool) error {
	if apierrors.IsConflict(err) {
		return &scope.RequeueAfterError{}
	}
	if apierrors.IsNotFound(err) && ignoreNotFound {
		return nil
	}
	return err
}

// generateProviderID returns the providerID for the given machine. It uses the old format
// (hcloud://bm-NNNN) by default. If the annotation
// `capi.syself.com/use-hrobot-provider-id-for-baremetal` on the HetznerCluster is set to "true"
// (case-insensitive), then `hrobot://` is used.
func generateProviderID(hetznerCluster *infrav1.HetznerCluster, serverNumber int64) string {
	annotationValue := strings.TrimSpace(hetznerCluster.Annotations[infrav1.UseHrobotProviderIDForBaremetalAnnotation])
	if strings.EqualFold(annotationValue, "true") {
		return fmt.Sprintf("%s%d", prefixRobotNew, serverNumber)
	}
	return fmt.Sprintf("%s%d", prefixRobotLegacy, serverNumber)
}
