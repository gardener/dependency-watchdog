// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

//go:build kind_tests

package scaler

import (
	"context"
	"reflect"
	"testing"
	"time"

	papi "github.com/gardener/dependency-watchdog/api/prober"
	kind "github.com/gardener/dependency-watchdog/internal/test"
	"github.com/gardener/dependency-watchdog/internal/util"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"

	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/pointer"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	kindTestEnv      kind.KindCluster
	scalerTestLogger = logr.Discard()
)

const (
	namespace                                        = "default"
	deploymentImageName                              = "nginx:1.14.2"
	ignoreScaleAnnotationKey                         = "dependency-watchdog.gardener.cloud/ignore-scaling"
	defaultTestResourceCheckTimeout                  = 1 * time.Minute
	defaultTestResourceCheckInterval                 = 1 * time.Second
	defaultTestScaleResourceBackoff                  = 100 * time.Millisecond
	expectedSpecReplicasAfterSuccessfulScaleDownTest = 0
)

func TestScalerSuite(t *testing.T) {
	g := NewWithT(t)
	tearDownScalerTests := setUpScalerTests(g)
	defer tearDownScalerTests(g)
	tests := []struct {
		title string
		run   func(t *testing.T)
	}{
		{"test getting scale subresource times out", testGettingScaleSubResourceTimesOut},
		{"test scaling when kind of a resource is invalid", testScalingWhenKindOfResourceIsInvalid},
		//{"test waitTillMinTargetReplicasReached returns an error", testWaitTillMinTargetReplicasReachedReturnsError},
		{"test scaling when mandatory resource(optional is false in resourceInfo) is not found", testScalingWhenMandatoryResourceNotFound},
		{"test scaling when optional resource(optional is true in resourceInfo) is not found", testScalingWhenOptionalResourceNotFound},
		{"test scale down then scale up when ignore scaling annotation is not present", testScaleDownThenScaleUpWhenIgnoreScalingAnnotationIsNotPresent},
		{"test scale down then scale up when ignore scaling annotation is present", testScaleDownThenScaleUpWhenIgnoreScalingAnnotationIsPresent},
		{"test scale up should not happen if current replica count is positive", testResourceShouldNotScaleUpIfCurrentReplicaCountIsPositive},
		{"test scale up when replica annotation has invalid value", testScaleUpShouldReturnErrorWhenReplicasAnnotationsHasInvalidValue},
		{"test infra auth hold scaler scales MCM and CA to 0 and sets InfraAuthScaleDownActive, not MeltdownProtectionActive", testInfraAuthScaleDownSetsAnnotationAndHoldsAtZero},
		{"test infra auth hold scaler installs marker when resource is already at zero", testInfraAuthScaleDownInstallsMarkerWhenAlreadyAtZero},
		{"test infra auth hold scaler preserves a pre-existing meltdown marker", testInfraAuthHoldPreservesMeltdownMarker},
		{"test normal scaler skips a resource held by infra auth error and preserves meltdown", testNormalScalerSkipsResourceHeldByInfraAuthError},
		{"test normal scale-down records meltdown on an auth-held resource already at zero", testNormalScaleDownRecordsMeltdownOnAuthHeldResourceAtZero},
		{"test normal scale-down scales down an auth-held resource that is above zero", testNormalScaleDownScalesDownAuthHeldResourceAboveZero},
		{"test normal scale-up clears a stale meltdown marker on an auth-held resource", testNormalScaleUpClearsStaleMeltdownOnAuthHeldResource},
		{"test infra auth hold scaler respects the ignore-scaling annotation", testInfraAuthHoldRespectsIgnoreScaling},
	}
	for _, test := range tests {
		test := test
		t.Run(test.title, func(t *testing.T) {
			test.run(t)
		})
		err := kindTestEnv.DeleteAllDeployments(namespace)
		g.Expect(err).ToNot(HaveOccurred())
	}
}

