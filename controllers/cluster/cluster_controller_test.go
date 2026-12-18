// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

//go:build !kind_tests

package cluster

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	"sigs.k8s.io/controller-runtime/pkg/config"

	"go.uber.org/zap/zapcore"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	papi "github.com/gardener/dependency-watchdog/api/prober"
	proberpackage "github.com/gardener/dependency-watchdog/internal/prober"
	"github.com/gardener/dependency-watchdog/internal/prober/scaler"
	testutil "github.com/gardener/dependency-watchdog/internal/test"
	"github.com/gardener/dependency-watchdog/internal/util"
	gardencorev1beta1 "github.com/gardener/gardener/pkg/apis/core/v1beta1"
	gardenerv1alpha1 "github.com/gardener/gardener/pkg/apis/extensions/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	testdataPath                  = "testdata"
	maxConcurrentReconcilesProber = 1
)

var (
	shootKCMNodeMonitorGracePeriod         = &metav1.Duration{Duration: 80 * time.Second}
	shootKCMNodeMonitorGracePeriodBelowMin = &metav1.Duration{Duration: proberpackage.MinKCMNodeMonitorGraceDuration / 2}
	defaultKCMNodeMonitorGracePeriod       = metav1.Duration{Duration: proberpackage.DefaultKCMNodeMonitorGraceDuration}
)

func setupProberEnv(ctx context.Context, g *WithT) (client.Client, *envtest.Environment, *Reconciler, manager.Manager) {
	scheme := buildScheme()
	crdDirectoryPaths := []string{testdataPath}
	opts := zap.Options{
		Development: true,
		Level:       zapcore.DebugLevel,
		TimeEncoder: zapcore.RFC3339TimeEncoder,
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	testLogger := ctrl.Log.WithName("test-logger")

	controllerTestEnv, err := testutil.CreateControllerTestEnv(scheme, crdDirectoryPaths, nil)
	g.Expect(err).ToNot(HaveOccurred())

	testEnv := controllerTestEnv.GetEnv()
	cfg := controllerTestEnv.GetConfig()
	crClient := controllerTestEnv.GetClient()

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		Logger: testLogger,
		Controller: config.Controller{
			SkipNameValidation: ptr.To(true),
		},
	})
	g.Expect(err).ToNot(HaveOccurred())

	scalesGetter, err := util.CreateScalesGetter(cfg)
	g.Expect(err).ToNot(HaveOccurred())

	probeConfigPath := filepath.Join(testdataPath, "prober-config.yaml")
	validateIfFileExists(probeConfigPath, g)
	proberConfig, err := proberpackage.LoadConfig(probeConfigPath, scheme)
	g.Expect(err).ToNot(HaveOccurred())

	clusterReconciler := &Reconciler{
		Client:                  mgr.GetClient(),
		Scheme:                  mgr.GetScheme(),
		ScaleGetter:             scalesGetter,
		ProberMgr:               proberpackage.NewManager(),
		DefaultProbeConfig:      proberConfig,
		MaxConcurrentReconciles: maxConcurrentReconcilesProber,
	}
	err = clusterReconciler.SetupWithManager(mgr)
	g.Expect(err).ToNot(HaveOccurred())

	go func() {
		err = mgr.Start(ctx)
		g.Expect(err).ToNot(HaveOccurred())
	}()

	return crClient, testEnv, clusterReconciler, mgr
}

func TestClusterControllerSuite(t *testing.T) {
	tests := []struct {
		title string
		run   func(t *testing.T)
	}{
		{"tests with common environment", testProberSharedEnvTest},
		{"tests with dedicated environment for each test", testProberDedicatedEnvTest},
	}
	for _, test := range tests {
		t.Run(test.title, func(t *testing.T) {
			test.run(t)
		})
	}
}

// testProberDedicatedEnvTest creates a new envTest at the start of each subtest and destroys it at the end of each subtest.
func testProberDedicatedEnvTest(t *testing.T) {
	g := NewWithT(t)
	tests := []struct {
		title string
		run   func(ctx context.Context, t *testing.T, envTest *envtest.Environment, crClient client.Client, reconciler *Reconciler, mgr manager.Manager, cancelFn context.CancelFunc)
	}{
		{"calling reconciler after shutting down API server", testReconciliationAfterAPIServerIsDown},
	}
	for _, test := range tests {
		ctx, cancelFn := context.WithCancel(context.Background())
		crClient, testEnv, reconciler, mgr := setupProberEnv(ctx, g)
		t.Run(test.title, func(t *testing.T) {
			test.run(ctx, t, testEnv, crClient, reconciler, mgr, cancelFn)
		})
		testutil.TeardownEnv(g, testEnv, cancelFn)
	}
}

