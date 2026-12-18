// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gardener/dependency-watchdog/internal/util"

	papi "github.com/gardener/dependency-watchdog/api/prober"
	"github.com/gardener/dependency-watchdog/internal/prober/scaler"
	shootclient "github.com/gardener/dependency-watchdog/internal/prober/shoot"
	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/gardener/gardener/pkg/apis/core/v1beta1"

	"github.com/gardener/dependency-watchdog/internal/prober"
	extensionscontroller "github.com/gardener/gardener/extensions/pkg/controller"
	v1beta1helper "github.com/gardener/gardener/pkg/api/core/v1beta1/helper"
	v1beta1constants "github.com/gardener/gardener/pkg/apis/core/v1beta1/constants"
	extensionsv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/scale"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

const controllerName = "cluster"

// infraAuthErrorRequeueInterval is the interval at which a Cluster is re-reconciled while an infra auth/authn error
// hold is active, to re-assert the scale-down of the held resources even when no Cluster event is emitted (a shoot
// stuck in a failed reconciliation produces no further updates). Hardcoded: this is a temporary feature.
const infraAuthErrorRequeueInterval = 10 * time.Minute

// infraAuthScaleDownTimeout is the per-resource deadline for the scale subresource fetch and scale update of each
// held resource. 45s matches the scale-down timeout used in the prober configs.
const infraAuthScaleDownTimeout = 45 * time.Second

// Reconciler reconciles a Cluster object
type Reconciler struct {
	Client client.Client
	// Scheme is the controller-runtime scheme used to initialize the controller manager and to validate the probe config
	Scheme *runtime.Scheme
	// ProberMgr is interface to manage lifecycle of probers.
	ProberMgr prober.Manager
	// ScaleGetter is used to produce a ScaleInterface
	ScaleGetter scale.ScalesGetter
	// DefaultProbeConfig is the seed level config inherited by all shoots whose control plane is hosted in the seed. The default config is used
	// when the shoot's spec.Kubernetes.KubeControllerManager.NodeMonitorGracePeriod is not set. If it is set, then a new config is generated from
	// the default config with the updated KCMNodeMonitorGraceDuration.
	DefaultProbeConfig *papi.Config
	// MaxConcurrentReconciles is the maximum number of concurrent Reconciles which can be run. Defaults to 1.
	MaxConcurrentReconciles int
}

//+kubebuilder:rbac:groups=gardener.cloud,resources=clusters,verbs=get;list;watch
//+kubebuilder:rbac:groups=gardener.cloud,resources=clusters/status,verbs=get

// Reconcile listens to create/update/delete events for `Cluster` resources and
// manages probes for the shoot control namespace for these clusters by looking at the cluster state.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	cluster, notFound, err := r.getCluster(ctx, req.Namespace, req.Name)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to get cluster resource: %w", err)
	}
	// If the cluster is not found then any existing probes if present will be unregistered
	if notFound {
		if r.ProberMgr.Unregister(req.Name) {
			log.Info("Cluster not found, existing prober has been removed")
		}
		return ctrl.Result{}, nil
	}

	shoot, err := extensionscontroller.ShootFromCluster(cluster)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("error extracting shoot from cluster: %w", err)
	}

	shootControlNamespace := cluster.Name

	if shouldStopProber(shoot, log) {
		if r.ProberMgr.Unregister(shootControlNamespace) {
			log.Info("Existing prober has been removed")
		}
		return ctrl.Result{}, nil
	}

	// Hold or release the infra-auth-error scale down for the flagged dependent resources (e.g. MCM, CA).
	// The prober stays registered and keeps managing the non-flagged resources (e.g. KCM)
	// because the shoot API server and node leases are typically healthy during an infra auth error.
	shouldRequeue, err := r.reconcileInfraAuthErrorScaleDown(ctx, shootControlNamespace, shoot, log)
	if err != nil {
		// Intentional: on a scale-down failure (after the scaler's own retries) we propagate the error so
		// controller-runtime requeues with exponential backoff. This skips startProber for this cycle; the prober is
		// (re)started on a subsequent successful reconcile. Acceptable for a transient scale API failure.
		return ctrl.Result{}, err
	}

	if canStartProber(shoot, log) {
		r.startProber(ctx, shootControlNamespace, shoot, log)
	}

	// A shoot stuck in a failed reconciliation emits no further Cluster events, so while the infra-auth hold is active
	// (or was just released) we requeue on a timer rather than wait for an event. This re-asserts the scale-down if a
	// held resource is externally scaled back up, and re-detects an error that returns shortly after a release.
	if shouldRequeue {
		return ctrl.Result{RequeueAfter: infraAuthErrorRequeueInterval}, nil
	}
	return ctrl.Result{}, nil
}

