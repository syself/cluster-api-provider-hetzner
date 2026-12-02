/*
Copyright 2021 The Kubernetes Authors.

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

// Package controllers implements controller types.
package controllers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
	v1beta2conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions/v1beta2"
	capilabels "sigs.k8s.io/cluster-api/util/labels"
	"sigs.k8s.io/cluster-api/util/predicates"
	"sigs.k8s.io/cluster-api/util/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	infrav1 "github.com/syself/cluster-api-provider-hetzner/api/v1beta1"
	"github.com/syself/cluster-api-provider-hetzner/pkg/scope"
	secretutil "github.com/syself/cluster-api-provider-hetzner/pkg/secrets"
	hcloudclient "github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/client"
	"github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/loadbalancer"
	"github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/network"
	"github.com/syself/cluster-api-provider-hetzner/pkg/services/hcloud/placementgroup"
)

var secretErrorRetryDelay = time.Second * 10

// HetznerClusterReconciler reconciles a HetznerCluster object.
type HetznerClusterReconciler struct {
	client.Client
	RateLimitWaitTime              time.Duration
	APIReader                      client.Reader
	HCloudClientFactory            hcloudclient.Factory
	targetClusterManagersStopCh    map[types.NamespacedName]chan struct{}
	targetClusterManagersLock      sync.Mutex
	TargetClusterManagersWaitGroup *sync.WaitGroup
	WatchFilterValue               string
	DisableCSRApproval             bool

	// Reconcile only this namespace. Only needed for testing
	Namespace string
}

//+kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;clusters/status,verbs=get;list;watch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=hetznerclusters,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=hetznerclusters/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=hetznerclusters/finalizers,verbs=update

// Reconcile manages the lifecycle of a HetznerCluster object.
func (r *HetznerClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (res ctrl.Result, reterr error) {
	log := ctrl.LoggerFrom(ctx)

	if r.Namespace != "" && req.Namespace != r.Namespace {
		// Just for testing, skip reconciling objects from finished tests.
		return ctrl.Result{}, nil
	}
	skipReconciliation, err := shouldSkipReconciliationForNamespace(ctx, r.Client, req.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if skipReconciliation {
		log.Info("Skipping reconciliation for namespace", "namespace", req.Namespace, "annotation", infrav1.SkipNamespaceAnnotation)
		return ctrl.Result{}, nil
	}

	// Fetch the HetznerCluster instance
	hetznerCluster := &infrav1.HetznerCluster{}
	err = r.Get(ctx, req.NamespacedName, hetznerCluster)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}

	log = log.WithValues("HetznerCluster", klog.KObj(hetznerCluster))

	// Fetch the Cluster.
	cluster, err := util.GetOwnerCluster(ctx, r.Client, hetznerCluster.ObjectMeta)
	if err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}

	log = log.WithValues("Cluster", klog.KObj(cluster))
	ctx = ctrl.LoggerInto(ctx, log)

	if cluster == nil {
		log.Info("Cluster Controller has not yet set OwnerRef")
		return reconcile.Result{}, nil
	}

	if annotations.IsPaused(cluster, hetznerCluster) {
		log.Info("HetznerCluster or linked Cluster is marked as paused. Won't reconcile")
		return reconcile.Result{}, nil
	}

	// Create the scope.
	secretManager := secretutil.NewSecretManager(log, r.Client, r.APIReader)
	hcloudToken, hetznerSecret, err := getAndValidateHCloudToken(ctx, req.Namespace, hetznerCluster, secretManager)
	if err != nil {
		return hcloudTokenErrorResult(ctx, err, hetznerCluster, r.Client, infrav1.ClusterV1Beta2SummaryOpts())
	}
	hcloudClient := r.HCloudClientFactory.NewClient(hcloudToken)

	clusterScope, err := scope.NewClusterScope(scope.ClusterScopeParams{
		Client:         r.Client,
		APIReader:      r.APIReader,
		Logger:         log,
		Cluster:        cluster,
		HetznerCluster: hetznerCluster,
		HCloudClient:   hcloudClient,
		HetznerSecret:  hetznerSecret,
	})
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to create scope: %w", err)
	}

	// Always close the scope when exiting this function so we can persist any HetznerCluster changes.
	defer func() {
		if reterr != nil && errors.Is(reterr, hcloudclient.ErrUnauthorized) {
			v1beta1conditions.MarkFalse(hetznerCluster, infrav1.HCloudTokenAvailableCondition, infrav1.HCloudCredentialsInvalidReason, clusterv1beta1.ConditionSeverityError, "wrong hcloud token")
			v1beta2conditions.Set(hetznerCluster, metav1.Condition{
				Type:    infrav1.HCloudTokenAvailableV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HCloudTokenInvalidV1Beta2Reason,
				Message: "wrong hcloud token",
			})
		} else {
			v1beta1conditions.MarkTrue(hetznerCluster, infrav1.HCloudTokenAvailableCondition)
			v1beta2conditions.Set(hetznerCluster, metav1.Condition{
				Type:   infrav1.HCloudTokenAvailableV1Beta2Condition,
				Status: metav1.ConditionTrue,
				Reason: string(infrav1.HCloudTokenAvailableV1Beta2Reason),
			})
		}

		if err := clusterScope.Close(ctx); err != nil {
			res = reconcile.Result{}
			reterr = errors.Join(reterr, err)
		}
	}()

	// delete the deprecated condition from existing cluster objects
	v1beta1conditions.Delete(hetznerCluster, infrav1.DeprecatedRateLimitExceededCondition)

	// check whether rate limit has been reached and if so, then wait.
	if wait := reconcileRateLimit(hetznerCluster, r.RateLimitWaitTime); wait {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// Handle deleted clusters
	if !hetznerCluster.DeletionTimestamp.IsZero() {
		v1beta2conditions.Set(hetznerCluster, metav1.Condition{
			Type:   infrav1.HetznerClusterDeletingV1Beta2Condition,
			Status: metav1.ConditionTrue,
			Reason: infrav1.HetznerClusterDeletingV1Beta2Reason,
		})

		return r.reconcileDelete(ctx, clusterScope)
	}

	// Handle non-deleted clusters
	return r.reconcileNormal(ctx, clusterScope)
}

func (r *HetznerClusterReconciler) reconcileNormal(ctx context.Context, clusterScope *scope.ClusterScope) (ctrl.Result, error) {
	hetznerCluster := clusterScope.HetznerCluster

	// If the HetznerCluster doesn't have our finalizer, add it.
	controllerutil.AddFinalizer(hetznerCluster, infrav1.HetznerClusterFinalizer)
	controllerutil.RemoveFinalizer(hetznerCluster, infrav1.DeprecatedHetznerClusterFinalizer)

	if err := clusterScope.PatchObject(ctx); err != nil {
		return reconcile.Result{}, err
	}

	// set failure domains in status using information in spec
	clusterScope.SetStatusFailureDomain(clusterScope.GetSpecRegion())

	emptyResult := reconcile.Result{}

	infraRes, infraErr := reconcileInfrastructure(ctx, clusterScope)

	// delete deprecated conditions of old clusters
	v1beta1conditions.Delete(clusterScope.HetznerCluster, infrav1.DeprecatedHetznerClusterTargetClusterReadyCondition)

	// The target cluster manager runs the CSR controller (unless DisableCSRApproval is set),
	// which approves the certificate requests of new nodes. Start it even when
	// reconcileInfrastructure failed or asked for a requeue.
	tcmRes, tcmErr := r.reconcileTargetClusterManager(ctx, clusterScope)
	if tcmErr != nil {
		tcmErr = fmt.Errorf("failed to reconcile target cluster manager: %w", tcmErr)
	}

	// Return errors first, because controller-runtime ignores the result when an error is returned.
	if infraErr != nil || tcmErr != nil {
		return reconcile.Result{}, errors.Join(infraErr, tcmErr)
	}
	if infraRes != emptyResult {
		return infraRes, nil
	}
	if tcmRes != emptyResult {
		return tcmRes, nil
	}

	// target cluster is ready
	v1beta1conditions.MarkTrue(hetznerCluster, infrav1.TargetClusterReadyCondition)

	v1beta2conditions.Set(hetznerCluster, metav1.Condition{
		Type:   infrav1.HetznerClusterTargetClusterReadyV1Beta2Condition,
		Status: metav1.ConditionTrue,
		Reason: string(infrav1.HetznerClusterTargetClusterReadyV1Beta2Reason),
	})

	result, err := reconcileWorkloadClusterSecrets(ctx, clusterScope)
	if err != nil {
		reterr := fmt.Errorf("failed to reconcile target secret: %w", err)
		v1beta1conditions.MarkFalse(
			clusterScope.HetznerCluster,
			infrav1.TargetClusterSecretReadyCondition,
			infrav1.TargetSecretSyncFailedReason,
			clusterv1beta1.ConditionSeverityError,
			"%s",
			reterr.Error(),
		)

		v1beta2conditions.Set(hetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterTargetClusterSecretReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterTargetClusterSyncingSecretFailedV1Beta2Reason,
			Message: reterr.Error(),
		})

		return reconcile.Result{}, reterr
	}
	if result != emptyResult {
		return result, nil
	}

	// target cluster secret is ready
	v1beta1conditions.MarkTrue(hetznerCluster, infrav1.TargetClusterSecretReadyCondition)

	v1beta2conditions.Set(hetznerCluster, metav1.Condition{
		Type:   infrav1.HetznerClusterTargetClusterSecretReadyV1Beta2Condition,
		Status: metav1.ConditionTrue,
		Reason: string(infrav1.HetznerClusterTargetClusterSecretReadyV1Beta2Reason),
	})

	return reconcile.Result{}, nil
}

// reconcileInfrastructure reconciles the network, the load balancers and the placement groups, and
// sets the control plane endpoint. It returns as soon as one step fails or asks for a requeue.
func reconcileInfrastructure(ctx context.Context, clusterScope *scope.ClusterScope) (reconcile.Result, error) {
	hetznerCluster := clusterScope.HetznerCluster

	// reconcile the network
	if err := network.NewService(clusterScope).Reconcile(ctx); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to reconcile network for HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	emptyResult := reconcile.Result{}

	// reconcile the load balancers
	res, err := loadbalancer.NewService(clusterScope).Reconcile(ctx)
	if res != emptyResult {
		return res, nil
	}
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to reconcile load balancers for HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	// reconcile the placement groups
	if err := placementgroup.NewService(clusterScope).Reconcile(ctx); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to reconcile placement groups for HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	processControlPlaneEndpoint(hetznerCluster)

	return reconcile.Result{}, nil
}

func processControlPlaneEndpoint(hetznerCluster *infrav1.HetznerCluster) {
	if hetznerCluster.Spec.ControlPlaneLoadBalancer.Enabled {
		if hetznerCluster.Status.ControlPlaneLoadBalancer != nil && hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4 != "<nil>" {
			defaultHost := hetznerCluster.Status.ControlPlaneLoadBalancer.IPv4
			defaultPort := int32(hetznerCluster.Spec.ControlPlaneLoadBalancer.Port) //nolint:gosec // Validation for the port range (1 to 65535) is already done via kubebuilder.

			if hetznerCluster.Spec.ControlPlaneEndpoint == nil {
				hetznerCluster.Spec.ControlPlaneEndpoint = &clusterv1beta1.APIEndpoint{
					Host: defaultHost,
					Port: defaultPort,
				}
			} else {
				if hetznerCluster.Spec.ControlPlaneEndpoint.Host == "" {
					hetznerCluster.Spec.ControlPlaneEndpoint.Host = defaultHost
				}
				if hetznerCluster.Spec.ControlPlaneEndpoint.Port == 0 {
					hetznerCluster.Spec.ControlPlaneEndpoint.Port = defaultPort
				}
			}
			v1beta1conditions.MarkTrue(hetznerCluster, infrav1.ControlPlaneEndpointSetCondition)

			v1beta2conditions.Set(hetznerCluster, metav1.Condition{
				Type:   infrav1.HetznerClusterControlPlaneEndpointSetV1Beta2Condition,
				Status: metav1.ConditionTrue,
				Reason: infrav1.HetznerClusterControlPlaneEndpointSetV1Beta2Reason,
			})

			hetznerCluster.Status.Ready = true
		} else {
			const msg = "enabled LoadBalancer but load balancer not ready yet"
			v1beta1conditions.MarkFalse(hetznerCluster,
				infrav1.ControlPlaneEndpointSetCondition,
				infrav1.ControlPlaneEndpointNotSetReason,
				clusterv1beta1.ConditionSeverityWarning,
				msg)

			v1beta2conditions.Set(hetznerCluster, metav1.Condition{
				Type:    infrav1.HetznerClusterControlPlaneEndpointSetV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerClusterControlPlaneEndpointNotSetV1Beta2Reason,
				Message: msg,
			})

			hetznerCluster.Status.Ready = false
		}
	} else {
		if hetznerCluster.Spec.ControlPlaneEndpoint != nil && hetznerCluster.Spec.ControlPlaneEndpoint.Host != "" && hetznerCluster.Spec.ControlPlaneEndpoint.Port != 0 {
			v1beta1conditions.MarkTrue(hetznerCluster, infrav1.ControlPlaneEndpointSetCondition)

			v1beta2conditions.Set(hetznerCluster, metav1.Condition{
				Type:   infrav1.HetznerClusterControlPlaneEndpointSetV1Beta2Condition,
				Status: metav1.ConditionTrue,
				Reason: infrav1.HetznerClusterControlPlaneEndpointSetV1Beta2Reason,
			})

			hetznerCluster.Status.Ready = true
		} else {
			const msg = "disabled LoadBalancer and not yet provided ControlPlane endpoint"
			v1beta1conditions.MarkFalse(hetznerCluster,
				infrav1.ControlPlaneEndpointSetCondition,
				infrav1.ControlPlaneEndpointNotSetReason,
				clusterv1beta1.ConditionSeverityWarning,
				msg)

			v1beta2conditions.Set(hetznerCluster, metav1.Condition{
				Type:    infrav1.HetznerClusterControlPlaneEndpointSetV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerClusterControlPlaneEndpointNotSetV1Beta2Reason,
				Message: msg,
			})

			hetznerCluster.Status.Ready = false
		}
	}
}

func (r *HetznerClusterReconciler) reconcileDelete(ctx context.Context, clusterScope *scope.ClusterScope) (reconcile.Result, error) {
	hetznerCluster := clusterScope.HetznerCluster

	// wait for all hcloudMachines to be deleted
	machines, _, err := clusterScope.ListMachines(ctx)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to list machines for HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}
	if len(machines) > 0 {
		names := make([]string, len(machines))
		for i, m := range machines {
			names[i] = fmt.Sprintf("machine/%s", m.Name)
		}
		record.Eventf(
			hetznerCluster,
			"WaitingForMachineDeletion",
			"Machines %s still running, waiting with deletion of HetznerCluster",
			strings.Join(names, ", "),
		)
		return reconcile.Result{RequeueAfter: 10 * time.Second}, nil
	}

	secretManager := secretutil.NewSecretManager(clusterScope.Logger, r.Client, r.APIReader)
	// Remove finalizer of secret
	if err := secretManager.ReleaseSecret(ctx, clusterScope.HetznerSecret(), clusterScope.HetznerCluster); err != nil {
		if apierrors.IsConflict(err) {
			clusterScope.Info("conflict in ReleaseSecret, doing a requeue")
			return reconcile.Result{RequeueAfter: time.Second}, nil
		}

		if !apierrors.IsNotFound(err) {
			return reconcile.Result{}, fmt.Errorf("failed to release Hetzner secret: %w", err)
		}
	}

	// Check if rescue ssh secret exists and release it if yes
	if hetznerCluster.Spec.SSHKeys.RobotRescueSecretRef.Name != "" {
		rescueSSHSecretObjectKey := client.ObjectKey{Name: hetznerCluster.Spec.SSHKeys.RobotRescueSecretRef.Name, Namespace: hetznerCluster.Namespace}
		rescueSSHSecret, err := secretManager.ObtainSecret(ctx, rescueSSHSecretObjectKey)
		if err != nil {
			if apierrors.IsConflict(err) {
				clusterScope.Info("conflict in ReleaseSecret, doing a requeue")
				return reconcile.Result{RequeueAfter: time.Second}, nil
			}

			if !apierrors.IsNotFound(err) {
				return reconcile.Result{}, fmt.Errorf("failed to get Rescue SSH secret: %w", err)
			}
		}
		if rescueSSHSecret != nil {
			if err := secretManager.ReleaseSecret(ctx, rescueSSHSecret, clusterScope.HetznerCluster); err != nil {
				if apierrors.IsConflict(err) {
					clusterScope.Info("conflict in ReleaseSecret, doing a requeue")
					return reconcile.Result{RequeueAfter: time.Second}, nil
				}

				if !apierrors.IsNotFound(err) {
					return reconcile.Result{}, fmt.Errorf("failed to release Rescue SSH secret: %w", err)
				}
			}
		}
	}

	// delete load balancers
	if err := loadbalancer.NewService(clusterScope).Delete(ctx); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to delete load balancers for HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	// delete the network
	if err := network.NewService(clusterScope).Delete(ctx); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to delete network for HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	// delete the placement groups
	if err := placementgroup.NewService(clusterScope).Delete(ctx); err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to delete placement groups for HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	// Stop CSR manager
	r.targetClusterManagersLock.Lock()
	defer r.targetClusterManagersLock.Unlock()

	key := types.NamespacedName{
		Namespace: clusterScope.HetznerCluster.Namespace,
		Name:      clusterScope.HetznerCluster.Name,
	}
	if stopCh, ok := r.targetClusterManagersStopCh[key]; ok {
		close(stopCh)
		delete(r.targetClusterManagersStopCh, key)
	}

	// Cluster is deleted so remove the finalizer.
	controllerutil.RemoveFinalizer(clusterScope.HetznerCluster, infrav1.HetznerClusterFinalizer)
	controllerutil.RemoveFinalizer(clusterScope.HetznerCluster, infrav1.DeprecatedHetznerClusterFinalizer)

	return reconcile.Result{}, nil
}

// reconcileRateLimit checks whether a rate limit has been reached and returns whether
// the controller should wait a bit more.
func reconcileRateLimit(setter v1beta1conditions.Setter, rateLimitWaitTime time.Duration) bool {
	condition := v1beta1conditions.Get(setter, infrav1.HetznerAPIReachableCondition)
	if condition != nil && condition.Status == corev1.ConditionFalse {
		if time.Now().Before(condition.LastTransitionTime.Add(rateLimitWaitTime)) {
			// Not yet timed out, reconcile again after timeout.
			// Don't give a more precise requeueAfter value to not reconcile too many
			// objects at the same time.
			return true
		}
		// Wait time is over, we continue.
		v1beta1conditions.MarkTrue(setter, infrav1.HetznerAPIReachableCondition)

		// Also remove the v1beta2 rate limit condition if the type supports it.
		// We are not marking it as false here as we cannot guarantee if rate limit is gone until
		// a request to the HCloud API is made.
		if v1beta2Setter, ok := setter.(v1beta2conditions.Setter); ok {
			if v1beta2conditions.Has(v1beta2Setter, infrav1.HCloudRateLimitExceededV1Beta2Condition) {
				v1beta2conditions.Delete(v1beta2Setter, infrav1.HCloudRateLimitExceededV1Beta2Condition)
			}
		}
	}

	return false
}

func getAndValidateHCloudToken(ctx context.Context, namespace string, hetznerCluster *infrav1.HetznerCluster, secretManager *secretutil.SecretManager) (string, *corev1.Secret, error) {
	// retrieve Hetzner secret
	secretNamspacedName := types.NamespacedName{Namespace: namespace, Name: hetznerCluster.Spec.HetznerSecret.Name}

	hetznerSecret, err := secretManager.AcquireSecret(
		ctx,
		secretNamspacedName,
		hetznerCluster,
		false,
		hetznerCluster.DeletionTimestamp.IsZero(),
	)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil, &secretutil.ResolveSecretRefError{Message: fmt.Sprintf("The Hetzner secret %s does not exist", secretNamspacedName)}
		}
		return "", nil, err
	}

	hcloudToken := string(hetznerSecret.Data[hetznerCluster.Spec.HetznerSecret.Key.HCloudToken])

	// Validate token
	if hcloudToken == "" {
		return "", nil, &secretutil.HCloudTokenValidationError{}
	}

	return hcloudToken, hetznerSecret, nil
}

// hcloudTokenErrorResult handles errors from getAndValidateHCloudToken, setting the appropriate
// v1beta1 HCloudTokenAvailable condition (always) and v1beta2 HCloudTokenAvailable condition (when
// the setter implements v1beta2conditions.Setter). When v1beta2SummaryOpts is non-nil, it also
// computes the Ready v1beta2 summary so early-return paths don't leave it stale.
func hcloudTokenErrorResult(
	ctx context.Context,
	inerr error,
	setter v1beta1conditions.Setter,
	client client.Client,
	v1beta2SummaryOpts []v1beta2conditions.SummaryOption,
) (ctrl.Result, error) {
	res := ctrl.Result{}
	v1beta2Setter, hasV1Beta2 := setter.(v1beta2conditions.Setter)

	switch inerr.(type) {
	// In the event that the reference to the secret is defined, but we cannot find it
	// we requeue the host as we will not know if they create the secret
	// at some point in the future.
	case *secretutil.ResolveSecretRefError:
		v1beta1conditions.MarkFalse(setter,
			infrav1.HCloudTokenAvailableCondition,
			infrav1.HetznerSecretUnreachableReason,
			clusterv1beta1.ConditionSeverityError,
			"could not find HetznerSecret",
		)
		if hasV1Beta2 {
			v1beta2conditions.Set(v1beta2Setter, metav1.Condition{
				Type:    infrav1.HCloudTokenAvailableV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HCloudTokenSecretUnreachableV1Beta2Reason,
				Message: "could not find HetznerSecret",
			})
		}
		res = ctrl.Result{RequeueAfter: secretErrorRetryDelay}
		inerr = nil

	// No need to reconcile again, as it will be triggered as soon as the secret is updated.
	case *secretutil.HCloudTokenValidationError:
		v1beta1conditions.MarkFalse(setter,
			infrav1.HCloudTokenAvailableCondition,
			infrav1.HCloudCredentialsInvalidReason,
			clusterv1beta1.ConditionSeverityError,
			"invalid or not specified hcloud token in Hetzner secret",
		)
		if hasV1Beta2 {
			v1beta2conditions.Set(v1beta2Setter, metav1.Condition{
				Type:    infrav1.HCloudTokenAvailableV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HCloudTokenInvalidV1Beta2Reason,
				Message: "invalid or not specified hcloud token in Hetzner secret",
			})
		}

	default:
		v1beta1conditions.MarkFalse(setter,
			infrav1.HCloudTokenAvailableCondition,
			infrav1.HCloudCredentialsInvalidReason,
			clusterv1beta1.ConditionSeverityError,
			"%s",
			inerr.Error(),
		)

		if hasV1Beta2 {
			v1beta2conditions.Set(v1beta2Setter, metav1.Condition{
				Type:    infrav1.HCloudTokenAvailableV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HCloudTokenInvalidV1Beta2Reason,
				Message: inerr.Error(),
			})
		}

		return reconcile.Result{}, fmt.Errorf("an unhandled failure occurred with the Hetzner secret: %w", inerr)
	}

	v1beta1conditions.SetSummary(setter)

	if hasV1Beta2 && len(v1beta2SummaryOpts) > 0 {
		if readyCondition, err := v1beta2conditions.NewSummaryCondition(
			v1beta2Setter,
			clusterv1beta1.ReadyV1Beta2Condition,
			v1beta2SummaryOpts...,
		); err == nil {
			v1beta2conditions.Set(v1beta2Setter, *readyCondition)
		}
	}

	if err := client.Status().Update(ctx, setter); err != nil {
		return reconcile.Result{}, fmt.Errorf("hcloudTokenErrorResult: failed to update: %w", err)
	}
	if inerr != nil {
		return reconcile.Result{}, inerr
	}
	return res, nil
}

// reconcileWorkloadClusterSecrets syncs Hetzner credentials from the management cluster into
// workload-cluster secrets for CCM consumption. It creates a secret named by
// HetznerCluster.Spec.HetznerSecret.Name. If that name is not "hcloud", it also creates a second
// secret named "hcloud" for upstream hcloud-ccm compatibility. Secret creation is skipped when
// HetznerCluster.Spec.SkipCreatingHetznerSecretInWorkloadCluster is set.
func reconcileWorkloadClusterSecrets(ctx context.Context, clusterScope *scope.ClusterScope) (res reconcile.Result, reterr error) {
	if clusterScope.HetznerCluster.Spec.SkipCreatingHetznerSecretInWorkloadCluster {
		// If the secret should not be created in the workload cluster, we just return.
		// This means the ccm is running outside of the workload cluster (or getting the secret differently).
		return reconcile.Result{}, nil
	}

	// Checking if control plane is ready
	wlClientConfig, err := clusterScope.ClientConfig(ctx)
	if err != nil {
		clusterScope.V(1).Info("failed to get clientconfig with api endpoint")
		return reconcile.Result{}, err
	}

	if err := scope.IsControlPlaneReady(ctx, wlClientConfig); err != nil {
		v1beta1conditions.MarkFalse(
			clusterScope.HetznerCluster,
			infrav1.TargetClusterSecretReadyCondition,
			infrav1.TargetClusterControlPlaneNotReadyReason,
			clusterv1beta1.ConditionSeverityInfo,
			"target cluster not ready",
		)

		v1beta2conditions.Set(clusterScope.HetznerCluster, metav1.Condition{
			Type:    infrav1.HetznerClusterTargetClusterSecretReadyV1Beta2Condition,
			Status:  metav1.ConditionFalse,
			Reason:  infrav1.HetznerClusterTargetClusterControlPlaneNotReadyV1Beta2Reason,
			Message: "target cluster not ready",
		})

		return reconcile.Result{Requeue: true}, nil //nolint:nilerr
	}

	// Control plane ready, so we can check if the secret exists already

	// getting client
	restConfig, err := wlClientConfig.ClientConfig()
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get rest config: %w", err)
	}

	// workload cluster client
	wlClient, err := client.New(restConfig, client.Options{})
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get client: %w", err)
	}

	if err := reconcileAllWorkloadClusterSecrets(ctx, clusterScope, wlClient); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{}, nil
}

func workloadClusterSecretNames(secretName string) []string {
	names := []string{secretName}
	if secretName != "hcloud" {
		names = append(names, "hcloud")
	}
	return names
}

// keysForWorkloadClusterSecret returns the configured key for every secret.
// When reconciling the secret named "hcloud", it also returns the compatibility
// key unless it matches the configured key.
func keysForWorkloadClusterSecret(secretName, configuredKey, compatibilityKey string) []string {
	if secretName != "hcloud" {
		// Only the secret named "hcloud" gets the compatibility key.
		return []string{configuredKey}
	}

	if configuredKey == compatibilityKey {
		// Avoid duplicating the key when it already matches the compatibility key.
		return []string{configuredKey}
	}

	// The compatibility secret exposes both the configured key and the compatibility key.
	return []string{configuredKey, compatibilityKey}
}

func reconcileAllWorkloadClusterSecrets(ctx context.Context, clusterScope *scope.ClusterScope, wlClient client.Client) error {
	for _, name := range workloadClusterSecretNames(clusterScope.HetznerCluster.Spec.HetznerSecret.Name) {
		if err := reconcileOneWorkloadClusterSecret(ctx, clusterScope, wlClient, name); err != nil {
			return fmt.Errorf("failed to reconcile wl-cluster secret %q: %w", name, err)
		}
	}
	return nil
}

func reconcileOneWorkloadClusterSecret(ctx context.Context, clusterScope *scope.ClusterScope, wlClient client.Client, name string) error {
	wlSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: metav1.NamespaceSystem,
		},
	}

	// Make sure secret exists and has the expected values
	_, err := controllerutil.CreateOrUpdate(ctx, wlClient, wlSecret, func() error {
		mgtSecretName := types.NamespacedName{
			Namespace: clusterScope.HetznerCluster.Namespace,
			Name:      clusterScope.HetznerCluster.Spec.HetznerSecret.Name,
		}
		secretManager := secretutil.NewSecretManager(clusterScope.Logger, clusterScope.Client, clusterScope.APIReader)
		mgtSecret, err := secretManager.AcquireSecret(ctx, mgtSecretName, clusterScope.HetznerCluster, false, clusterScope.HetznerCluster.DeletionTimestamp.IsZero())
		if err != nil {
			return fmt.Errorf("failed to acquire secret: %w", err)
		}

		hcloudToken, keyExists := mgtSecret.Data[clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HCloudToken]
		if !keyExists {
			return fmt.Errorf("key %q does not exist in secret/%s",
				clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HCloudToken,
				mgtSecretName,
			)
		}

		if wlSecret.Data == nil {
			wlSecret.Data = make(map[string][]byte)
		}

		for _, key := range keysForWorkloadClusterSecret(name, clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HCloudToken, "token") {
			wlSecret.Data[key] = hcloudToken
		}

		// Save robot credentials if available
		if clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HetznerRobotUser != "" {
			robotUserName := mgtSecret.Data[clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HetznerRobotUser]
			for _, key := range keysForWorkloadClusterSecret(name, clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HetznerRobotUser, "robot-user") {
				wlSecret.Data[key] = robotUserName
			}
			robotPassword := mgtSecret.Data[clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HetznerRobotPassword]
			for _, key := range keysForWorkloadClusterSecret(name, clusterScope.HetznerCluster.Spec.HetznerSecret.Key.HetznerRobotPassword, "robot-password") {
				wlSecret.Data[key] = robotPassword
			}
		}

		// Save network ID in secret
		if clusterScope.HetznerCluster.Spec.HCloudNetwork.Enabled {
			wlSecret.Data["network"] = []byte(strconv.FormatInt(clusterScope.HetznerCluster.Status.Network.ID, 10))
		}
		// Save api server information
		wlSecret.Data["apiserver-host"] = []byte(clusterScope.HetznerCluster.Spec.ControlPlaneEndpoint.Host)
		wlSecret.Data["apiserver-port"] = []byte(strconv.Itoa(int(clusterScope.HetznerCluster.Spec.ControlPlaneEndpoint.Port)))

		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to create or update secret: %w", err)
	}

	return nil
}

func (r *HetznerClusterReconciler) reconcileTargetClusterManager(ctx context.Context, clusterScope *scope.ClusterScope) (res reconcile.Result, err error) {
	r.targetClusterManagersLock.Lock()
	defer r.targetClusterManagersLock.Unlock()

	key := types.NamespacedName{
		Namespace: clusterScope.HetznerCluster.Namespace,
		Name:      clusterScope.HetznerCluster.Name,
	}

	if _, ok := r.targetClusterManagersStopCh[key]; !ok {
		// create a new cluster manager
		m, err := r.newTargetClusterManager(ctx, clusterScope)
		if err != nil {
			v1beta1conditions.MarkFalse(
				clusterScope.HetznerCluster,
				infrav1.TargetClusterReadyCondition,
				infrav1.TargetClusterCreateFailedReason,
				clusterv1beta1.ConditionSeverityError,
				"%s",
				err.Error(),
			)

			v1beta2conditions.Set(clusterScope.HetznerCluster, metav1.Condition{
				Type:    infrav1.HetznerClusterTargetClusterReadyV1Beta2Condition,
				Status:  metav1.ConditionFalse,
				Reason:  infrav1.HetznerClusterTargetClusterCreationFailedV1Beta2Reason,
				Message: err.Error(),
			})

			return reconcile.Result{}, fmt.Errorf("failed to create a clusterManager for HetznerCluster %s/%s: %w",
				clusterScope.HetznerCluster.Namespace,
				clusterScope.HetznerCluster.Name,
				err,
			)
		}

		// manager could not be created yet - reconcile again
		if m == nil {
			return reconcile.Result{Requeue: true}, nil
		}

		r.targetClusterManagersStopCh[key] = make(chan struct{})

		ctx, cancel := context.WithCancel(ctx)

		r.TargetClusterManagersWaitGroup.Add(1)

		// Start manager
		go func() {
			defer r.TargetClusterManagersWaitGroup.Done()

			if err := m.Start(ctx); err != nil {
				clusterScope.Error(err, "failed to start a targetClusterManager")

				msg := fmt.Sprintf("failed to start a targetClusterManager: %s", err.Error())

				v1beta1conditions.MarkFalse(
					clusterScope.HetznerCluster,
					infrav1.TargetClusterReadyCondition,
					infrav1.TargetClusterCreateFailedReason,
					clusterv1beta1.ConditionSeverityError,
					"%s",
					msg,
				)

				v1beta2conditions.Set(clusterScope.HetznerCluster, metav1.Condition{
					Type:    infrav1.HetznerClusterTargetClusterReadyV1Beta2Condition,
					Status:  metav1.ConditionFalse,
					Reason:  infrav1.HetznerClusterTargetClusterCreationFailedV1Beta2Reason,
					Message: msg,
				})
			} else {
				clusterScope.Info("stop targetClusterManager")
			}
			r.targetClusterManagersLock.Lock()
			defer r.targetClusterManagersLock.Unlock()
			delete(r.targetClusterManagersStopCh, key)
		}()

		// Cancel when stop channel received input
		go func() {
			<-r.targetClusterManagersStopCh[key]
			cancel()
		}()
	}
	return res, nil
}

var _ ManagementCluster = &managementCluster{}

type managementCluster struct {
	client.Client
	hetznerCluster *infrav1.HetznerCluster
}

func (c *managementCluster) Namespace() string {
	return c.hetznerCluster.Namespace
}

func (r *HetznerClusterReconciler) newTargetClusterManager(ctx context.Context, clusterScope *scope.ClusterScope) (ctrl.Manager, error) {
	hetznerCluster := clusterScope.HetznerCluster

	clientConfig, err := clusterScope.ClientConfig(ctx)
	if err != nil {
		if apierrors.IsNotFound(err) {
			v1beta1conditions.MarkFalse(
				hetznerCluster,
				infrav1.TargetClusterReadyCondition,
				infrav1.KubeConfigNotFoundReason,
				clusterv1beta1.ConditionSeverityInfo,
				"kubeconfig not found (yet)",
			)
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get a clientConfig for the API of HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	if err := scope.IsControlPlaneReady(ctx, clientConfig); err != nil {
		v1beta1conditions.MarkFalse(
			clusterScope.HetznerCluster,
			infrav1.TargetClusterReadyCondition,
			infrav1.TargetClusterControlPlaneNotReadyReason,
			clusterv1beta1.ConditionSeverityInfo,
			"target cluster not ready",
		)
		return nil, nil //nolint:nilerr
	}

	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get a restConfig for the API of HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	clientSet, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to get a clientSet for the API of HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	scheme := runtime.NewScheme()
	_ = certificatesv1.AddToScheme(scheme)
	_ = infrav1.AddToScheme(scheme)

	httpClient, err := rest.HTTPClientFor(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to get an HTTP client for the API of HetznerCluster %s/%s: %w", hetznerCluster.Namespace, hetznerCluster.Name, err)
	}

	// Check whether kubeapi server responds
	if _, err := apiutil.NewDynamicRESTMapper(restConfig, httpClient); err != nil {
		v1beta1conditions.MarkFalse(
			hetznerCluster,
			infrav1.TargetClusterReadyCondition,
			infrav1.KubeAPIServerNotRespondingReason,
			clusterv1beta1.ConditionSeverityInfo,
			"kubeapi server not responding (yet)",
		)
		return nil, nil //nolint:nilerr
	}

	clusterMgr, err := ctrl.NewManager(
		restConfig,
		ctrl.Options{
			Scheme:         scheme,
			LeaderElection: false,
			Metrics:        metricsserver.Options{BindAddress: "0"},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to setup guest cluster manager: %w", err)
	}

	if !r.DisableCSRApproval {
		gr := &GuestCSRReconciler{
			Client: clusterMgr.GetClient(),
			mCluster: &managementCluster{
				Client:         r.Client,
				hetznerCluster: hetznerCluster,
			},
			WatchFilterValue: r.WatchFilterValue,
			clientSet:        clientSet,
			clusterName:      clusterScope.Cluster.Name,
		}

		if err := gr.SetupWithManager(ctx, clusterMgr, controller.Options{
			// SkipNameValidation. Avoid this error: failed to setup CSR controller: controller with
			// name certificatesigningrequest already exists. Controller names must be unique to
			// avoid multiple controllers reporting the same metric. This validation can be disabled
			// via the SkipNameValidation option
			//
			// By default, controller names must be unique (to prevent duplicate Prometheus
			// metrics). In our case the name is not unique, because it gets executed for every
			// workload cluster.
			SkipNameValidation: ptr.To(true),
		}); err != nil {
			return nil, fmt.Errorf("failed to setup CSR controller: %w", err)
		}
	}

	return clusterMgr, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *HetznerClusterReconciler) SetupWithManager(ctx context.Context, mgr ctrl.Manager, options controller.Options) error {
	log := log.FromContext(ctx)

	if r.targetClusterManagersStopCh == nil {
		r.targetClusterManagersStopCh = make(map[types.NamespacedName]chan struct{})
	}

	err := ctrl.NewControllerManagedBy(mgr).
		WithOptions(options).
		For(&infrav1.HetznerCluster{}).
		WithEventFilter(predicates.ResourceNotPausedAndHasFilterLabel(mgr.GetScheme(), log, r.WatchFilterValue)).
		WithEventFilter(predicates.ResourceIsNotExternallyManaged(mgr.GetScheme(), log)).
		WithEventFilter(IgnoreInsignificantHetznerClusterStatusUpdates(log)).
		Owns(&corev1.Secret{}).
		// Watches runs the WithEventFilter predicates above on the Secret. When
		// --watch-filter is set, one of these predicates rejects objects without the
		// watch filter label. The Hetzner Secret does not have this label. Therefore,
		// we use WatchesRawSource because it skips these predicates.
		WatchesRawSource(source.Kind[client.Object](
			mgr.GetCache(),
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.hetznerSecretToHetznerClusters),
			IgnoreInsignificantSecretUpdates(log),
		)).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.clusterToHetznerCluster),
			builder.WithPredicates(IgnoreInsignificantClusterStatusUpdates(log)),
		).
		Watches(
			&infrav1.HetznerBareMetalMachine{},
			handler.EnqueueRequestsFromMapFunc(r.baremetalMachineToHetznerCluster),
			builder.WithPredicates(controlPlaneMachineToHetznerClusterPredicate()),
		).
		Watches(
			&infrav1.HCloudMachine{},
			handler.EnqueueRequestsFromMapFunc(r.hcloudMachineToHetznerCluster),
			builder.WithPredicates(controlPlaneMachineToHetznerClusterPredicate()),
		).
		Complete(r)
	if err != nil {
		return fmt.Errorf("error creating controller: %w", err)
	}

	return nil
}

func (r *HetznerClusterReconciler) hetznerSecretToHetznerClusters(ctx context.Context, o client.Object) []reconcile.Request {
	log := log.FromContext(ctx)

	secret, ok := o.(*corev1.Secret)
	if !ok {
		log.Error(fmt.Errorf("expected a Secret but got a %T", o), "failed to get HetznerCluster for Secret")
		return nil
	}

	log = log.WithValues("objectMapper", "hetznerSecretToHetznerCluster", "namespace", secret.Namespace, "secret", secret.Name)

	hetznerClusterList := &infrav1.HetznerClusterList{}
	if err := r.List(ctx, hetznerClusterList, client.InNamespace(secret.Namespace)); err != nil {
		log.Error(err, "failed to list HetznerClusters, skipping mapping")
		return nil
	}

	result := []reconcile.Request{}
	for i := range hetznerClusterList.Items {
		hetznerCluster := &hetznerClusterList.Items[i]
		if hetznerCluster.Spec.HetznerSecret.Name != secret.Name {
			continue
		}
		if annotations.IsExternallyManaged(hetznerCluster) {
			continue
		}
		// WatchesRawSource ignores WithEventFilter predicates,
		// therefore the watch filter is needed here.
		if r.WatchFilterValue != "" && !capilabels.HasWatchLabel(hetznerCluster, r.WatchFilterValue) {
			continue
		}
		result = append(result, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hetznerCluster)})
	}
	return result
}

func (r *HetznerClusterReconciler) clusterToHetznerCluster(ctx context.Context, o client.Object) []reconcile.Request {
	c, ok := o.(*clusterv1.Cluster)
	if !ok {
		panic(fmt.Sprintf("Expected a Cluster but got a %T", o))
	}

	// Don't handle deleted clusters
	if !c.DeletionTimestamp.IsZero() {
		return nil
	}

	// Make sure the ref is set
	if !c.Spec.InfrastructureRef.IsDefined() {
		return nil
	}

	if c.Spec.InfrastructureRef.Kind != "HetznerCluster" {
		return nil
	}

	hetznerCluster := &infrav1.HetznerCluster{}
	key := types.NamespacedName{Namespace: c.Namespace, Name: c.Spec.InfrastructureRef.Name}

	if err := r.Get(ctx, key, hetznerCluster); err != nil {
		return nil
	}

	if annotations.IsExternallyManaged(hetznerCluster) {
		return nil
	}

	return []ctrl.Request{
		{
			NamespacedName: client.ObjectKey{Namespace: c.Namespace, Name: c.Spec.InfrastructureRef.Name},
		},
	}
}

// IgnoreInsignificantClusterStatusUpdates is a predicate used for ignoring insignificant HetznerCluster.Status updates.
func IgnoreInsignificantClusterStatusUpdates(logger logr.Logger) predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			log := logger.WithValues(
				"predicate", "IgnoreInsignificantClusterStatusUpdates",
				"type", "update",
				"namespace", e.ObjectNew.GetNamespace(),
				"kind", strings.ToLower(e.ObjectNew.GetObjectKind().GroupVersionKind().Kind),
				"name", e.ObjectNew.GetName(),
			)

			var oldCluster, newCluster *clusterv1.Cluster
			var ok bool
			// This predicate only looks at Cluster objects
			if oldCluster, ok = e.ObjectOld.(*clusterv1.Cluster); !ok {
				return true
			}
			if newCluster, ok = e.ObjectNew.(*clusterv1.Cluster); !ok {
				// Something weird happened, and we received two different kinds of objects
				return true
			}

			// We should not modify the original objects, this causes issues with code that relies on the original object.
			oldCluster = oldCluster.DeepCopy()
			newCluster = newCluster.DeepCopy()

			// Set fields we do not care about to nil

			oldCluster.ManagedFields = nil
			newCluster.ManagedFields = nil

			oldCluster.ResourceVersion = ""
			newCluster.ResourceVersion = ""

			oldCluster.Status = clusterv1.ClusterStatus{}
			newCluster.Status = clusterv1.ClusterStatus{}

			if reflect.DeepEqual(oldCluster, newCluster) {
				// Only insignificant fields changed, no need to reconcile
				return false
			}
			// There is a noteworthy diff, so we should reconcile
			log.V(1).Info("Cluster -> HetznerCluster")
			return true
		},
		CreateFunc:  func(_ event.CreateEvent) bool { return true },
		DeleteFunc:  func(_ event.DeleteEvent) bool { return true },
		GenericFunc: func(_ event.GenericEvent) bool { return true },
	}
}

// IgnoreInsignificantHetznerClusterStatusUpdates is a predicate used for ignoring insignificant HetznerHetznerCluster.Status updates.
func IgnoreInsignificantHetznerClusterStatusUpdates(logger logr.Logger) predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			log := logger.WithValues(
				"predicate", "IgnoreInsignificantHetznerClusterStatusUpdates",
				"namespace", e.ObjectNew.GetNamespace(),
				"kind", strings.ToLower(e.ObjectNew.GetObjectKind().GroupVersionKind().Kind),
				"name", e.ObjectNew.GetName(),
			)

			var oldHetznerCluster, newHetznerCluster *infrav1.HetznerCluster
			var ok bool
			// This predicate only looks at HetznerCluster objects
			if oldHetznerCluster, ok = e.ObjectOld.(*infrav1.HetznerCluster); !ok {
				return true
			}
			if newHetznerCluster, ok = e.ObjectNew.(*infrav1.HetznerCluster); !ok {
				// Something weird happened, and we received two different kinds of objects
				return true
			}

			// We should not modify the original objects, this causes issues with code that relies on the original object.
			oldHetznerCluster = oldHetznerCluster.DeepCopy()
			newHetznerCluster = newHetznerCluster.DeepCopy()

			// check if status is empty - if so, it should be restored
			emptyStatus := infrav1.HetznerClusterStatus{}
			if reflect.DeepEqual(newHetznerCluster.Status, emptyStatus) {
				return true
			}

			// Set fields we do not care about to nil

			oldHetznerCluster.ManagedFields = nil
			newHetznerCluster.ManagedFields = nil

			oldHetznerCluster.ResourceVersion = ""
			newHetznerCluster.ResourceVersion = ""

			oldHetznerCluster.Status = infrav1.HetznerClusterStatus{}
			newHetznerCluster.Status = infrav1.HetznerClusterStatus{}

			if reflect.DeepEqual(oldHetznerCluster, newHetznerCluster) {
				// Only insignificant fields changed, no need to reconcile
				return false
			}
			// There is a noteworthy diff, so we should reconcile
			log.V(1).Info("HetznerCluster Update")
			return true
		},
		// We only care about Update events, anything else should be reconciled
		CreateFunc:  func(_ event.CreateEvent) bool { return true },
		DeleteFunc:  func(_ event.DeleteEvent) bool { return true },
		GenericFunc: func(_ event.GenericEvent) bool { return true },
	}
}

// bareMetalMachineToHetznerCluster maps an HetznerBareMetalMachine to the owning HetznerCluster.
func (r *HetznerClusterReconciler) baremetalMachineToHetznerCluster(ctx context.Context, o client.Object) []reconcile.Request {
	bm, ok := o.(*infrav1.HetznerBareMetalMachine)
	if !ok {
		return nil
	}

	clusterName := bm.Labels[clusterv1.ClusterNameLabel]
	if clusterName == "" {
		return nil
	}

	cluster := &clusterv1.Cluster{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: bm.Namespace, Name: clusterName}, cluster); err != nil {
		return nil
	}

	if !cluster.Spec.InfrastructureRef.IsDefined() || cluster.Spec.InfrastructureRef.Kind != "HetznerCluster" {
		return nil
	}

	return []reconcile.Request{{
		NamespacedName: client.ObjectKey{Namespace: bm.Namespace, Name: cluster.Spec.InfrastructureRef.Name},
	}}
}

// hcloudMachineToHetznerCluster maps an HCloudMachine to the owning HetznerCluster.
func (r *HetznerClusterReconciler) hcloudMachineToHetznerCluster(ctx context.Context, o client.Object) []reconcile.Request {
	hm, ok := o.(*infrav1.HCloudMachine)
	if !ok {
		return nil
	}

	clusterName := hm.Labels[clusterv1.ClusterNameLabel]
	if clusterName == "" {
		return nil
	}

	cluster := &clusterv1.Cluster{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: hm.Namespace, Name: clusterName}, cluster); err != nil {
		return nil
	}

	if !cluster.Spec.InfrastructureRef.IsDefined() || cluster.Spec.InfrastructureRef.Kind != "HetznerCluster" {
		return nil
	}

	return []reconcile.Request{{
		NamespacedName: client.ObjectKey{Namespace: hm.Namespace, Name: cluster.Spec.InfrastructureRef.Name},
	}}
}

// controlPlaneMachineToHetznerClusterPredicate returns a predicate that fires only when:
//   - a machine is deleted (so the HetznerCluster can update its LB target status), or
//   - ServerAvailableCondition transitions to True.
func controlPlaneMachineToHetznerClusterPredicate() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldGetter, ok := e.ObjectOld.(v1beta1conditions.Getter)
			if !ok {
				return false
			}
			newGetter, ok := e.ObjectNew.(v1beta1conditions.Getter)
			if !ok {
				return false
			}
			wasTrue := v1beta1conditions.IsTrue(oldGetter, infrav1.ServerAvailableCondition)
			isTrue := v1beta1conditions.IsTrue(newGetter, infrav1.ServerAvailableCondition)
			return !wasTrue && isTrue
		},
		CreateFunc:  func(_ event.CreateEvent) bool { return false },
		DeleteFunc:  func(_ event.DeleteEvent) bool { return true },
		GenericFunc: func(_ event.GenericEvent) bool { return false },
	}
}