func testReconciliationAfterAPIServerIsDown(ctx context.Context, t *testing.T, testEnv *envtest.Environment, _ client.Client, reconciler *Reconciler, _ manager.Manager, cancelFn context.CancelFunc) {
	var err error
	g := NewWithT(t)
	cluster, _, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	cancelFn()
	err = testEnv.ControlPlane.APIServer.Stop()
	g.Expect(err).ToNot(HaveOccurred())
	_, err = reconciler.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: cluster.Name, Namespace: ""}})
	g.Expect(err).To(HaveOccurred())
	err = testEnv.ControlPlane.APIServer.Start()
	g.Expect(err).ToNot(HaveOccurred())
}

// testProberSharedEnvTest creates an envTest just once and that is then shared by all the subtests. Shared envTest is destroyed once all subtests have run.
func testProberSharedEnvTest(t *testing.T) {
	g := NewWithT(t)
	ctx, cancelFn := context.WithCancel(context.Background())
	crClient, testEnv, reconciler, _ := setupProberEnv(ctx, g)
	defer testutil.TeardownEnv(g, testEnv, cancelFn)

	tests := []struct {
		title string
		run   func(g *WithT, crClient client.Client, reconciler *Reconciler)
	}{
		{"changing hibernation spec and status", testShootHibernation},
		{"invalid shoot in cluster spec", testInvalidShootInClusterSpec},
		{"deletion time stamp check", testProberShouldBeRemovedIfDeletionTimeStampIsSet},
		{"no prober if shoot creation is not successful", testShootCreationNotComplete},
		{"no prober if shoot control plane is migrating", testShootIsMigrating},
		{"no prober if shoot control plane is restoring after migrate", testShootRestoringIsNotComplete},
		{"start prober if last operation is restore and successfully", testLastOperationIsRestoreAndSuccessful},
		{"start prober if last operation is reconciliation of shoot", testLastOperationIsShootReconciliation},
		{"no prober if shoot has no workers", testShootHasNoWorkers},
		{"prober should start with correct worker node conditions mapping", testShootWorkerNodeConditions},
		{"shoot NodeMonitorGracePeriod below default falls back to default", testShootNodeMonitorGracePeriodBelowDefault},
		{"prober restarts when shoot NodeMonitorGracePeriod changes", testShootKCMNodeMonitorGracePeriodUpdate},
		{"infra auth error holds flagged resources down and releases on recovery", testInfraAuthErrorScaleDownAndRecovery},
	}

	for _, test := range tests {
		t.Run(test.title, func(_ *testing.T) {
			test.run(g, crClient, reconciler)
		})
		deleteAllClusters(g, crClient)
	}
}

func testShootWorkerNodeConditions(g *WithT, crClient client.Client, reconciler *Reconciler) {
	workerNodeConditions := [][]string{{testutil.NodeConditionDiskPressure, testutil.NodeConditionMemoryPressure}}
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).WithWorkerNodeConditions(workerNodeConditions).Build()
	g.Expect(err).ToNot(HaveOccurred())
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	// update the workers
	updatedWorkerNodeConditions := []string{testutil.NodeConditionPIDPressure, testutil.NodeConditionNetworkReady}
	shoot.Spec.Provider.Workers[0].MachineControllerManagerSettings.NodeConditions = updatedWorkerNodeConditions
	cluster.Spec.Shoot = runtime.RawExtension{
		Object: shoot,
	}
	updateCluster(g, crClient, cluster)
	expectedWorkerNodeConditions = util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

// testShootNodeMonitorGracePeriodBelowDefault verifies that a shoot NodeMonitorGracePeriod set below
// MinKCMNodeMonitorGraceDuration is rejected and the configured default is used instead.
func testShootNodeMonitorGracePeriodBelowDefault(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).WithNodeMonitorGracePeriod(shootKCMNodeMonitorGracePeriodBelowMin).Build()
	g.Expect(err).ToNot(HaveOccurred())
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeReconcile, gardencorev1beta1.LastOperationStateSucceeded)
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	// The below-default value should be discarded; prober should use the configured default.
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

