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

// Package loadbalancer implements the lifecycle of HCloud load balancers.
package loadbalancer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta2conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions/v1beta2"
	"sigs.k8s.io/cluster-api/util/record"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
	"github.com/syself/cluster-api-provider-hetzner/pkg/scope"
	hcloudutil "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/util"
	"github.com/syself/cluster-api-provider-hetzner/pkg/utils"
)

// Service is a struct with the cluster scope to reconcile load balancers.
type Service struct {
	scope *scope.ClusterScope
}

// NewService creates a new service object.
func NewService(scope *scope.ClusterScope) *Service {
	return &Service{scope: scope}
}

// ErrNoLoadBalancerAvailable indicates that no available load balancer could be fond.
var ErrNoLoadBalancerAvailable = fmt.Errorf("no available load balancer")

// ErrControlPlaneEndpointNotSet indicates that hetznercluster.spec.controlPlaneEndpoint is not set.
var ErrControlPlaneEndpointNotSet = errors.New("hetznercluster.spec.controlPlaneEndpoint is not set")

// Reconcile implements the life cycle of HCloud load balancers.
func (s *Service) Reconcile(ctx context.Context) (reconcile.Result, error) {
	// delete the deprecated condition from existing cluster objects
	v1beta1conditions.Delete(s.scope.HetznerCluster, infrav1.DeprecatedLoadBalancerAttachedToNetworkCondition)

	if !s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Enabled {
		return reconcile.Result{}, nil
	}

	log := s.scope.WithValues("reconciler", "load balancer")

	// find load balancer
	lb, err := s.findLoadBalancer(ctx)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to find load balancer: %w", err)
	}

	if lb == nil {
		if s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Name != nil {
			// fixed name is set - we expect a load balancer with this name to exist
			lb, err = s.ownExistingLoadBalancer(ctx)
			if err != nil {
				// if load balancer is not found even though we expect it to exist, wait and reconcile until user creates it
				if errors.Is(err, ErrNoLoadBalancerAvailable) {
					return reconcile.Result{RequeueAfter: 1 * time.Minute}, nil
				}
				return reconcile.Result{}, fmt.Errorf("failed to own existing load balancer (name=%s): %w", *s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Name, err)
			}
		} else {
			lb, err = s.createLoadBalancer(ctx)
			if err != nil {
				if errors.Is(err, ErrControlPlaneEndpointNotSet) {
					// When an external ControlPlane Provider gets used (Kamaji), it might
					// need some time until the endpoint is available.
					err = fmt.Errorf("requeue, waiting for control-plane endpoint to be set: %w",
						err)
					v1beta1conditions.MarkFalse(
						s.scope.HetznerCluster,
						infrav1.LoadBalancerReadyCondition,
						"MissingControlPlaneEndpoint",
						clusterv1beta1.ConditionSeverityWarning,
						"%s",
						err.Error(),
					)

					v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
						Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
						Status:  metav1.ConditionFalse,
						Reason:  infrav1.HetznerClusterLoadBalancerMissingControlPlaneEndpointV1Beta2Reason,
						Message: err.Error(),
					})

					s.scope.Info(err.Error())
					return reconcile.Result{RequeueAfter: 10 * time.Second}, nil
				}
				return reconcile.Result{}, fmt.Errorf("failed to create load balancer: %w", err)
			}
		}
	}

	s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer = statusFromHCloudLB(lb, s.scope.HetznerCluster.Status.Network != nil, kubeAPIServicePortFromSpec(s.scope.HetznerCluster), log)

	// check whether load balancer name, algorithm or type has been changed
	if err := s.reconcileLBProperties(ctx, lb); err != nil {
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.LoadBalancerUpdateFailedReason,
			clusterv1beta1.ConditionSeverityWarning,
			"%s",
			err.Error(),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerMissingControlPlaneEndpointV1Beta2Reason,
			Message: err.Error(),
		})

		return reconcile.Result{}, fmt.Errorf("failed to reconcile load balancer properties: %w", err)
	}

	if err := s.reconcileNetworkAttachement(ctx, lb); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to reconcile network attachment: %w", err)
	}

	if res, err := s.reconcileServices(ctx, lb); err != nil {
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.LoadBalancerServiceSyncFailedReason,
			clusterv1beta1.ConditionSeverityWarning,
			"%s",
			err.Error(),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerSyncingServicesFailedV1Beta2Reason,
			Message: err.Error(),
		})

		return reconcile.Result{}, fmt.Errorf("failed to reconcile services: %w", err)
	} else if res != (reconcile.Result{}) {
		return res, nil
	}

	v1beta1conditions.MarkTrue(s.scope.HetznerCluster, infrav1.LoadBalancerReadyCondition)

	v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
		Type:   infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
		Status: metav1.ConditionTrue,
		Reason: string(infrav1.HetznerClusterLoadBalancerReadyV1Beta2Reason),
	})

	return reconcile.Result{}, nil
}