func testScaleDownThenScaleUpWhenIgnoreScalingAnnotationIsNotPresent(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)

	table := []struct {
		mcmReplicas                 int32
		kcmReplicas                 int32
		caReplicas                  int32
		expectedScaledUpMCMReplicas int32
		expectedScaledUpKCMReplicas int32
		expectedScaledUpCAReplicas  int32
	}{
		{0, 0, 0, 1, 1, 1},
		{1, 1, 1, 1, 1, 1},
		{2, 2, 2, 2, 2, 2},
		{0, 1, 2, 1, 1, 2},
	}

	for _, entry := range table {
		createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, entry.mcmReplicas, nil)
		createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, entry.caReplicas, nil)
		createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, entry.kcmReplicas, nil)

		err := ds.ScaleDown(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		checkScaleSuccess(g, scaleDown, namespace, caObjectRef.Name, entry.caReplicas, expectedSpecReplicasAfterSuccessfulScaleDownTest)
		checkScaleSuccess(g, scaleDown, namespace, mcmObjectRef.Name, entry.mcmReplicas, expectedSpecReplicasAfterSuccessfulScaleDownTest)
		checkScaleSuccess(g, scaleDown, namespace, kcmObjectRef.Name, entry.kcmReplicas, expectedSpecReplicasAfterSuccessfulScaleDownTest)

		err = ds.ScaleUp(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		checkScaleSuccess(g, scaleUp, namespace, mcmObjectRef.Name, entry.mcmReplicas, entry.expectedScaledUpMCMReplicas)
		checkScaleSuccess(g, scaleUp, namespace, caObjectRef.Name, entry.caReplicas, entry.expectedScaledUpCAReplicas)
		checkScaleSuccess(g, scaleUp, namespace, kcmObjectRef.Name, entry.kcmReplicas, entry.expectedScaledUpKCMReplicas)

		err = kindTestEnv.DeleteAllDeployments(namespace)
		g.Expect(err).ToNot(HaveOccurred())
	}
	t.Log("scale down then scale up test finished")
}

func testScaleDownThenScaleUpWhenIgnoreScalingAnnotationIsPresent(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)
	validIgnoreScalingAnnotationMap := map[string]string{ignoreScaleAnnotationKey: "true"}
	invalidIgnoreScalingAnnotationMap := map[string]string{ignoreScaleAnnotationKey: "foo"}

	table := []struct {
		mcmReplicas                 int32
		kcmReplicas                 int32
		caReplicas                  int32
		expectedScaledUpMCMReplicas int32
		expectedScaledUpKCMReplicas int32
		expectedScaledUpCAReplicas  int32
		annotationsOnKCM            map[string]string
	}{
		{2, 2, 2, 2, 2, 2, validIgnoreScalingAnnotationMap},
		{0, 2, 2, 1, 2, 2, validIgnoreScalingAnnotationMap},
		{2, 1, 1, 2, 1, 1, validIgnoreScalingAnnotationMap},
		{2, 0, 2, 2, 0, 2, validIgnoreScalingAnnotationMap},
		{1, 2, 0, 1, 2, 1, invalidIgnoreScalingAnnotationMap},
	}

	for _, entry := range table {
		createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, entry.mcmReplicas, nil)
		createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, entry.caReplicas, nil)
		createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, entry.kcmReplicas, entry.annotationsOnKCM)

		err := ds.ScaleDown(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		checkScaleSuccess(g, scaleDown, namespace, caObjectRef.Name, entry.caReplicas, expectedSpecReplicasAfterSuccessfulScaleDownTest)
		checkScaleSuccess(g, scaleDown, namespace, mcmObjectRef.Name, entry.mcmReplicas, expectedSpecReplicasAfterSuccessfulScaleDownTest)
		if reflect.DeepEqual(entry.annotationsOnKCM, validIgnoreScalingAnnotationMap) {
			matchSpecReplicas(g, namespace, kcmObjectRef.Name, entry.kcmReplicas)
		} else {
			checkScaleSuccess(g, scaleDown, namespace, kcmObjectRef.Name, entry.kcmReplicas, expectedSpecReplicasAfterSuccessfulScaleDownTest)
		}

		err = ds.ScaleUp(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		checkScaleSuccess(g, scaleUp, namespace, mcmObjectRef.Name, entry.mcmReplicas, entry.expectedScaledUpMCMReplicas)
		checkScaleSuccess(g, scaleUp, namespace, caObjectRef.Name, entry.caReplicas, entry.expectedScaledUpCAReplicas)
		if reflect.DeepEqual(entry.annotationsOnKCM, validIgnoreScalingAnnotationMap) {
			matchSpecReplicas(g, namespace, kcmObjectRef.Name, entry.kcmReplicas)
		} else {
			checkScaleSuccess(g, scaleUp, namespace, kcmObjectRef.Name, entry.kcmReplicas, entry.expectedScaledUpKCMReplicas)
		}

		err = kindTestEnv.DeleteAllDeployments(namespace)
		g.Expect(err).ToNot(HaveOccurred())
	}
	t.Log("scale down then scale up when ignore scaling annotation is present test finished")
}