// buildInfraAuthScalingTargets returns the hardcoded set of resources that DWD scales down and holds while a shoot
// reports a non-retryable infra auth/authn error: machine-controller-manager (mandatory) and cluster-autoscaler
// (optional). This is a deliberately hardcoded, temporary behavior (no config surface) that will be removed once
// MCM/CA react to infra errors themselves.
func buildInfraAuthScalingTargets() []papi.DependentResourceInfo {
	return []papi.DependentResourceInfo{
		newInfraAuthScalingTarget(v1beta1constants.DeploymentNameMachineControllerManager, false),
		newInfraAuthScalingTarget(v1beta1constants.DeploymentNameClusterAutoscaler, true),
	}
}

// newInfraAuthScalingTarget builds a DependentResourceInfo for a Deployment to be held down on an infra auth
// error. Both ScaleUpInfo and ScaleDownInfo are set (non-nil) because scaler.NewScaler builds both the scale-up and
// scale-down flows and dereferences both; only the scale-down flow is actually run for the hold.
func newInfraAuthScalingTarget(name string, optional bool) papi.DependentResourceInfo {
	scaleInfo := func(level int) *papi.ScaleInfo {
		return &papi.ScaleInfo{
			Level:        level,
			InitialDelay: &metav1.Duration{Duration: 0},
			Timeout:      &metav1.Duration{Duration: infraAuthScaleDownTimeout},
		}
	}
	return papi.DependentResourceInfo{
		Ref: &autoscalingv1.CrossVersionObjectReference{
			Kind:       "Deployment",
			Name:       name,
			APIVersion: "apps/v1",
		},
		Optional:      optional,
		ScaleUpInfo:   scaleInfo(0),
		ScaleDownInfo: scaleInfo(0),
	}
}

// isInfraAuthHoldEligible reports whether the shoot is one of the SAP-operated shoots this temporary hold applies to,
// identified by the "ondemand" marker in its external DNS domain. This is an environment-scoped opt-in (no config knob);
// the substring identifies SAP-operated shoots and is not a shoot type.
func isInfraAuthHoldEligible(shoot *v1beta1.Shoot) bool {
	return shoot.Spec.DNS != nil && shoot.Spec.DNS.Domain != nil && strings.Contains(*shoot.Spec.DNS.Domain, "ondemand")
}