func (s *Service) reconcileNetworkAttachement(ctx context.Context, lb *hcloud.LoadBalancer) error {
	// nothing to do if already attached to network
	if len(lb.PrivateNet) > 0 {
		return nil
	}

	// nothing to do if no network is specified
	if !s.scope.HetznerCluster.Spec.HCloudNetwork.Enabled {
		return nil
	}

	// attach load balancer to network
	if s.scope.HetznerCluster.Status.Network == nil {
		err := fmt.Errorf("no network found in object status")
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.NetworkAttachFailedReason,
			clusterv1beta1.ConditionSeverityWarning,
			"%s",
			err.Error(),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerAttachingToNetworkFailedV1Beta2Reason,
			Message: err.Error(),
		})

		// no need to return error, as once the network is added it will be added to the status which triggers
		// another reconcile loop
		return nil
	}

	opts := hcloud.LoadBalancerAttachToNetworkOpts{
		Network: &hcloud.Network{ID: s.scope.HetznerCluster.Status.Network.ID},
	}

	if err := s.scope.HCloudClient.AttachLoadBalancerToNetwork(ctx, lb, opts); err != nil {
		hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "AttachLoadBalancerToNetwork")

		// In case lb is already attached don't raise an error
		if hcloud.IsError(err, hcloud.ErrorCodeLoadBalancerAlreadyAttached) {
			return nil
		}

		err = fmt.Errorf("failed to attach load balancer to network: %w", err)

		record.Warnf(s.scope.HetznerCluster, "FailedAttachLoadBalancer", err.Error())
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.NetworkAttachFailedReason,
			clusterv1beta1.ConditionSeverityError,
			"%s",
			err.Error(),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerAttachingToNetworkFailedV1Beta2Reason,
			Message: err.Error(),
		})

		return err
	}

	return nil
}

func (s *Service) reconcileLBProperties(ctx context.Context, lb *hcloud.LoadBalancer) error {
	var multierr error
	lbSpec := s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer

	// check if type has been updated
	if lbSpec.Type != lb.LoadBalancerType.Name {
		opts := hcloud.LoadBalancerChangeTypeOpts{LoadBalancerType: &hcloud.LoadBalancerType{Name: lbSpec.Type}}
		if err := s.scope.HCloudClient.ChangeLoadBalancerType(ctx, lb, opts); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "ChangeLoadBalancerType")
			multierr = errors.Join(multierr, fmt.Errorf("failed to change load balancer type: %w", err))
		} else {
			record.Eventf(s.scope.HetznerCluster, "ChangeLoadBalancerType", "Changed load balancer type")
		}
	}

	// check if algorithm has been updated
	if string(lbSpec.Algorithm) != string(lb.Algorithm.Type) {
		opts := hcloud.LoadBalancerChangeAlgorithmOpts{Type: hcloud.LoadBalancerAlgorithmType(lbSpec.Algorithm)}
		if err := s.scope.HCloudClient.ChangeLoadBalancerAlgorithm(ctx, lb, opts); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "ChangeLoadBalancerAlgorithm")
			multierr = errors.Join(multierr, fmt.Errorf("failed to change load balancer algorithm: %w", err))
		} else {
			record.Eventf(s.scope.HetznerCluster, "ChangeLoadBalancerAlgorithm", "Changed load balancer algorithm")
		}
	}

	// check if name has been updated
	if lbSpec.Name != nil && *lbSpec.Name != lb.Name {
		opts := hcloud.LoadBalancerUpdateOpts{Name: *lbSpec.Name}
		if _, err := s.scope.HCloudClient.UpdateLoadBalancer(ctx, lb, opts); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "UpdateLoadBalancer")
			multierr = errors.Join(multierr, fmt.Errorf("failed to update load balancer name: %w", err))
		} else {
			record.Eventf(s.scope.HetznerCluster, "ChangeLoadBalancerName", "Changed load balancer name")
		}
	}

	return multierr
}