// testInfraAuthScaleDownSetsAnnotationAndHoldsAtZero verifies that an infra-auth hold scaler scales
// the flagged resources to 0 and sets the InfraAuthScaleDownActive annotation alongside the replicas annotation, and
// that it does NOT set the meltdown-protection annotation (that is reserved for genuine lease meltdowns).
func testInfraAuthScaleDownSetsAnnotationAndHoldsAtZero(t *testing.T) {
	g := NewWithT(t)
	// Flag MCM and CA; KCM is intentionally not part of this scaler (the controller filters the subset upstream).
	infoMCM := createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 1, 0, nil, pointer.Duration(0*time.Second), false)
	infoCA := createTestDeploymentDependentResourceInfo(caObjectRef.Name, 2, 0, nil, pointer.Duration(0*time.Second), true)
	holdScaler := createInfraAuthHoldScaler(g, []papi.DependentResourceInfo{infoMCM, infoCA})

	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 2, nil)
	createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, 3, nil)

	err := holdScaler.ScaleDown(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	for _, name := range []string{mcmObjectRef.Name, caObjectRef.Name} {
		deploy := matchSpecReplicas(g, namespace, name, 0)
		g.Expect(deploy.ObjectMeta.Annotations).ToNot(HaveKey(papi.MeltdownProtectionActive))
		g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(replicasAnnotationKey))
		g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(InfraAuthScaleDownActive))
	}
	t.Log("infra auth error scale down test finished")
}

// testNormalScalerSkipsResourceHeldByInfraAuthError verifies that the node-lease prober's normal scaler leaves a
// resource carrying the InfraAuthScaleDownActive annotation untouched: it does not scale it up.
func testNormalScalerSkipsResourceHeldByInfraAuthError(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	normalScaler := createDefaultScaler(g, probeCfg.DependentResourceInfos)

	// MCM is held: at 0 replicas and carrying the infra-auth-scaledown marker (and the replicas annotation), as left by
	// the hold scaler. There is no meltdown-protection annotation on the infra-auth hold. KCM and CA are healthy at 1
	// replica with no annotations.
	heldAnnotations := map[string]string{
		InfraAuthScaleDownActive: "",
		replicasAnnotationKey:    "2",
	}
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 0, heldAnnotations)
	createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, 1, nil)
	createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, 1, nil)

	err := normalScaler.ScaleUp(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	// MCM must remain held: still 0 replicas, infra-auth marker preserved.
	heldMCM := matchSpecReplicas(g, namespace, mcmObjectRef.Name, 0)
	g.Expect(heldMCM.ObjectMeta.Annotations).To(HaveKey(InfraAuthScaleDownActive))
	t.Log("normal scaler skip-on-infra-auth-hold test finished")
}

// testInfraAuthScaleDownInstallsMarkerWhenAlreadyAtZero verifies that the hold scaler installs the
// InfraAuthScaleDownActive marker even when the resource is already at 0 replicas (e.g. a lease meltdown scaled it down
// first). The hold must be recorded regardless, otherwise the normal scaler could scale the resource back up.
func testInfraAuthScaleDownInstallsMarkerWhenAlreadyAtZero(t *testing.T) {
	g := NewWithT(t)
	infoMCM := createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 1, 0, nil, pointer.Duration(0*time.Second), false)
	holdScaler := createInfraAuthHoldScaler(g, []papi.DependentResourceInfo{infoMCM})

	// MCM already at 0 with a meltdown hold and a captured replica count of 2, as left by a prior lease meltdown.
	existing := map[string]string{
		papi.MeltdownProtectionActive: "",
		replicasAnnotationKey:         "2",
	}
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 0, existing)

	err := holdScaler.ScaleDown(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	deploy := matchSpecReplicas(g, namespace, mcmObjectRef.Name, 0)
	// The infra-auth marker must now be present, the meltdown marker must be preserved (both holds coexist), and the
	// captured replica count must be untouched so the eventual scale-up restores 2.
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(InfraAuthScaleDownActive))
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(papi.MeltdownProtectionActive))
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKeyWithValue(replicasAnnotationKey, "2"))
	t.Log("infra auth hold marker-when-already-at-zero test finished")
}

// testInfraAuthHoldPreservesMeltdownMarker verifies that when the hold scaler scales a resource down from a positive
// replica count, it sets the infra-auth marker without clearing a pre-existing meltdown-protection marker: the two
// holds must be able to coexist on the same resource.
func testInfraAuthHoldPreservesMeltdownMarker(t *testing.T) {
	g := NewWithT(t)
	infoMCM := createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 1, 0, nil, pointer.Duration(0*time.Second), false)
	holdScaler := createInfraAuthHoldScaler(g, []papi.DependentResourceInfo{infoMCM})

	// MCM running at 2 replicas but already carrying a meltdown-protection marker.
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 2, map[string]string{papi.MeltdownProtectionActive: ""})

	err := holdScaler.ScaleDown(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	deploy := matchSpecReplicas(g, namespace, mcmObjectRef.Name, 0)
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(InfraAuthScaleDownActive))
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(papi.MeltdownProtectionActive), "pre-existing meltdown marker must be preserved alongside the infra-auth hold")
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKeyWithValue(replicasAnnotationKey, "2"))
	t.Log("infra auth hold preserves meltdown marker test finished")
}