// reconcileInfraAuthErrorScaleDown scales down and holds MCM/CA at 0 while an eligible SAP-operated shoot reports an
// infra auth/authn error, and releases the hold as soon as the error code is absent (the hold is tied to the infra auth
// error specifically, not to overall reconcile success).
// Gardener does not scale the flagged controllers back up while the hold is active because their deploy steps are gated
// behind the (failing) infrastructure reconciliation.
func (r *Reconciler) reconcileInfraAuthErrorScaleDown(ctx context.Context, namespace string, shoot *v1beta1.Shoot, logger logr.Logger) (bool, error) {
	if !isInfraAuthHoldEligible(shoot) {
		return false, nil
	}

	resourceInfos := buildInfraAuthScalingTargets()

	if hasInfraAuthError(shoot) {
		logger.Info("Shoot reports an infra auth/authn error, scaling down and holding dependent resources", "resourceCount", len(resourceInfos))
		holdScaler := scaler.NewInfraAuthHoldScaler(namespace, resourceInfos, r.Client, r.ScaleGetter, logger)
		if err := holdScaler.ScaleDown(ctx); err != nil {
			return true, fmt.Errorf("failed to scale down resources on infra auth error for namespace %s: %w", namespace, err)
		}
		return true, nil
	}

	// The infra auth error code is absent: release any active hold. We release as soon as the code is gone — even if the shoot is
	// still failing for an unrelated reason (otherwise a resolved credential problem would keep the resources held
	// hostage to that unrelated failure). Removing the InfraAuthScaleDownActive marker (while keeping the saved replicas
	// annotation) lets the node-lease prober manage the resource again and restore its replicas on the next probe cycle.
	// We do not rely on gardener's deploy step for the restore: gardener only honours MeltdownProtectionActive, so a
	// released resource whose reconcile is still gated for another reason would otherwise be stranded at 0.
	// As a safety net requeue once more to re-check for a quickly-returning error even without a Cluster event.
	released, err := r.releaseInfraAuthErrorHold(ctx, namespace, resourceInfos, logger)
	return released, err
}

// releaseInfraAuthErrorHold removes the InfraAuthScaleDownActive marker from the flagged resources that still carry it.
// It deliberately leaves the saved replicas annotation in place so that the node-lease prober's scale-up path restores
// the original replica count. It returns released=true if at least one resource still carried the marker (i.e. a hold
// was actually released in this pass), so the caller can requeue once more and re-check for a quickly-returning error.
func (r *Reconciler) releaseInfraAuthErrorHold(ctx context.Context, namespace string, resourceInfos []papi.DependentResourceInfo, logger logr.Logger) (bool, error) {
	patchBytes := fmt.Appendf(nil, "{\"metadata\":{\"annotations\":{\"%s\":null}}}", scaler.InfraAuthScaleDownActive)
	released := false
	for _, info := range resourceInfos {
		annotations, err := util.GetResourceAnnotations(ctx, r.Client, namespace, info.Ref)
		if err != nil {
			// A resource that does not exist has no hold to release. This also covers the common case where the flagged
			// resources were never scaled down (no infra auth error ever occurred) and are simply absent.
			if errors.IsNotFound(err) {
				continue
			}
			return released, fmt.Errorf("failed to get annotations for resource %s/%s: %w", namespace, info.Ref.Name, err)
		}
		if _, ok := annotations[scaler.InfraAuthScaleDownActive]; !ok {
			continue
		}
		logger.Info("Releasing infra auth error hold on resource", "resource", info.Ref.Name)
		if err := util.PatchResourceAnnotations(ctx, r.Client, namespace, info.Ref, patchBytes); err != nil {
			return released, fmt.Errorf("failed to remove infra auth scale down annotation from resource %s/%s: %w", namespace, info.Ref.Name, err)
		}
		released = true
	}
	return released, nil
}