func (s *Service) reconcileServices(ctx context.Context, lb *hcloud.LoadBalancer) (reconcile.Result, error) {
	extraServicesSpec := s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.ExtraServices

	wantServiceListenPorts := make([]int, 0, len(extraServicesSpec)+1)
	wantServiceListenPortsMap := make(map[int]infrav1.LoadBalancerServiceSpec, len(extraServicesSpec)+1)

	existingServicesByPort := make(map[int]hcloud.LoadBalancerService, len(lb.Services))
	for _, service := range lb.Services {
		existingServicesByPort[service.ListenPort] = service
	}

	kubeAPIServicePort := kubeAPIServicePortFromSpec(s.scope.HetznerCluster)

	for _, serviceInSpec := range extraServicesSpec {
		wantServiceListenPorts = append(wantServiceListenPorts, serviceInSpec.ListenPort)
		wantServiceListenPortsMap[serviceInSpec.ListenPort] = serviceInSpec
	}

	// add kubeAPI service if the endpoint port is known
	if kubeAPIServicePort != 0 {
		wantServiceListenPorts = append(wantServiceListenPorts, kubeAPIServicePort)
		wantServiceListenPortsMap[kubeAPIServicePort] = infrav1.LoadBalancerServiceSpec{
			Protocol:        "tcp",
			ListenPort:      kubeAPIServicePort,
			DestinationPort: s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Port,
		}
	}

	toCreate, toDelete := utils.DifferenceOfIntSlices(wantServiceListenPorts, slices.Collect(maps.Keys(existingServicesByPort)))

	// Two cases for the kube-API service:
	//   - present without proxy protocol → an existing cluster enabling it: wait until every
	//     control-plane infra machine is annotated, then switch it on in place below.
	//   - absent → create it below from the spec value. The service is only absent when an
	//     existing load balancer is taken over instead of creating a new one, or if the service
	//     got manually deleted.
	existingKubeAPIService, kubeAPIServiceExists := existingServicesByPort[kubeAPIServicePort]
	proxyProtocolAlreadyActive := kubeAPIServiceExists && existingKubeAPIService.Proxyprotocol

	// proxyProtocolShouldGetEnabled: whether proxy protocol should get enabled now.
	// The control-plane infrastructure machines are only checked when the spec wants proxy protocol
	// but the LB service doesn't have it yet. When the service is absent or already has it, no check
	// is made.
	var proxyProtocolShouldGetEnabled bool
	var requeueForProxyProtocol bool
	if s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol && kubeAPIServiceExists && !proxyProtocolAlreadyActive {
		var err error
		proxyProtocolShouldGetEnabled, err = s.scope.AllControlPlaneInfraMachinesAnnotatedForProxyProtocol(ctx)
		if err != nil {
			return reconcile.Result{}, err
		}
		if !proxyProtocolShouldGetEnabled {
			const msg = "waiting for all control-plane machines to be annotated before enabling proxy protocol"
			s.scope.V(1).Info("proxy protocol: not all control-plane infrastructure machines annotated yet, requeueing")
			requeueForProxyProtocol = true

			v1beta1conditions.MarkFalse(
				s.scope.HetznerCluster,
				infrav1.LoadBalancerReadyCondition,
				infrav1.LoadBalancerWaitingToActivateProxyProtocolReason,
				clusterv1beta1.ConditionSeverityInfo,
				msg,
			)

			v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
				Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerClusterLoadBalancerWaitingToActivateProxyProtocolV1Beta2Reason,
				Message: msg,
			})
		}
	}

	// delete services that are no longer in the spec
	var multierr error

	for _, listenPort := range toDelete {
		if err := s.scope.HCloudClient.DeleteServiceFromLoadBalancer(ctx, lb, listenPort); err != nil {
			// return immediately on rate limit
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "DeleteServiceFromLoadBalancer")
			multierr = errors.Join(multierr, fmt.Errorf("failed to delete service from load balancer: %w", err))
			if hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
				return reconcile.Result{}, multierr
			}
		}
	}

	// create services that are in the spec but not yet on the LB
	for i, listenPort := range toCreate {
		proxyProtocol := false
		destinationPort := wantServiceListenPortsMap[listenPort].DestinationPort
		var healthCheck *hcloud.LoadBalancerAddServiceOptsHealthCheck
		if listenPort == kubeAPIServicePort {
			// Proxy protocol and the health check are only relevant for the kube-API service,
			// which is created here straight from the spec values. The annotation checks apply
			// only when turning proxy protocol on, or switching the health check to http, on a
			// service that already exists. healthCheckAddOpts is nil when the spec sets no
			// health check, and the load balancer then uses its default TCP check.
			proxyProtocol = s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol
			healthCheck = healthCheckAddOpts(s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck, destinationPort)
		}
		serviceOpts := hcloud.LoadBalancerAddServiceOpts{
			Protocol:        hcloud.LoadBalancerServiceProtocol(wantServiceListenPortsMap[listenPort].Protocol),
			ListenPort:      &toCreate[i],
			DestinationPort: &destinationPort,
			Proxyprotocol:   &proxyProtocol,
			HealthCheck:     healthCheck,
		}
		if err := s.scope.HCloudClient.AddServiceToLoadBalancer(ctx, lb, serviceOpts); err != nil {
			// return immediately on rate limit
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "AddServiceToLoadBalancer")
			multierr = errors.Join(multierr, fmt.Errorf("failed to add service to load balancer: %w", err))
			if hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
				return reconcile.Result{}, multierr
			}
		} else if listenPort == kubeAPIServicePort {
			// Status.ControlPlaneLoadBalancer was snapshotted from the LB state fetched at the
			// start of Reconcile, before this service was created, so it still shows the old
			// value. Update it now so callers observe the change in this reconcile instead of
			// waiting for the next one (e.g. the next full resync, up to --sync-period later).
			s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ProxyProtocolEnabled = proxyProtocol
		}
	}

	if requeueForProxyProtocol {
		return reconcile.Result{RequeueAfter: 2 * time.Minute}, multierr
	}

	// If proxy protocol is not active yet but should be, activate it in place. HCloud's
	// update_service flips Proxyprotocol on the live service, so the kube-API service is
	// never absent from the LB.
	if proxyProtocolShouldGetEnabled && !proxyProtocolAlreadyActive {
		proxyProtocol := true
		updateOpts := hcloud.LoadBalancerUpdateServiceOpts{Proxyprotocol: &proxyProtocol}
		if err := s.scope.HCloudClient.UpdateServiceOnLoadBalancer(ctx, lb, kubeAPIServicePort, updateOpts); err != nil {
			// return immediately on rate limit
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "UpdateServiceOnLoadBalancer")
			multierr = errors.Join(multierr, fmt.Errorf("failed to update kube-API service on load balancer to enable proxy protocol: %w", err))
			if hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
				return reconcile.Result{}, multierr
			}
		} else {
			s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ProxyProtocolEnabled = true
		}
	}

	// Reconcile the kube-apiserver service health check to the spec. A nil HealthCheck means
	// CAPH does not manage the check, see LoadBalancerSpec.HealthCheck. A service created
	// above already carries the check from its add options, so this only updates a service
	// that existed before this reconcile.
	if desired := s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.HealthCheck; desired != nil {
		// The port the check runs against by default. kubeAPIServicePort below is the port the
		// load balancer listens on, which is a different number.
		kubeAPIDestinationPort := s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Port
		if kubeAPIServiceExists && healthCheckDiffers(existingKubeAPIService.HealthCheck, desired, kubeAPIDestinationPort) {
			// Switching a live service from a tcp check to an http or https check can mark
			// every backend unhealthy at once if the backends do not answer the path yet, which
			// takes the API server offline. So wait until every control-plane infra machine
			// carries the annotation, the same as the proxy-protocol migration: the annotation
			// comes from the new control-plane infra machine template, so the switch happens only
			// once every machine expects an http check. A tcp check, or a change that stays
			// within http, is applied right away.
			if healthCheckMigratesToHTTP(existingKubeAPIService.HealthCheck, desired) {
				allReady, err := s.scope.AllControlPlaneInfraMachinesAnnotatedForHTTPHealthCheck(ctx)
				if err != nil {
					return reconcile.Result{}, errors.Join(multierr, err)
				}

				if !allReady {
					const msg = "waiting for all control-plane machines to be annotated before switching to an http health check"
					s.scope.V(1).Info("http health check: not all control-plane infra machines are annotated yet, keeping the tcp check")

					v1beta1conditions.MarkFalse(
						s.scope.HetznerCluster,
						infrav1.LoadBalancerReadyCondition,
						infrav1.LoadBalancerWaitingToActivateHTTPHealthCheckReason,
						clusterv1beta1.ConditionSeverityInfo,
						msg,
					)

					v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
						Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
						Status:  metav1.ConditionFalse,
						Reason:  infrav1.HetznerClusterLoadBalancerWaitingToActivateHTTPHealthCheckV1Beta2Reason,
						Message: msg,
					})

					return reconcile.Result{RequeueAfter: 2 * time.Minute}, multierr
				}
			}

			updateOpts := hcloud.LoadBalancerUpdateServiceOpts{HealthCheck: healthCheckUpdateOpts(desired, kubeAPIDestinationPort)}
			if err := s.scope.HCloudClient.UpdateServiceOnLoadBalancer(ctx, lb, kubeAPIServicePort, updateOpts); err != nil {
				// return immediately on rate limit
				hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "UpdateServiceOnLoadBalancer")
				multierr = errors.Join(multierr, fmt.Errorf("failed to update kube-API service health check on load balancer: %w", err))
				if hcloud.IsError(err, hcloud.ErrorCodeRateLimitExceeded) {
					return reconcile.Result{}, multierr
				}
			}
		}
	}
	return reconcile.Result{}, multierr
}