// testNormalScaleDownRecordsMeltdownOnAuthHeldResourceAtZero verifies that when a lease meltdown is detected (the normal
// node-lease scaler performs a scale-down) for a resource that an infra-auth hold already scaled down to 0, the scaler
// records MeltdownProtectionActive alongside the existing infra-auth marker. This ensures the meltdown protection is not
// lost when the auth hold is later released (gardener honours only MeltdownProtectionActive).
func testNormalScaleDownRecordsMeltdownOnAuthHeldResourceAtZero(t *testing.T) {
	g := NewWithT(t)
	infoMCM := createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 1, 0, nil, pointer.Duration(0*time.Second), false)
	normalScaler := createDefaultScaler(g, []papi.DependentResourceInfo{infoMCM})

	// MCM already held at 0 by the infra-auth hold (auth marker + captured replica count), no meltdown marker yet.
	heldAnnotations := map[string]string{
		InfraAuthScaleDownActive: "",
		replicasAnnotationKey:    "2",
	}
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 0, heldAnnotations)

	err := normalScaler.ScaleDown(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	deploy := matchSpecReplicas(g, namespace, mcmObjectRef.Name, 0)
	// Both markers must now be present and the captured replica count untouched, so the meltdown survives the eventual
	// release of the infra-auth hold.
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(InfraAuthScaleDownActive))
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(papi.MeltdownProtectionActive))
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKeyWithValue(replicasAnnotationKey, "2"))
	t.Log("normal scale-down records meltdown on auth-held resource at zero test finished")
}

// testNormalScaleDownScalesDownAuthHeldResourceAboveZero verifies that if an auth-held resource is (externally) at a
// positive replica count when a lease meltdown is detected, the normal scaler scales it back to 0 and records
// MeltdownProtectionActive while preserving the infra-auth marker.
func testNormalScaleDownScalesDownAuthHeldResourceAboveZero(t *testing.T) {
	g := NewWithT(t)
	infoMCM := createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 1, 0, nil, pointer.Duration(0*time.Second), false)
	normalScaler := createDefaultScaler(g, []papi.DependentResourceInfo{infoMCM})

	// MCM carries the auth marker but has somehow been scaled up to 2 (e.g. an external actor) while still held.
	heldAnnotations := map[string]string{
		InfraAuthScaleDownActive: "",
	}
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 2, heldAnnotations)

	err := normalScaler.ScaleDown(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	deploy := matchSpecReplicas(g, namespace, mcmObjectRef.Name, 0)
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(InfraAuthScaleDownActive), "infra-auth marker must be preserved")
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(papi.MeltdownProtectionActive))
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKeyWithValue(replicasAnnotationKey, "2"))
	t.Log("normal scale-down scales down auth-held resource above zero test finished")
}

// testNormalScaleUpClearsStaleMeltdownOnAuthHeldResource verifies that when the lease meltdown has cleared (the normal
// node-lease scaler performs a scale-up) but the infra-auth hold still persists, the scaler removes the now-stale
// MeltdownProtectionActive marker while keeping the resource down (InfraAuthScaleDownActive and the saved replicas
// preserved). Without this, the stale meltdown marker would keep the resource held even after the auth hold is released.
func testNormalScaleUpClearsStaleMeltdownOnAuthHeldResource(t *testing.T) {
	g := NewWithT(t)
	infoMCM := createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 1, 0, nil, pointer.Duration(0*time.Second), false)
	normalScaler := createDefaultScaler(g, []papi.DependentResourceInfo{infoMCM})

	// MCM held at 0 by the infra-auth hold and additionally carrying a meltdown marker from an earlier lease meltdown.
	heldAnnotations := map[string]string{
		InfraAuthScaleDownActive:      "",
		papi.MeltdownProtectionActive: "",
		replicasAnnotationKey:         "2",
	}
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 0, heldAnnotations)

	// The lease meltdown has cleared, so the prober attempts a scale-up.
	err := normalScaler.ScaleUp(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	deploy := matchSpecReplicas(g, namespace, mcmObjectRef.Name, 0)
	// Resource stays down for the still-active auth hold; the stale meltdown marker is removed; auth marker and the
	// saved replica count are preserved so the eventual auth-hold release can restore the resource.
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(InfraAuthScaleDownActive), "infra-auth hold must be preserved while infra error persists")
	g.Expect(deploy.ObjectMeta.Annotations).ToNot(HaveKey(papi.MeltdownProtectionActive), "stale meltdown marker must be removed once leases recover")
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKeyWithValue(replicasAnnotationKey, "2"))
	t.Log("normal scale-up clears stale meltdown on auth-held resource test finished")
}