// getCluster will retrieve the cluster object given the namespace and name. Cluster not found is not treated as an error and is handled differently in the caller
func (r *Reconciler) getCluster(ctx context.Context, namespace string, name string) (cluster *extensionsv1alpha1.Cluster, notFound bool, err error) {
	cluster = &extensionsv1alpha1.Cluster{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, cluster); err != nil {
		if errors.IsNotFound(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return cluster, false, nil
}

// startProber sets up a new probe against a given key which uniquely identifies the probe.
// Typically, the key in case of a shoot cluster is the shoot namespace
func (r *Reconciler) startProber(ctx context.Context, shootControlNs string, shoot *v1beta1.Shoot, logger logr.Logger) {
	workerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	effectiveConfig := r.getEffectiveProbeConfig(shoot, logger)
	existingProber, ok := r.ProberMgr.GetProber(shootControlNs)
	if !ok {
		r.createAndRunProber(ctx, shootControlNs, effectiveConfig, workerNodeConditions, logger)
		return
	}
	workerConditionsStale := existingProber.AreWorkerNodeConditionsStale(workerNodeConditions)
	kcmGracePeriodStale := existingProber.IsKCMNodeMonitorGracePeriodStale(effectiveConfig.KCMNodeMonitorGraceDuration)
	if workerConditionsStale {
		logger.Info("Restarting prober due to change in node conditions for workers")
	}
	if kcmGracePeriodStale {
		logger.Info("Restarting prober due to change in KCMNodeMonitorGracePeriod")
	}
	if workerConditionsStale || kcmGracePeriodStale {
		_ = r.ProberMgr.Unregister(shootControlNs)
		// When restarting an already-running prober, skip the initial delay so DWD does not
		// miss the intervention window between the lease expiry threshold and when KCM marks
		// nodes unhealthy.
		restartConfig := *effectiveConfig
		restartConfig.InitialDelay = &metav1.Duration{}
		r.createAndRunProber(ctx, shootControlNs, &restartConfig, workerNodeConditions, logger)
	}
}

func (r *Reconciler) createAndRunProber(ctx context.Context, shootNamespace string, probeConfig *papi.Config, workerNodeConditions map[string][]string, logger logr.Logger) {
	deploymentScaler := scaler.NewScaler(shootNamespace, probeConfig.DependentResourceInfos, r.Client, r.ScaleGetter, logger)
	shootClientCreator := shootclient.NewClientCreator(shootNamespace, probeConfig.KubeConfigSecretName, r.Client)
	p := prober.NewProber(ctx, r.Client, shootNamespace, probeConfig, workerNodeConditions, deploymentScaler, shootClientCreator, logger)
	r.ProberMgr.Register(*p)
	logger.Info("Starting a new prober")
	go p.Run()
}

// SetupWithManager sets up the controller with the Manager.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	c, err := controller.New(
		controllerName,
		mgr,
		controller.Options{
			Reconciler:              r,
			MaxConcurrentReconciles: r.MaxConcurrentReconciles},
	)
	if err != nil {
		return err
	}
	return c.Watch(source.Kind[client.Object](mgr.GetCache(), &extensionsv1alpha1.Cluster{}, &handler.EnqueueRequestForObject{}, workerLessShoot(c.GetLogger())))
}

// getEffectiveProbeConfig returns the updated probe config after checking the shoot KCM configuration for NodeMonitorGracePeriod.
// If NodeMonitorGracePeriod is not set in the shoot, then the KCMNodeMonitorGraceDuration defined in the configmap of probe config will be used.
// If the shoot's NodeMonitorGracePeriod is below MinKCMNodeMonitorGraceDuration the configured default is used instead to avoid
// premature lease expiry on the first probe run.
func (r *Reconciler) getEffectiveProbeConfig(shoot *v1beta1.Shoot, logger logr.Logger) *papi.Config {
	probeConfig := *r.DefaultProbeConfig
	kcmConfig := shoot.Spec.Kubernetes.KubeControllerManager
	if kcmConfig != nil && kcmConfig.NodeMonitorGracePeriod != nil {
		if kcmConfig.NodeMonitorGracePeriod.Duration < prober.MinKCMNodeMonitorGraceDuration {
			logger.Info("Discarded the NodeMonitorGracePeriod set in the shoot as it is below the minimum allowed value; using configured default",
				"nodeMonitorGracePeriod", *kcmConfig.NodeMonitorGracePeriod,
				"minKCMNodeMonitorGraceDuration", prober.MinKCMNodeMonitorGraceDuration)
			return &probeConfig
		}
		logger.Info("Using the NodeMonitorGracePeriod set in the shoot as KCMNodeMonitorGraceDuration in the probe config", "nodeMonitorGraceDuration", *kcmConfig.NodeMonitorGracePeriod)
		probeConfig.KCMNodeMonitorGraceDuration = kcmConfig.NodeMonitorGracePeriod
	}
	return &probeConfig
}