// healthCheckAddOpts builds the hcloud health-check options for a new kube-apiserver
// service from the spec. It returns nil when the spec has no health check, so the
// service keeps the load balancer's default TCP check on servicePort.
func healthCheckAddOpts(hc *infrav1.LoadBalancerHealthCheckSpec, servicePort int) *hcloud.LoadBalancerAddServiceOptsHealthCheck {
	f := healthCheckOptsFromSpec(hc, servicePort)
	if f == nil {
		return nil
	}

	opts := &hcloud.LoadBalancerAddServiceOptsHealthCheck{
		Protocol: f.Protocol,
		Port:     f.Port,
		Interval: f.Interval,
		Timeout:  f.Timeout,
		Retries:  f.Retries,
	}
	if f.TLS != nil {
		opts.HTTP = &hcloud.LoadBalancerAddServiceOptsHealthCheckHTTP{
			Domain:      f.Domain,
			Path:        f.Path,
			Response:    f.Response,
			StatusCodes: f.StatusCodes,
			TLS:         f.TLS,
		}
	}
	return opts
}

// healthCheckCreateOpts builds the hcloud health-check options for the kube-apiserver
// service when the load balancer is created. It returns nil when the spec has no health
// check, so the service keeps the load balancer's default TCP check on servicePort.
// Creating the service with its configured check means a new cluster never has to migrate
// the check from tcp to http in place, so it does not depend on the control-plane infra machines
// that only exist once the control-plane endpoint is set.
func healthCheckCreateOpts(hc *infrav1.LoadBalancerHealthCheckSpec, servicePort int) *hcloud.LoadBalancerCreateOptsServiceHealthCheck {
	f := healthCheckOptsFromSpec(hc, servicePort)
	if f == nil {
		return nil
	}

	opts := &hcloud.LoadBalancerCreateOptsServiceHealthCheck{
		Protocol: f.Protocol,
		Port:     f.Port,
		Interval: f.Interval,
		Timeout:  f.Timeout,
		Retries:  f.Retries,
	}
	if f.TLS != nil {
		opts.HTTP = &hcloud.LoadBalancerCreateOptsServiceHealthCheckHTTP{
			Domain:      f.Domain,
			Path:        f.Path,
			Response:    f.Response,
			StatusCodes: f.StatusCodes,
			TLS:         f.TLS,
		}
	}
	return opts
}