// testInfraAuthHoldRespectsIgnoreScaling verifies that an operator-pinned resource (carrying
// ignore-scaling: "true") is left completely untouched by the infra-auth hold scaler: its replicas are not
// changed and the InfraAuthScaleDownActive marker is not added, even when the shoot reports an infra auth error.
func testInfraAuthHoldRespectsIgnoreScaling(t *testing.T) {
	g := NewWithT(t)
	infoMCM := createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 1, 0, nil, pointer.Duration(0*time.Second), false)
	holdScaler := createInfraAuthHoldScaler(g, []papi.DependentResourceInfo{infoMCM})

	// MCM is explicitly pinned by an operator via the ignore-scaling annotation and is running at 2 replicas.
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 2, map[string]string{ignoreScaleAnnotationKey: "true"})

	err := holdScaler.ScaleDown(context.Background())
	g.Expect(err).ToNot(HaveOccurred())

	// The resource must be left alone: replicas unchanged and no infra-auth marker applied.
	deploy := matchSpecReplicas(g, namespace, mcmObjectRef.Name, 2)
	g.Expect(deploy.ObjectMeta.Annotations).ToNot(HaveKey(InfraAuthScaleDownActive), "ignore-scaling resource must not be held by the infra-auth scaler")
	g.Expect(deploy.ObjectMeta.Annotations).To(HaveKeyWithValue(ignoreScaleAnnotationKey, "true"))
	t.Log("infra auth hold respects ignore-scaling test finished")
}

func testScalingWhenMandatoryResourceNotFound(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)
	table := []struct {
		mcmReplicas                          int32
		caReplicas                           int32
		scalingFn                            func(ctx context.Context) error
		op                                   operation
		unscaledResourceName                 string
		scaledResourceName                   string
		expectedUnscaledResourceSpecReplicas int32
		expectedScaledResourceSpecReplicas   int32
	}{
		{0, 0, ds.ScaleUp, scaleUp, mcmObjectRef.Name, caObjectRef.Name, 0, 1},
		{2, 2, ds.ScaleDown, scaleDown, caObjectRef.Name, mcmObjectRef.Name, 2, expectedSpecReplicasAfterSuccessfulScaleDownTest},
	}
	for _, entry := range table {
		createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, entry.mcmReplicas, nil)
		createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, entry.caReplicas, nil)

		err := entry.scalingFn(context.Background())
		g.Expect(err).ToNot(BeNil())
		g.Expect(err.Error()).To(ContainSubstring("\"" + kcmObjectRef.Name + "\" not found"))
		matchSpecReplicas(g, namespace, entry.unscaledResourceName, entry.expectedUnscaledResourceSpecReplicas)
		checkScaleSuccess(g, entry.op, namespace, entry.scaledResourceName, entry.expectedUnscaledResourceSpecReplicas, entry.expectedScaledResourceSpecReplicas)

		err = kindTestEnv.DeleteAllDeployments(namespace)
		g.Expect(err).ToNot(HaveOccurred())
	}
	t.Log("scaling when mandatory resource not found test finished")
}

func testScalingWhenOptionalResourceNotFound(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)
	table := []struct {
		mcmReplicas               int32
		kcmReplicas               int32
		expectedScaledMCMReplicas int32
		expectedScaledCAReplicas  int32
		scalingFn                 func(context.Context) error
		op                        operation
	}{
		{0, 0, 1, 1, ds.ScaleUp, scaleUp},
		{2, 2, expectedSpecReplicasAfterSuccessfulScaleDownTest, expectedSpecReplicasAfterSuccessfulScaleDownTest, ds.ScaleDown, scaleDown},
	}
	for _, entry := range table {
		createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, entry.mcmReplicas, nil)
		createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, entry.kcmReplicas, nil)

		err := entry.scalingFn(context.Background())
		g.Expect(err).ToNot(HaveOccurred())
		checkScaleSuccess(g, entry.op, namespace, mcmObjectRef.Name, entry.mcmReplicas, entry.expectedScaledMCMReplicas)
		checkScaleSuccess(g, entry.op, namespace, kcmObjectRef.Name, entry.kcmReplicas, entry.expectedScaledCAReplicas)

		err = kindTestEnv.DeleteAllDeployments(namespace)
		g.Expect(err).ToNot(HaveOccurred())
	}
	t.Log("scaling when optional resource not found test finished")
}