// testShootKCMNodeMonitorGracePeriodUpdate verifies that changing NodeMonitorGracePeriod in the shoot
// spec after the prober is running causes the prober to restart with the updated value,
// and that the old prober is stopped.
func testShootKCMNodeMonitorGracePeriodUpdate(g *WithT, crClient client.Client, reconciler *Reconciler) {
	// Start with no NodeMonitorGracePeriod set — prober should use the default.
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)

	// Capture a reference to the old prober before triggering the restart.
	oldProber, ok := reconciler.ProberMgr.GetProber(cluster.Name)
	g.Expect(ok).To(BeTrue())
	g.Expect(oldProber.IsClosed()).To(BeFalse())

	// Update the shoot spec with a new NodeMonitorGracePeriod above the default.
	updatedGracePeriod := &metav1.Duration{Duration: 2 * proberpackage.DefaultKCMNodeMonitorGraceDuration}
	shoot.Spec.Kubernetes.KubeControllerManager = &gardencorev1beta1.KubeControllerManagerConfig{
		NodeMonitorGracePeriod: updatedGracePeriod,
	}
	cluster.Spec.Shoot = runtime.RawExtension{Object: shoot}
	updateCluster(g, crClient, cluster)

	// New prober should start with the updated grace period.
	proberShouldBePresent(g, reconciler, cluster, *updatedGracePeriod, expectedWorkerNodeConditions)
	// Old prober must have been stopped.
	g.Eventually(oldProber.IsClosed, 10*time.Second, 1*time.Second).Should(BeTrue())
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func deleteAllClusters(g *WithT, crClient client.Client) {
	err := crClient.DeleteAllOf(context.Background(), &gardenerv1alpha1.Cluster{})
	g.Expect(err).ToNot(HaveOccurred())
}

func createCluster(g *WithT, crClient client.Client, cluster *gardenerv1alpha1.Cluster) {
	err := crClient.Create(context.Background(), cluster)
	g.Expect(err).ToNot(HaveOccurred())
	time.Sleep(2 * time.Second) // giving some time for controller to take action
}

func updateCluster(g *WithT, crClient client.Client, cluster *gardenerv1alpha1.Cluster) {
	err := crClient.Update(context.Background(), cluster)
	g.Expect(err).ToNot(HaveOccurred())
	time.Sleep(2 * time.Second) // giving some time for controller to take action
}

func deleteClusterAndCheckIfProberRemoved(g *WithT, crClient client.Client, reconciler *Reconciler, cluster *gardenerv1alpha1.Cluster) {
	err := crClient.Delete(context.Background(), cluster)
	g.Expect(err).ToNot(HaveOccurred())
	proberShouldNotBePresent(g, reconciler, cluster)
}

func updateShootHibernationSpec(g *WithT, crClient client.Client, cluster *gardenerv1alpha1.Cluster, shoot *gardencorev1beta1.Shoot, isHibernationEnabled *bool) {
	shoot.Spec.Hibernation.Enabled = isHibernationEnabled
	cluster.Spec.Shoot = runtime.RawExtension{
		Object: shoot,
	}
	updateCluster(g, crClient, cluster)
}