// healthCheckUpdateOpts builds the hcloud health-check options for updating an
// existing kube-apiserver service. It mirrors healthCheckAddOpts for the update API.
func healthCheckUpdateOpts(hc *infrav1.LoadBalancerHealthCheckSpec, servicePort int) *hcloud.LoadBalancerUpdateServiceOptsHealthCheck {
	f := healthCheckOptsFromSpec(hc, servicePort)
	if f == nil {
		return nil
	}

	opts := &hcloud.LoadBalancerUpdateServiceOptsHealthCheck{
		Protocol: f.Protocol,
		Port:     f.Port,
		Interval: f.Interval,
		Timeout:  f.Timeout,
		Retries:  f.Retries,
	}
	if f.TLS != nil {
		opts.HTTP = &hcloud.LoadBalancerUpdateServiceOptsHealthCheckHTTP{
			Domain:      f.Domain,
			Path:        f.Path,
			Response:    f.Response,
			StatusCodes: f.StatusCodes,
			TLS:         f.TLS,
		}
	}
	return opts
}

// healthCheckOpts holds the health-check fields shared by the three hcloud option types used
// to create, add and update a load balancer service. Those three types have the same fields
// but are unrelated Go types, so the spec is read once into this struct and then copied into
// whichever one the call needs.
type healthCheckOpts struct {
	Protocol    hcloud.LoadBalancerServiceProtocol
	Port        *int
	Interval    *time.Duration
	Timeout     *time.Duration
	Retries     *int
	Domain      *string
	Path        *string
	Response    *string
	StatusCodes []string
	// TLS is set only for an http or https check, so it also marks whether the HTTP
	// sub-options have to be built at all.
	TLS *bool
}

// healthCheckOptsFromSpec reads the spec into the fields the hcloud option types share. It
// returns nil when the spec has no health check, and the caller then leaves the load balancer's
// own check alone. servicePort is used when the spec sets no port.
func healthCheckOptsFromSpec(hc *infrav1.LoadBalancerHealthCheckSpec, servicePort int) *healthCheckOpts {
	if hc == nil {
		return nil
	}

	port := servicePort
	if hc.Port != nil {
		port = *hc.Port
	}

	protocol, tls := healthCheckProtocolFromSpec(hc.Protocol)
	opts := &healthCheckOpts{
		Protocol: protocol,
		Port:     &port,
		Retries:  hc.Retries,
	}
	if hc.IntervalSeconds != nil {
		interval := time.Duration(*hc.IntervalSeconds) * time.Second
		opts.Interval = &interval
	}
	if hc.TimeoutSeconds != nil {
		timeout := time.Duration(*hc.TimeoutSeconds) * time.Second
		opts.Timeout = &timeout
	}
	if isHTTPHealthCheck(hc.Protocol) {
		opts.Domain = hc.Domain
		opts.Path = hc.Path
		opts.Response = hc.Response
		opts.StatusCodes = hc.StatusCodes
		opts.TLS = &tls
	}
	return opts
}