func testGettingScaleSubResourceTimesOut(t *testing.T) {
	g := NewWithT(t)
	timeout := time.Nanosecond
	probeCfg := createProbeConfig(&timeout)
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)

	table := []struct {
		mcmReplicas               int32
		kcmReplicas               int32
		caReplicas                int32
		expectedScaledMCMReplicas int32
		expectedScaledKCMReplicas int32
		expectedScaledCAReplicas  int32
		scalingFn                 func(context.Context) error
		errorString               string
	}{
		{0, 0, 0, 0, 0, 0, ds.ScaleUp, "context deadline exceeded"},
		{1, 1, 1, 1, 1, 1, ds.ScaleDown, "context deadline exceeded"},
	}

	for _, entry := range table {
		createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, entry.mcmReplicas, nil)
		createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, entry.caReplicas, nil)
		createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, entry.kcmReplicas, nil)

		err := entry.scalingFn(context.Background())
		g.Expect(err).ToNot(BeNil())
		g.Expect(err.Error()).To(ContainSubstring(entry.errorString))
		matchSpecReplicas(g, namespace, caObjectRef.Name, entry.expectedScaledCAReplicas)
		matchSpecReplicas(g, namespace, kcmObjectRef.Name, entry.expectedScaledKCMReplicas)
		matchSpecReplicas(g, namespace, mcmObjectRef.Name, entry.expectedScaledMCMReplicas)

		err = kindTestEnv.DeleteAllDeployments(namespace)
		g.Expect(err).ToNot(HaveOccurred())
	}
	t.Log("updateResourceAndScale times out test finished")
}

func testScalingWhenKindOfResourceIsInvalid(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	probeCfg.DependentResourceInfos[1].Ref.Kind = "Depoyment" // "Depoyment" is misspelled intentionally
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)

	table := []struct {
		mcmReplicas                          int32
		kcmReplicas                          int32
		caReplicas                           int32
		scalingFn                            func(context.Context) error
		op                                   operation
		errorString                          string
		scaledResourceName                   string
		unscaledResourceNames                []string
		expectedScaledResourceSpecReplicas   int32
		expectedUnscaledResourceSpecReplicas []int32
	}{
		{0, 0, 0, ds.ScaleUp, scaleUp, "no matches for kind \"Depoyment\" in version \"apps/v1\"", caObjectRef.Name, []string{mcmObjectRef.Name, kcmObjectRef.Name}, 1, []int32{0, 0}},
		{2, 2, 2, ds.ScaleDown, scaleDown, "no matches for kind \"Depoyment\" in version \"apps/v1\"", mcmObjectRef.Name, []string{caObjectRef.Name, kcmObjectRef.Name}, expectedSpecReplicasAfterSuccessfulScaleDownTest, []int32{2, 2}},
	}

	for _, entry := range table {
		createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, entry.mcmReplicas, nil)
		createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, entry.caReplicas, nil)
		createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, entry.kcmReplicas, nil)

		err := entry.scalingFn(context.Background())
		g.Expect(err).ToNot(BeNil())
		g.Expect(err.Error()).To(ContainSubstring(entry.errorString))
		checkScaleSuccess(g, entry.op, namespace, entry.scaledResourceName, entry.expectedScaledResourceSpecReplicas, entry.expectedScaledResourceSpecReplicas)
		for i, unscaledResName := range entry.unscaledResourceNames {
			matchSpecReplicas(g, namespace, unscaledResName, entry.expectedUnscaledResourceSpecReplicas[i])
		}

		err = kindTestEnv.DeleteAllDeployments(namespace)
		g.Expect(err).ToNot(HaveOccurred())
	}
	t.Log("scaling when res has invalid kind test finished")
}