func testShootHibernation(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	// update spec to indicate start of hibernation
	updateShootHibernationSpec(g, crClient, cluster, shoot, ptr.To(true))
	proberShouldNotBePresent(g, reconciler, cluster)
	// update the status to show hibernation is finished
	updateShootHibernationStatus(g, crClient, cluster, shoot, true)
	// update spec to indicate cluster is waking up
	updateShootHibernationSpec(g, crClient, cluster, shoot, ptr.To(false))
	proberShouldNotBePresent(g, reconciler, cluster)
	// update status to indicate cluster has successfully woken up
	updateShootHibernationStatus(g, crClient, cluster, shoot, false)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func updateShootHibernationStatus(g *WithT, crClient client.Client, cluster *gardenerv1alpha1.Cluster, shoot *gardencorev1beta1.Shoot, IsHibernated bool) {
	shoot.Status.IsHibernated = IsHibernated
	cluster.Spec.Shoot = runtime.RawExtension{
		Object: shoot,
	}
	updateCluster(g, crClient, cluster)
}

func testInvalidShootInClusterSpec(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, _, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	cluster.Spec.Shoot.Object = nil
	cluster.Spec.Shoot.Raw = []byte(`{"apiVersion": 8}`)
	createCluster(g, crClient, cluster)
	proberShouldNotBePresent(g, reconciler, cluster)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func updateShootDeletionTimeStamp(g *WithT, crClient client.Client, cluster *gardenerv1alpha1.Cluster, shoot *gardencorev1beta1.Shoot) {
	deletionTimeStamp, _ := time.Parse(time.RFC3339, "2022-05-05T08:34:05Z")
	shoot.DeletionTimestamp = &metav1.Time{
		Time: deletionTimeStamp,
	}
	cluster.Spec.Shoot = runtime.RawExtension{
		Object: shoot,
	}
	err := crClient.Update(context.Background(), cluster)
	g.Expect(err).ToNot(HaveOccurred())
}

func testProberShouldBeRemovedIfDeletionTimeStampIsSet(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	updateShootDeletionTimeStamp(g, crClient, cluster, shoot)
	proberShouldNotBePresent(g, reconciler, cluster)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func setShootLastOperationStatus(cluster *gardenerv1alpha1.Cluster, shoot *gardencorev1beta1.Shoot, opType gardencorev1beta1.LastOperationType, opState gardencorev1beta1.LastOperationState) {
	shoot.Status.LastOperation = &gardencorev1beta1.LastOperation{
		Type:  opType,
		State: opState,
	}
	cluster.Spec.Shoot = runtime.RawExtension{
		Object: shoot,
	}
}

func setShootLastErrorCodes(cluster *gardenerv1alpha1.Cluster, shoot *gardencorev1beta1.Shoot, codes ...gardencorev1beta1.ErrorCode) {
	if len(codes) == 0 {
		shoot.Status.LastErrors = nil
	} else {
		shoot.Status.LastErrors = []gardencorev1beta1.LastError{{Description: "infra auth error", Codes: codes}}
	}
	cluster.Spec.Shoot = runtime.RawExtension{
		Object: shoot,
	}
}

func createDeploymentForTest(g *WithT, crClient client.Client, namespace, name string) {
	deploy := testutil.GenerateDeployment(name, namespace, "nginx:1.14.2", 2, nil)
	g.Expect(crClient.Create(context.Background(), deploy)).To(Succeed())
}

func getDeployment(g *WithT, crClient client.Client, namespace, name string) *appsv1.Deployment {
	deploy := &appsv1.Deployment{}
	g.Expect(crClient.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, deploy)).To(Succeed())
	return deploy
}

// testInfraAuthErrorScaleDownAndRecovery verifies that when the shoot reports a non-retryable infra auth error, the
// flagged dependent resources (MCM, CA) are scaled down to 0 and annotated for the hold, KCM is left untouched, and the
// prober remains registered. When the error clears, the InfraAuthScaleDownActive marker is removed.
func testInfraAuthErrorScaleDownAndRecovery(g *WithT, crClient client.Client, reconciler *Reconciler) {
	ctx := context.Background()
	// The feature only acts on "ondemand" shoots, so the domain must contain "ondemand".
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).WithDNSDomain("api.shoot--test.ondemand.example.com").Build()
	g.Expect(err).ToNot(HaveOccurred())
	namespace := cluster.Name

	// The shoot control namespace and the dependent deployments must exist for the scaler to act on them.
	g.Expect(crClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	createDeploymentForTest(g, crClient, namespace, testutil.MCMDeploymentName)
	createDeploymentForTest(g, crClient, namespace, testutil.CADeploymentName)
	createDeploymentForTest(g, crClient, namespace, testutil.KCMDeploymentName)

	// Shoot is reconciling successfully but reports an infra auth error.
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeReconcile, gardencorev1beta1.LastOperationStateSucceeded)
	setShootLastErrorCodes(cluster, shoot, gardencorev1beta1.ErrorInfraUnauthorized)
	createCluster(g, crClient, cluster)

	result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: namespace}})
	g.Expect(err).ToNot(HaveOccurred())
	// While the hold is active the reconcile requeues to re-assert it, since a failed shoot emits no further events.
	g.Expect(result.RequeueAfter).To(Equal(infraAuthErrorRequeueInterval), "hold reconcile should requeue to re-assert the hold")

	// MCM and CA are held: scaled to 0 and carrying all three annotations.
	for _, name := range []string{"machine-controller-manager", "cluster-autoscaler"} {
		deploy := getDeployment(g, crClient, namespace, name)
		g.Expect(*deploy.Spec.Replicas).To(Equal(int32(0)), "resource %s should be scaled down to 0", name)
		g.Expect(deploy.Annotations).To(HaveKey(scaler.InfraAuthScaleDownActive), "resource %s should carry the infra-auth-scaledown marker", name)
		g.Expect(deploy.Annotations).ToNot(HaveKey(papi.MeltdownProtectionActive), "resource %s must not carry the meltdown-protection annotation on the infra-auth hold", name)
		g.Expect(deploy.Annotations).To(HaveKey("dependency-watchdog.gardener.cloud/replicas"), "resource %s should carry the replicas annotation", name)
	}
	// KCM is untouched: not flagged, so neither scaled nor annotated.
	kcm := getDeployment(g, crClient, namespace, "kube-controller-manager")
	g.Expect(*kcm.Spec.Replicas).To(Equal(int32(2)), "kube-controller-manager should not be scaled down")
	g.Expect(kcm.Annotations).ToNot(HaveKey(scaler.InfraAuthScaleDownActive))
	// The prober must keep running during the hold.
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, util.GetEffectiveNodeConditionsForWorkers(shoot))

	// An operator (or any external actor) manually scales MCM back up while the shoot is still failing. A subsequent
	// reconcile must re-assert the hold and scale it back down to 0.
	mcm := getDeployment(g, crClient, namespace, "machine-controller-manager")
	mcm.Spec.Replicas = ptr.To(int32(2))
	g.Expect(crClient.Update(ctx, mcm)).To(Succeed())
	result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: namespace}})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result.RequeueAfter).To(Equal(infraAuthErrorRequeueInterval))
	reassertedMCM := getDeployment(g, crClient, namespace, "machine-controller-manager")
	g.Expect(*reassertedMCM.Spec.Replicas).To(Equal(int32(0)), "manually scaled-up MCM should be re-scaled down to 0 while the hold is active")
	g.Expect(reassertedMCM.Annotations).To(HaveKey(scaler.InfraAuthScaleDownActive))

	// Recovery (issue-1 case): the infra auth error code clears, but the shoot is still Failed for an unrelated reason.
	// The hold is tied to the infra auth error specifically, not to overall reconcile success, so it must be RELEASED
	// now rather than held hostage to the unrelated failure.
	// Note: the manager is running and reconciles the cluster on the watch event too, so we assert the end state
	// (marker removed) with Eventually rather than the RequeueAfter of one specific explicit Reconcile call — which
	// reconcile instance observes and clears the marker is racy and not part of the contract.
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeReconcile, gardencorev1beta1.LastOperationStateFailed)
	setShootLastErrorCodes(cluster, shoot)
	updateCluster(g, crClient, cluster)
	_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: namespace}})
	g.Expect(err).ToNot(HaveOccurred())
	for _, name := range []string{"machine-controller-manager", "cluster-autoscaler"} {
		g.Eventually(func() bool {
			deploy := getDeployment(g, crClient, namespace, name)
			_, held := deploy.Annotations[scaler.InfraAuthScaleDownActive]
			return held
		}, 10*time.Second, time.Second).Should(BeFalse(), "resource %s hold must be released once the infra auth error clears, even if the shoot is still failing for another reason", name)
	}

	// Non-ondemand gate: flip the domain to a non-"ondemand" value and report an infra auth error. The feature must be
	// a complete no-op — no requeue, and no infra-auth-scaledown marker is applied to MCM/CA.
	shoot.Spec.DNS = &gardencorev1beta1.DNS{Domain: ptr.To("api.shoot--test.example.com")}
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeReconcile, gardencorev1beta1.LastOperationStateFailed)
	setShootLastErrorCodes(cluster, shoot, gardencorev1beta1.ErrorInfraUnauthorized)
	updateCluster(g, crClient, cluster)
	result, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: namespace}})
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(result.RequeueAfter).To(BeZero(), "non-ondemand shoot must not trigger the infra-auth requeue")
	g.Consistently(func() bool {
		for _, name := range []string{"machine-controller-manager", "cluster-autoscaler"} {
			deploy := getDeployment(g, crClient, namespace, name)
			if _, held := deploy.Annotations[scaler.InfraAuthScaleDownActive]; held {
				return true
			}
		}
		return false
	}, 3*time.Second, time.Second).Should(BeFalse(), "non-ondemand shoot must never get the infra-auth-scaledown marker")

	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
	g.Expect(client.IgnoreNotFound(crClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}))).To(Succeed())
}