// healthCheckDiffers reports whether the load balancer's observed health check for
// the kube-apiserver service differs from the spec, so the reconcile calls the API
// only when something actually changed. servicePort is the default when the spec
// leaves the port unset. Fields the spec leaves unset are not compared, because CAPH
// sends only the fields that are set and leaves the rest to the load balancer.
func healthCheckDiffers(observed hcloud.LoadBalancerServiceHealthCheck, desired *infrav1.LoadBalancerHealthCheckSpec, servicePort int) bool {
	if desired == nil {
		return false
	}
	wantPort := servicePort
	if desired.Port != nil {
		wantPort = *desired.Port
	}
	wantProtocol, wantTLS := healthCheckProtocolFromSpec(desired.Protocol)
	if observed.Protocol != wantProtocol || observed.Port != wantPort {
		return true
	}
	if desired.IntervalSeconds != nil && observed.Interval != time.Duration(*desired.IntervalSeconds)*time.Second {
		return true
	}
	if desired.TimeoutSeconds != nil && observed.Timeout != time.Duration(*desired.TimeoutSeconds)*time.Second {
		return true
	}
	if desired.Retries != nil && observed.Retries != *desired.Retries {
		return true
	}
	if isHTTPHealthCheck(desired.Protocol) {
		if observed.HTTP == nil || observed.HTTP.TLS != wantTLS {
			return true
		}
		if desired.Path != nil && observed.HTTP.Path != *desired.Path {
			return true
		}
		if desired.Domain != nil && observed.HTTP.Domain != *desired.Domain {
			return true
		}
		if desired.Response != nil && observed.HTTP.Response != *desired.Response {
			return true
		}
		// Status codes are a set, so compare them sorted. Otherwise the load balancer
		// reporting them back in another order would count as a change and this would
		// call the API on every reconcile.
		if len(desired.StatusCodes) > 0 && !slices.Equal(slices.Sorted(slices.Values(observed.HTTP.StatusCodes)), slices.Sorted(slices.Values(desired.StatusCodes))) {
			return true
		}
	}
	return false
}

// healthCheckProtocolFromSpec returns the health check protocol the Hetzner API expects for
// specProtocol, and whether the check uses TLS. The API accepts only tcp and http as a health
// check protocol. An https check is sent as http with TLS, and the API reports it back the same way.
func healthCheckProtocolFromSpec(specProtocol string) (protocol hcloud.LoadBalancerServiceProtocol, tls bool) {
	if specProtocol == string(hcloud.LoadBalancerServiceProtocolHTTPS) {
		return hcloud.LoadBalancerServiceProtocolHTTP, true
	}
	return hcloud.LoadBalancerServiceProtocol(specProtocol), false
}

// isHTTPHealthCheck reports whether the protocol is one that sends an HTTP request.
func isHTTPHealthCheck(protocol string) bool {
	return protocol == "http" || protocol == "https"
}

// healthCheckMigratesToHTTP reports whether applying desired to a service that currently has the
// observed check switches it from a non-http check (the default tcp) to an http or https check.
// That switch can mark a target that does not answer the path yet as unhealthy, so the caller waits
// for the control-plane rollout before applying it. It compares the live check every time, so this
// is true on every such switch, not only the first one. A change that stays within http, or a
// switch to tcp, returns false, as does a nil desired.
func healthCheckMigratesToHTTP(observed hcloud.LoadBalancerServiceHealthCheck, desired *infrav1.LoadBalancerHealthCheckSpec) bool {
	if desired == nil {
		return false
	}
	return isHTTPHealthCheck(desired.Protocol) && !isHTTPHealthCheck(string(observed.Protocol))
}

func (s *Service) createLoadBalancer(ctx context.Context) (*hcloud.LoadBalancer, error) {
	opts, err := createOptsFromSpec(s.scope.HetznerCluster)
	if err != nil {
		return nil, err
	}
	lb, err := s.scope.HCloudClient.CreateLoadBalancer(ctx, opts)
	if err != nil {
		err = fmt.Errorf("failed to create load balancer: %w", err)
		hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "CreateLoadBalancer")
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.LoadBalancerCreateFailedReason,
			clusterv1beta1.ConditionSeverityError,
			"%s",
			err.Error(),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerCreationFailedV1Beta2Reason,
			Message: err.Error(),
		})

		record.Warnf(s.scope.HetznerCluster, "FailedCreateLoadBalancer", err.Error())

		return nil, err
	}

	record.Eventf(s.scope.HetznerCluster, "CreateLoadBalancer", "Created load balancer")
	return lb, nil
}