// TODO: (rishabh-11) Move this test to use a fake client. Commented this test as it is flaky.
//func testWaitTillMinTargetReplicasReachedReturnsError(t *testing.T) {
//	g := NewWithT(t)
//	probeCfg := createProbeConfig(nil)
//	ds := createScaler(g, probeCfg, 0*time.Millisecond, 1*time.Millisecond, 1*time.Millisecond)
//
//	table := []struct {
//		mcmReplicas               int32
//		kcmReplicas               int32
//		caReplicas                int32
//		expectedScaledMCMReplicas int32
//		expectedScaledKCMReplicas int32
//		expectedScaledCAReplicas  int32
//		scalingFn                 func(context.Context) error
//		op                        operation
//		errorString               string
//	}{
//		{0, 0, 0, 0, 0, 1, ds.ScaleUp, scaleUp, fmt.Sprintf("timed out waiting for {namespace: %s, resource: %s} to reach minTargetReplicas", namespace, caObjectRef.Name)},
//		{2, 2, 2, expectedSpecReplicasAfterSuccessfulScaleDownTest, expectedSpecReplicasAfterSuccessfulScaleDownTest, 2, ds.ScaleDown, scaleDown, "timed out waiting"}, // mcm or kcm can return error hence short string is used
//	}
//
//	for _, entry := range table {
//		createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, entry.mcmReplicas, nil)
//		createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, entry.caReplicas, nil)
//		createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, entry.kcmReplicas, nil)
//
//		err := entry.scalingFn(context.Background())
//		g.Expect(err).ToNot(BeNil())
//		g.Expect(err.Error()).To(ContainSubstring(entry.errorString))
//		matchSpecReplicas(g, namespace, caObjectRef.Name, entry.expectedScaledCAReplicas)
//		matchSpecReplicas(g, namespace, kcmObjectRef.Name, entry.expectedScaledKCMReplicas)
//		matchSpecReplicas(g, namespace, mcmObjectRef.Name, entry.expectedScaledMCMReplicas)
//
//		err = kindTestEnv.DeleteAllDeployments(namespace)
//		g.Expect(err).ToNot(HaveOccurred())
//	}
//	t.Log("WaitTillMinTargetReplicasReached returns error test finished")
//}

func testResourceShouldNotScaleUpIfCurrentReplicaCountIsPositive(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 0, nil)
	createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, 0, nil)
	createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, 1, map[string]string{replicasAnnotationKey: "2"})

	err := ds.ScaleUp(context.Background())
	g.Expect(err).ToNot(HaveOccurred())
	checkScaleSuccess(g, scaleUp, namespace, caObjectRef.Name, 0, 1)
	checkScaleSuccess(g, scaleUp, namespace, kcmObjectRef.Name, 1, 1)
	matchSpecReplicas(g, namespace, mcmObjectRef.Name, 1)

	err = kindTestEnv.DeleteAllDeployments(namespace)
	g.Expect(err).ToNot(HaveOccurred())
	t.Log("Resource should not scale up if current replica count is positive test finished")
}

func testScaleUpShouldReturnErrorWhenReplicasAnnotationsHasInvalidValue(t *testing.T) {
	g := NewWithT(t)
	probeCfg := createProbeConfig(nil)
	ds := createDefaultScaler(g, probeCfg.DependentResourceInfos)
	createDeployment(g, namespace, mcmObjectRef.Name, deploymentImageName, 0, nil)
	createDeployment(g, namespace, caObjectRef.Name, deploymentImageName, 0, nil)
	createDeployment(g, namespace, kcmObjectRef.Name, deploymentImageName, 0, map[string]string{replicasAnnotationKey: "foo"})

	err := ds.ScaleUp(context.Background())
	g.Expect(err).ToNot(BeNil())
	checkScaleSuccess(g, scaleUp, namespace, caObjectRef.Name, 0, 1)
	matchSpecReplicas(g, namespace, kcmObjectRef.Name, 0)
	matchSpecReplicas(g, namespace, mcmObjectRef.Name, 0)

	err = kindTestEnv.DeleteAllDeployments(namespace)
	g.Expect(err).ToNot(HaveOccurred())
	t.Log("Res should not scale up if replica annotation is incorrect test finished")
}

// utility methods to be used by tests
// ------------------------------------------------------------------------------------------------------------------

func setUpScalerTests(g *WithT) func(g *WithT) {
	var err error
	kindTestEnv, err = kind.CreateKindCluster(kind.KindConfig{Name: "scaler-test"})
	g.Expect(err).ToNot(HaveOccurred())
	return func(g *WithT) {
		err := kindTestEnv.Delete()
		g.Expect(err).ToNot(HaveOccurred())
	}
}

func createDefaultScaler(g *WithT, dependentResourceInfos []papi.DependentResourceInfo) Scaler {
	return createScaler(g, dependentResourceInfos, defaultTestResourceCheckTimeout, defaultTestResourceCheckInterval, defaultTestScaleResourceBackoff)
}