func testShootCreationNotComplete(g *WithT, crClient client.Client, reconciler *Reconciler) {
	testCases := []struct {
		lastOpState        gardencorev1beta1.LastOperationState
		shouldCreateProber bool
	}{
		{gardencorev1beta1.LastOperationStateProcessing, false},
		{gardencorev1beta1.LastOperationStatePending, false},
		{gardencorev1beta1.LastOperationStateError, false},
		{gardencorev1beta1.LastOperationStateAborted, false},
		{gardencorev1beta1.LastOperationStateSucceeded, true},
	}

	for _, testCase := range testCases {
		cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).WithNodeMonitorGracePeriod(shootKCMNodeMonitorGracePeriod).Build()
		g.Expect(err).ToNot(HaveOccurred())
		setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeCreate, testCase.lastOpState)
		createCluster(g, crClient, cluster)
		if testCase.shouldCreateProber {
			expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
			proberShouldBePresent(g, reconciler, cluster, *shootKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
		} else {
			proberShouldNotBePresent(g, reconciler, cluster)
		}
		deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
	}
}

func testShootIsMigrating(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	createCluster(g, crClient, cluster)
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeMigrate, "")
	updateCluster(g, crClient, cluster)
	proberShouldNotBePresent(g, reconciler, cluster)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func testShootRestoringIsNotComplete(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	// cluster migration starts
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeMigrate, "")
	updateCluster(g, crClient, cluster)
	proberShouldNotBePresent(g, reconciler, cluster)
	// cluster migrate done, restore in progress
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeRestore, gardencorev1beta1.LastOperationStateProcessing)
	updateCluster(g, crClient, cluster)
	proberShouldNotBePresent(g, reconciler, cluster)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func testLastOperationIsRestoreAndSuccessful(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeRestore, gardencorev1beta1.LastOperationStateSucceeded)
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func testLastOperationIsShootReconciliation(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, shoot, err := testutil.NewClusterBuilder().WithWorkerCount(1).Build()
	g.Expect(err).ToNot(HaveOccurred())
	setShootLastOperationStatus(cluster, shoot, gardencorev1beta1.LastOperationTypeReconcile, "")
	createCluster(g, crClient, cluster)
	expectedWorkerNodeConditions := util.GetEffectiveNodeConditionsForWorkers(shoot)
	proberShouldBePresent(g, reconciler, cluster, defaultKCMNodeMonitorGracePeriod, expectedWorkerNodeConditions)
	deleteClusterAndCheckIfProberRemoved(g, crClient, reconciler, cluster)
}