func createOptsFromSpec(hc *infrav1.HetznerCluster) (hcloud.LoadBalancerCreateOpts, error) {
	// gather algorithm type
	algorithmType := hc.Spec.ControlPlaneLoadBalancer.Algorithm.HCloudAlgorithmType()

	// Set name
	name := utils.GenerateName(nil, fmt.Sprintf("%s-kube-apiserver-", hc.Name))

	proxyprotocol := hc.Spec.ControlPlaneLoadBalancer.EnableProxyProtocol

	var network *hcloud.Network
	if hc.Status.Network != nil {
		network = &hcloud.Network{ID: hc.Status.Network.ID}
	}

	if hc.Spec.ControlPlaneEndpoint == nil {
		return hcloud.LoadBalancerCreateOpts{}, ErrControlPlaneEndpointNotSet
	}

	listenPort := int(hc.Spec.ControlPlaneEndpoint.Port)
	publicInterface := true
	return hcloud.LoadBalancerCreateOpts{
		LoadBalancerType: &hcloud.LoadBalancerType{Name: hc.Spec.ControlPlaneLoadBalancer.Type},
		Name:             name,
		Algorithm:        &hcloud.LoadBalancerAlgorithm{Type: algorithmType},
		Location:         &hcloud.Location{Name: string(hc.Spec.ControlPlaneLoadBalancer.Region)},
		Network:          network,
		Labels:           map[string]string{hc.ClusterTagKey(): string(infrav1.ResourceLifecycleOwned)},
		PublicInterface:  &publicInterface,
		Services: []hcloud.LoadBalancerCreateOptsService{
			{
				Protocol:        hcloud.LoadBalancerServiceProtocolTCP,
				ListenPort:      &listenPort,
				DestinationPort: &hc.Spec.ControlPlaneLoadBalancer.Port,
				Proxyprotocol:   &proxyprotocol,
				HealthCheck:     healthCheckCreateOpts(hc.Spec.ControlPlaneLoadBalancer.HealthCheck, hc.Spec.ControlPlaneLoadBalancer.Port),
			},
		},
	}, nil
}

// Delete implements the deletion of HCloud load balancers.
func (s *Service) Delete(ctx context.Context) (err error) {
	if s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer == nil {
		// nothing to do
		return nil
	}

	// do not delete a protected load balancer or one that has not been created by this controller
	if s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.Protected || s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Name != nil {
		lb, err := s.findLoadBalancer(ctx)
		if err != nil {
			return fmt.Errorf("failed to find load balancer: %w", err)
		}

		// nothing to do if load balancer is not found
		if lb == nil {
			return nil
		}

		// remove owned label and update
		delete(lb.Labels, s.scope.HetznerCluster.ClusterTagKey())

		if _, err := s.scope.HCloudClient.UpdateLoadBalancer(ctx, lb, hcloud.LoadBalancerUpdateOpts{Labels: lb.Labels}); err != nil {
			hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "UpdateLoadBalancer")
			err = fmt.Errorf("failed to update load balancer to remove the cluster label: %w", err)
			record.Warnf(s.scope.HetznerCluster, "FailedUpdateLoadBalancer", err.Error())
			v1beta1conditions.MarkFalse(
				s.scope.HetznerCluster,
				infrav1.LoadBalancerReadyCondition,
				infrav1.LoadBalancerUpdateFailedReason,
				clusterv1beta1.ConditionSeverityWarning,
				"%s",
				err.Error(),
			)

			v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
				Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerClusterLoadBalancerUpdateFailedV1Beta2Reason,
				Message: err.Error(),
			})

			return err
		}

		// Delete lb information from cluster status
		s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer = nil

		record.Eventf(s.scope.HetznerCluster, "LoadBalancerOwnedLabelRemoved", "removed owned label of load balancer")
		return nil
	}

	if err := s.scope.HCloudClient.DeleteLoadBalancer(ctx, s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer.ID); err != nil {
		hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "DeleteLoadBalancer")
		if hcloud.IsError(err, hcloud.ErrorCodeNotFound) {
			return nil
		}
		err = fmt.Errorf("failed to delete load balancer: %w", err)
		record.Warnf(s.scope.HetznerCluster, "FailedLoadBalancerDelete", err.Error())
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.LoadBalancerDeleteFailedReason,
			clusterv1beta1.ConditionSeverityWarning,
			"%s",
			err.Error(),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerDeletionFailedV1Beta2Reason,
			Message: err.Error(),
		})

		return err
	}

	// Delete lb information from cluster status
	s.scope.HetznerCluster.Status.ControlPlaneLoadBalancer = nil

	record.Eventf(s.scope.HetznerCluster, "DeleteLoadBalancer", "Deleted load balancer")
	return nil
}

func (s *Service) findLoadBalancer(ctx context.Context) (*hcloud.LoadBalancer, error) {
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
		hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "ListLoadBalancers")
		return nil, fmt.Errorf("failed to list load balancers: %w", err)
	}

	if len(loadBalancers) > 1 {
		return nil, fmt.Errorf("found %v loadbalancers in HCloud", len(loadBalancers))
	} else if len(loadBalancers) == 0 {
		return nil, nil
	}

	return loadBalancers[0], nil
}