func shouldStopProber(shoot *v1beta1.Shoot, logger logr.Logger) bool {
	// If shoot is marked for deletion then any existing probes will be unregistered
	if shoot.DeletionTimestamp != nil {
		logger.Info("Cluster has been marked for deletion, existing prober if any will be removed")
		return true
	}

	// if hibernation is enabled then we will remove any existing prober. Any resource scaling that is required in case of hibernation will now be handled as part of worker reconciliation in extension controllers.
	if v1beta1helper.HibernationIsEnabled(shoot) {
		logger.Info("Cluster hibernation is enabled, existing prober if any will be removed")
		return true
	}

	// if control plane migration has started for a shoot, then any existing probe should be removed as it is no longer needed.
	if shoot.Status.LastOperation != nil && shoot.Status.LastOperation.Type == v1beta1.LastOperationTypeMigrate {
		logger.Info("Cluster migration is enabled, existing prober if any will be removed")
		return true
	}

	// if a shoot is created without any workers (this can only happen for control-plane-as-a-service use case), then any existing probe should be removed as it is no longer needed.
	if len(shoot.Spec.Provider.Workers) == 0 {
		logger.Info("Cluster does not have any workers, existing prober if any will be removed")
		return true
	}
	return false
}

// hasInfraAuthError returns true if the shoot reports a non-retryable infrastructure authentication or authorization
// error (ERR_INFRA_UNAUTHENTICATED or ERR_INFRA_UNAUTHORIZED) in its last errors. In this state the cloud-provider
// credentials are broken, so the flagged dependent resources (e.g. machine-controller-manager and cluster-autoscaler)
// must be held down to avoid churning machines until the credentials are fixed.
func hasInfraAuthError(shoot *v1beta1.Shoot) bool {
	return v1beta1helper.HasErrorCode(shoot.Status.LastErrors, v1beta1.ErrorInfraUnauthenticated) ||
		v1beta1helper.HasErrorCode(shoot.Status.LastErrors, v1beta1.ErrorInfraUnauthorized)
}

// canStartProber checks if a probe can be registered and started.
// shoot.Status.LastOperation.Type provides an insight into the current state of the cluster. It is important to identify the following cases:
// 1. Cluster has been created successfully => This will ensure that the current state of shoot Kube API Server can be acted upon to decide on scaling operations. If the cluster
// is in the process of creation, then it is possible that the control plane components have not completely come up. If the probe starts prematurely then it could start to scale down resources.
// 2. During control plane migration, the value of shoot.Status.LastOperation.Type will be "Restore" => During this time it is imperative that probe is started early to ensure
// that MCM is scaled down in case connectivity to the Kube API server of the shoot on the destination seed is broken, else it will try and recreate machines.
// If the shoot.Status.LastOperation.Type == "Reconcile" then it is assumed that the cluster has been successfully created at-least once, and it is safe to start the probe.
func canStartProber(shoot *v1beta1.Shoot, logger logr.Logger) bool {
	if !v1beta1helper.HibernationIsEnabled(shoot) && shoot.Status.IsHibernated {
		logger.Info("Cannot start probe. Cluster is waking up from hibernation")
		return false
	}
	if shoot.Status.LastOperation == nil {
		logger.Info("Cannot start probe. Cluster is creation phase")
		return false
	}
	if shoot.Status.LastOperation.Type == v1beta1.LastOperationTypeReconcile ||
		(shoot.Status.LastOperation.Type == v1beta1.LastOperationTypeRestore && shoot.Status.LastOperation.State == v1beta1.LastOperationStateSucceeded) ||
		(shoot.Status.LastOperation.Type == v1beta1.LastOperationTypeCreate && shoot.Status.LastOperation.State == v1beta1.LastOperationStateSucceeded) {
		return true
	}
	logger.Info("Cannot start probe. Cluster is either in migration/restore or in creation phase")
	return false
}