func testShootHasNoWorkers(g *WithT, crClient client.Client, reconciler *Reconciler) {
	cluster, _, err := testutil.NewClusterBuilder().Build()
	g.Expect(err).ToNot(HaveOccurred())
	createCluster(g, crClient, cluster)
	proberShouldNotBePresent(g, reconciler, cluster)
}

func proberShouldBePresent(g *WithT, reconciler *Reconciler, cluster *gardenerv1alpha1.Cluster, expectedKCMNodeMonitorGraceDuration metav1.Duration, expectedWorkerNodeConditions map[string][]string) {
	g.Eventually(func() bool {
		prober, ok := reconciler.ProberMgr.GetProber(cluster.Name)
		return ok && reflect.DeepEqual(*prober.GetConfig().KCMNodeMonitorGraceDuration, expectedKCMNodeMonitorGraceDuration) && !prober.AreWorkerNodeConditionsStale(expectedWorkerNodeConditions) && !prober.IsClosed()
	}, 10*time.Second, 1*time.Second).Should(BeTrue())
}

func proberShouldNotBePresent(g *WithT, reconciler *Reconciler, cluster *gardenerv1alpha1.Cluster) {
	g.Eventually(func() int { return len(reconciler.ProberMgr.GetAllProbers()) }, 10*time.Second, 1*time.Second).Should(Equal(0))
	prober, ok := reconciler.ProberMgr.GetProber(cluster.Name)
	g.Expect(ok).To(BeFalse())
	g.Expect(prober).To(Equal(proberpackage.Prober{}))
}

func validateIfFileExists(file string, g *WithT) {
	var err error
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		log.Fatalf("%s does not exist. This should not have happened. Check testdata directory.\n", file)
	}
	g.Expect(err).ToNot(HaveOccurred(), "File at path %v should exist")
}

func buildScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	localSchemeBuilder := runtime.NewSchemeBuilder(
		clientgoscheme.AddToScheme,
		gardenerv1alpha1.AddToScheme,
	)
	utilruntime.Must(localSchemeBuilder.AddToScheme(scheme))
	return scheme
}