func (s *Service) ownExistingLoadBalancer(ctx context.Context) (*hcloud.LoadBalancer, error) {
	name := *s.scope.HetznerCluster.Spec.ControlPlaneLoadBalancer.Name
	loadBalancers, err := s.scope.HCloudClient.ListLoadBalancers(ctx, hcloud.LoadBalancerListOpts{Name: name})
	if err != nil {
		hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "ListLoadBalancers")
		return nil, fmt.Errorf("failed to list load balancers: %w", err)
	}

	if len(loadBalancers) > 1 {
		return nil, fmt.Errorf("found %v load balancers in HCloud with name %q", len(loadBalancers), name)
	}

	if len(loadBalancers) == 0 {
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.LoadBalancerFailedToOwnReason,
			clusterv1beta1.ConditionSeverityError,
			"%s",
			fmt.Sprintf("load balancer %q not found", name),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerOwningFailedV1Beta2Reason,
			Message: fmt.Sprintf("load balancer %q not found", name),
		})

		return nil, ErrNoLoadBalancerAvailable
	}

	lb := loadBalancers[0]

	for label := range lb.Labels {
		if strings.HasPrefix(label, infrav1.NameHetznerProviderOwned) {
			v1beta1conditions.MarkFalse(
				s.scope.HetznerCluster,
				infrav1.LoadBalancerReadyCondition,
				infrav1.LoadBalancerFailedToOwnReason,
				clusterv1beta1.ConditionSeverityError,
				"%s",
				fmt.Sprintf("load balancer %q already owned with label %q", name, label),
			)

			v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
				Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerClusterLoadBalancerOwningFailedV1Beta2Reason,
				Message: fmt.Sprintf("load balancer %q already owned with label %q", name, label),
			})

			return nil, ErrNoLoadBalancerAvailable
		}
	}

	newLabels := make(map[string]string)
	for key, val := range lb.Labels {
		newLabels[key] = val
	}

	newLabels[s.scope.HetznerCluster.ClusterTagKey()] = string(infrav1.ResourceLifecycleOwned)

	lb, err = s.scope.HCloudClient.UpdateLoadBalancer(ctx, lb, hcloud.LoadBalancerUpdateOpts{Labels: newLabels})
	if err != nil {
		hcloudutil.HandleRateLimitExceeded(s.scope.HetznerCluster, err, "UpdateLoadBalancer")
		err = fmt.Errorf("failed to update load balancer: %w", err)
		record.Warnf(s.scope.HetznerCluster, "FailedUpdateLoadBalancer", err.Error())
		v1beta1conditions.MarkFalse(
			s.scope.HetznerCluster,
			infrav1.LoadBalancerReadyCondition,
			infrav1.LoadBalancerFailedToOwnReason,
			clusterv1beta1.ConditionSeverityError,
			"%s",
			err.Error(),
		)

		v1beta2conditions.Set(s.scope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterLoadBalancerReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterLoadBalancerOwningFailedV1Beta2Reason,
			Message: err.Error(),
		})

		return nil, err
	}

	return lb, nil
}

// kubeAPIServicePortFromSpec returns the listen port of the kube-apiserver load balancer service.
// ControlPlaneEndpoint is a pointer in v1beta1; a returned 0 means the port is not known yet.
func kubeAPIServicePortFromSpec(hc *infrav1.HetznerCluster) int {
	if hc.Spec.ControlPlaneEndpoint == nil {
		return 0
	}
	return int(hc.Spec.ControlPlaneEndpoint.Port)
}

// statusFromHCloudLB gets the information of the Hetzner load balancer and returns it in the status object.
func statusFromHCloudLB(lb *hcloud.LoadBalancer, hasNetwork bool, kubeAPIServicePort int, log logr.Logger) *infrav1.LoadBalancerStatus {
	var internalIP string
	if hasNetwork && len(lb.PrivateNet) > 0 {
		internalIP = lb.PrivateNet[0].IP.String()
	}

	targetObjects := make([]infrav1.LoadBalancerTarget, 0, len(lb.Targets))
	for _, target := range lb.Targets {
		switch target.Type {
		case hcloud.LoadBalancerTargetTypeServer:
			targetObjects = append(targetObjects, infrav1.LoadBalancerTarget{
				Type:     infrav1.LoadBalancerTargetTypeServer,
				ServerID: target.Server.Server.ID,
			},
			)
		case hcloud.LoadBalancerTargetTypeIP:
			targetObjects = append(targetObjects, infrav1.LoadBalancerTarget{
				Type: infrav1.LoadBalancerTargetTypeIP,
				IP:   target.IP.IP,
			},
			)
		default:
			log.Info("Unknown load balancer target type - will be ignored", "target type", target.Type)
		}
	}

	var proxyProtocolEnabled bool
	for _, service := range lb.Services {
		if service.ListenPort == kubeAPIServicePort {
			proxyProtocolEnabled = service.Proxyprotocol
			break
		}
	}

	return &infrav1.LoadBalancerStatus{
		ID:                   lb.ID,
		IPv4:                 lb.PublicNet.IPv4.IP.String(),
		IPv6:                 lb.PublicNet.IPv6.IP.String(),
		InternalIP:           internalIP,
		Target:               targetObjects,
		Protected:            lb.Protection.Delete,
		ProxyProtocolEnabled: proxyProtocolEnabled,
	}
}