func createScaler(g *WithT, dependentResourceInfos []papi.DependentResourceInfo, resCheckTimeout time.Duration, resCheckInterval time.Duration, scaleResBackoff time.Duration) Scaler {
	cfg := kindTestEnv.GetRestConfig()
	scalesGetter, err := util.CreateScalesGetter(cfg)
	g.Expect(err).ToNot(HaveOccurred())
	ds := NewScaler(namespace, dependentResourceInfos, kindTestEnv.GetClient(), scalesGetter, scalerTestLogger,
		withResourceCheckTimeout(resCheckTimeout), withResourceCheckInterval(resCheckInterval), withScaleResourceBackOff(scaleResBackoff))
	return ds
}

func createInfraAuthHoldScaler(g *WithT, dependentResourceInfos []papi.DependentResourceInfo) Scaler {
	cfg := kindTestEnv.GetRestConfig()
	scalesGetter, err := util.CreateScalesGetter(cfg)
	g.Expect(err).ToNot(HaveOccurred())
	return NewScaler(namespace, dependentResourceInfos, kindTestEnv.GetClient(), scalesGetter, scalerTestLogger,
		withResourceCheckTimeout(defaultTestResourceCheckTimeout), withResourceCheckInterval(defaultTestResourceCheckInterval),
		withScaleResourceBackOff(defaultTestScaleResourceBackoff), withInfraAuthScaleDown())
}

func createDeployment(g *WithT, namespace, name, deploymentImageName string, replicas int32, annotations map[string]string) {
	err := kindTestEnv.CreateDeployment(name, namespace, deploymentImageName, replicas, annotations)
	g.Expect(err).ToNot(HaveOccurred())
	g.Eventually(func() bool { return checkIfDeploymentReady(namespace, name, replicas) }, 1*time.Minute, time.Second).Should(BeTrue())
}

func checkIfDeploymentReady(namespace, name string, replicas int32) bool {
	deploy, err := kindTestEnv.GetDeployment(namespace, name)
	if err != nil {
		return false
	}
	var podList corev1.PodList
	err = kindTestEnv.GetClient().List(context.Background(), &podList, &client.ListOptions{Namespace: namespace})
	if err != nil || deploy.Status.ReadyReplicas != replicas {
		return false
	}
	return true
}

func checkScaleSuccess(g *WithT, opType operation, namespace, name string, initialReplicas, expectedSpecReplicas int32) {
	deploy := matchSpecReplicas(g, namespace, name, expectedSpecReplicas)
	if opType == scaleUp {
		g.Eventually(func() bool {
			return checkIfDeploymentReady(namespace, name, expectedSpecReplicas)
		}, 1*time.Minute, time.Second).Should(BeTrue())
		g.Expect(deploy.ObjectMeta.Annotations).ToNot(HaveKey(papi.MeltdownProtectionActive))
	} else {
		g.Eventually(func() bool {
			return checkIfDeploymentReady(namespace, name, expectedSpecReplicasAfterSuccessfulScaleDownTest)
		}, 1*time.Minute, time.Second).Should(BeTrue())
		//the check for initial replicas is done as when initial replicas is 0, no scale down happens, so no annotations are set.
		if initialReplicas != 0 {
			g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(papi.MeltdownProtectionActive))
			g.Expect(deploy.ObjectMeta.Annotations).To(HaveKey(replicasAnnotationKey))
		}
	}
}

func matchSpecReplicas(g *WithT, namespace string, name string, expectedReplicas int32) *v1.Deployment {
	deploy, err := kindTestEnv.GetDeployment(namespace, name)
	g.Expect(err).ToNot(HaveOccurred())
	g.Expect(deploy).ToNot(BeNil())
	g.Expect(*deploy.Spec.Replicas).Should(Equal(expectedReplicas))
	return deploy
}

func createProbeConfig(timeout *time.Duration) *papi.Config {
	dependentResourceInfos := createDepResourceInfoArray(timeout)
	return &papi.Config{DependentResourceInfos: dependentResourceInfos}
}

func createDepResourceInfoArray(timeout *time.Duration) []papi.DependentResourceInfo {
	var dependentResourceInfos []papi.DependentResourceInfo
	dependentResourceInfos = append(dependentResourceInfos, createTestDeploymentDependentResourceInfo(mcmObjectRef.Name, 2, 0, timeout, pointer.Duration(0*time.Second), false))
	dependentResourceInfos = append(dependentResourceInfos, createTestDeploymentDependentResourceInfo(kcmObjectRef.Name, 1, 0, timeout, pointer.Duration(0*time.Second), false))
	dependentResourceInfos = append(dependentResourceInfos, createTestDeploymentDependentResourceInfo(caObjectRef.Name, 0, 1, timeout, pointer.Duration(0*time.Second), true))
	return dependentResourceInfos
}
