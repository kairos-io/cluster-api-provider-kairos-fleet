/*
Copyright 2026.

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

package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/kairos-io/cluster-api-provider-kairos-fleet/api/v1alpha1"
	"github.com/kairos-io/cluster-api-provider-kairos-fleet/internal/fleet"
)

const (
	testImageV1  = "v1.0.0"
	testImageV2  = "v2.0.0"
	testSourceV2 = "oci:registry.example/kairos:v2.0.0"
)

// reportedNode is a node whose reported state a test changes between reconciles.
type reportedNode struct {
	mu   sync.Mutex
	node fleet.Node
}

func newReportedNode(version string) *reportedNode {
	hb := time.Now().Add(time.Hour)
	return &reportedNode{node: fleet.Node{
		ID: testNodeID, Hostname: testHostname, Phase: fleet.PhaseOnline, LastHeartbeat: &hb,
		BootState: fleet.BootStateActive, OSRelease: map[string]string{fleet.OSReleaseVersion: version},
	}}
}

func (f *reportedNode) set(change func(n *fleet.Node)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.node)
}

func (f *reportedNode) get(context.Context, string) (*fleet.Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.node
	return &n, nil
}

func osImage(version, source string) *infrav1.OSImage {
	return &infrav1.OSImage{Version: version, Source: source}
}

// withFleetMachine edits the fixture's KairosFleetMachine.
func withFleetMachine(objs []client.Object, edit func(kfm *infrav1.KairosFleetMachine)) []client.Object {
	for _, o := range objs {
		if kfm, ok := o.(*infrav1.KairosFleetMachine); ok {
			edit(kfm)
		}
	}
	return objs
}

// claimedFixture is a machine that has claimed its node and not yet applied its
// bootstrap cloud-config.
func claimedFixture(image *infrav1.OSImage) []client.Object {
	return withFleetMachine(testFixture(true), func(kfm *infrav1.KairosFleetMachine) {
		kfm.Annotations = map[string]string{infrav1.NodeIDAnnotation: testNodeID, claimKeyAnnotation: "kfm-uid"}
		kfm.Spec.OSImage = image
	})
}

// provisionedFixture is a machine whose node joined after its bootstrap reboot.
func provisionedFixture(image *infrav1.OSImage) []client.Object {
	return withFleetMachine(testFixture(true), func(kfm *infrav1.KairosFleetMachine) {
		kfm.Annotations = map[string]string{
			infrav1.NodeIDAnnotation:     testNodeID,
			claimKeyAnnotation:           "kfm-uid",
			cloudConfigAppliedAnnotation: cloudConfigAppliedValue,
			rebootRequestedAtAnnotation:  time.Now().Add(-time.Hour).UTC().Format(time.RFC3339),
		}
		kfm.Spec.ProviderID = ptr.To(providerIDPrefix + testNodeID)
		kfm.Spec.OSImage = image
		kfm.Status.Initialization.Provisioned = ptr.To(true)
		kfm.Status.Conditions = []metav1.Condition{{
			Type: clusterv1.ReadyCondition, Status: metav1.ConditionTrue, Reason: "Provisioned",
			LastTransitionTime: metav1.Now(),
		}}
	})
}

func osImageCondition(t *testing.T, kfm *infrav1.KairosFleetMachine) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(kfm.Status.Conditions, infrav1.OSImageUpToDateCondition)
}

func TestOSImage_UpgradesANewlyClaimedNodeBeforeBootstrap(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, claimedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 || fc.Upgrades[0] != (fleet.UpgradeCall{NodeID: testNodeID, Source: testSourceV2}) {
		t.Fatalf("expected one upgrade of %s to %s, got %+v", testNodeID, testSourceV2, fc.Upgrades)
	}
	if len(fc.Applies) != 0 {
		t.Fatalf("bootstrap cloud-config applied before the node runs its image: %+v", fc.Applies)
	}
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Reason != infrav1.OSImageUpgradingReason {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageUpgradingReason)
	}

	node.set(func(n *fleet.Node) { n.OSRelease[fleet.OSReleaseVersion] = testImageV2 })
	reconcileKFM(t, r)
	if len(fc.Applies) != 1 {
		t.Fatalf("expected the bootstrap cloud-config once the node runs its image, got %+v", fc.Applies)
	}
	kfm := getKFM(t, c)
	if cond := osImageCondition(t, kfm); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("OSImageUpToDate = %+v, want True", cond)
	}
	if kfm.Annotations[upgradeVersionAnnotation] != "" {
		t.Fatalf("upgrade bookkeeping left after the upgrade finished: %v", kfm.Annotations)
	}
}

func TestOSImage_BootstrapsANodeAlreadyOnItsImage(t *testing.T) {
	node := newReportedNode(testImageV2)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, _ := newReconciler(t, fc, claimedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 0 || len(fc.Applies) != 1 {
		t.Fatalf("upgrades %+v, applies %+v; want none and one", fc.Upgrades, fc.Applies)
	}
}

func TestOSImage_UpgradesAProvisionedMachineInPlace(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 {
		t.Fatalf("expected one upgrade, got %+v", fc.Upgrades)
	}

	// The node goes down to install the image: the machine stays provisioned and
	// Ready, and the upgrade isn't sent again.
	node.set(func(n *fleet.Node) { n.Phase = fleet.PhaseOffline })
	reconcileKFM(t, r)
	kfm := getKFM(t, c)
	if len(fc.Upgrades) != 1 {
		t.Fatalf("upgrade sent again while the node was down: %+v", fc.Upgrades)
	}
	if !meta.IsStatusConditionTrue(kfm.Status.Conditions, clusterv1.ReadyCondition) ||
		!ptr.Deref(kfm.Status.Initialization.Provisioned, false) {
		t.Fatalf("machine stopped being provisioned and Ready during its upgrade: %+v", kfm.Status)
	}

	node.set(func(n *fleet.Node) {
		n.Phase = fleet.PhaseOnline
		n.OSRelease[fleet.OSReleaseVersion] = testImageV2
		n.UpgradeState = fleet.UpgradeStateDone
	})
	reconcileKFM(t, r)
	kfm = getKFM(t, c)
	if cond := osImageCondition(t, kfm); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("OSImageUpToDate = %+v, want True", cond)
	}
	if kfm.Status.OSVersion != testImageV2 || kfm.Status.BootState != fleet.BootStateActive {
		t.Fatalf("status reports %s from %s, want %s from active", kfm.Status.OSVersion, kfm.Status.BootState, testImageV2)
	}
}

func TestOSImage_WaitsForAnOfflineNodeBeforeSendingAnUpgrade(t *testing.T) {
	node := newReportedNode(testImageV1)
	node.set(func(n *fleet.Node) { n.Phase = fleet.PhaseOffline })
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, _ := newReconciler(t, fc, claimedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 0 {
		t.Fatalf("upgrade sent to an offline node: %+v", fc.Upgrades)
	}
}

func TestOSImage_ReportsAFallbackToThePassiveSlotAndDoesNotRetryIt(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))
	reconcileKFM(t, r)

	now := time.Now()
	node.set(func(n *fleet.Node) {
		n.BootState = fleet.BootStatePassive
		n.UpgradeState = fleet.UpgradeStateFailed
		n.UpgradeRequestedAt = &now
	})
	reconcileKFM(t, r)
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 {
		t.Fatalf("failed upgrade sent again: %+v", fc.Upgrades)
	}
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Reason != infrav1.OSImageUpgradeFailedReason {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageUpgradeFailedReason)
	}

	// A new version starts a new upgrade.
	kfm := getKFM(t, c)
	kfm.Spec.OSImage = osImage("v2.0.1", "oci:registry.example/kairos:v2.0.1")
	if err := c.Update(context.Background(), kfm); err != nil {
		t.Fatalf("update: %v", err)
	}
	node.set(func(n *fleet.Node) { n.BootState = fleet.BootStateActive })
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 2 || fc.Upgrades[1].Source != "oci:registry.example/kairos:v2.0.1" {
		t.Fatalf("expected a second upgrade to the new version, got %+v", fc.Upgrades)
	}
}

func TestOSImage_IgnoresAFailureFromAnEarlierUpgrade(t *testing.T) {
	node := newReportedNode(testImageV1)
	earlier := time.Now().Add(-24 * time.Hour)
	node.set(func(n *fleet.Node) {
		n.UpgradeState = fleet.UpgradeStateFailed
		n.UpgradeRequestedAt = &earlier
	})
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	reconcileKFM(t, r)
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Reason != infrav1.OSImageUpgradingReason {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageUpgradingReason)
	}
}

func TestOSImage_ReportsAnUpgradeTheNodeRefused(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{
		GetNodeFunc: node.get,
		GetCommandsFunc: func(context.Context, string) ([]fleet.Command, error) {
			return []fleet.Command{{ID: "fake-upgrade", Command: fleet.CommandUpgrade, Phase: fleet.CommandPhaseFailed,
				Result: "command not allowed"}}, nil
		},
	}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	reconcileKFM(t, r)
	cond := osImageCondition(t, getKFM(t, c))
	if cond == nil || cond.Reason != infrav1.OSImageUpgradeFailedReason {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageUpgradeFailedReason)
	}
}

func TestOSImage_LeavesANodeAloneWithoutAnImage(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(nil))

	reconcileKFM(t, r)
	kfm := getKFM(t, c)
	if len(fc.Upgrades) != 0 {
		t.Fatalf("upgrade sent with no image asked for: %+v", fc.Upgrades)
	}
	if osImageCondition(t, kfm) != nil {
		t.Fatalf("OSImageUpToDate set with no image asked for")
	}
	if kfm.Status.OSVersion != testImageV1 {
		t.Fatalf("status.osVersion = %q, want %q", kfm.Status.OSVersion, testImageV1)
	}
}

const (
	testK8sV1 = "v1.36.2+k0s.0"
	testK8sV2 = "v1.37.1+k0s.0"
)

func getMachine(t *testing.T, c client.Client, name string) *clusterv1.Machine {
	t.Helper()
	m := &clusterv1.Machine{}
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, m); err != nil {
		t.Fatalf("get Machine %s: %v", name, err)
	}
	return m
}

// withMachine edits the fixture's Machine.
func withMachine(objs []client.Object, edit func(m *clusterv1.Machine)) []client.Object {
	for _, o := range objs {
		if m, ok := o.(*clusterv1.Machine); ok && m.Name == "m" {
			edit(m)
		}
	}
	return objs
}

func controlPlaneMachine(name, version string) *clusterv1.Machine {
	return &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name, Labels: map[string]string{
			clusterv1.ClusterNameLabel: "cl", clusterv1.MachineControlPlaneLabel: "",
		}},
		Spec: clusterv1.MachineSpec{ClusterName: "cl", Version: version},
	}
}

func TestOSImage_HoldsRemediationWhileAProvisionedNodeUpgrades(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 {
		t.Fatalf("expected one upgrade, got %+v", fc.Upgrades)
	}
	if _, ok := getMachine(t, c, "m").Annotations[clusterv1.MachineSkipRemediationAnnotation]; !ok {
		t.Fatal("the Machine can be remediated while its node reboots into the new image")
	}

	node.set(func(n *fleet.Node) { n.OSRelease[fleet.OSReleaseVersion] = testImageV2 })
	reconcileKFM(t, r)
	if _, ok := getMachine(t, c, "m").Annotations[clusterv1.MachineSkipRemediationAnnotation]; ok {
		t.Fatal("skip-remediation left on the Machine after its node runs the new image")
	}
}

func TestOSImage_ReleasesRemediationWhenTheUpgradeFails(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))
	reconcileKFM(t, r)

	now := time.Now()
	node.set(func(n *fleet.Node) {
		n.BootState = fleet.BootStatePassive
		n.UpgradeState = fleet.UpgradeStateFailed
		n.UpgradeRequestedAt = &now
	})
	reconcileKFM(t, r)
	if _, ok := getMachine(t, c, "m").Annotations[clusterv1.MachineSkipRemediationAnnotation]; ok {
		t.Fatal("skip-remediation left on the Machine after its upgrade failed")
	}
}

func TestOSImage_KeepsASkipRemediationItDidNotSet(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	objs := withMachine(provisionedFixture(osImage(testImageV2, testSourceV2)), func(m *clusterv1.Machine) {
		m.Annotations = map[string]string{clusterv1.MachineSkipRemediationAnnotation: ""}
	})
	r, c := newReconciler(t, fc, objs)

	reconcileKFM(t, r)
	node.set(func(n *fleet.Node) { n.OSRelease[fleet.OSReleaseVersion] = testImageV2 })
	reconcileKFM(t, r)
	if _, ok := getMachine(t, c, "m").Annotations[clusterv1.MachineSkipRemediationAnnotation]; !ok {
		t.Fatal("removed a skip-remediation the control plane set")
	}
}

func TestOSImage_AWorkerWaitsForItsControlPlane(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	objs := withMachine(provisionedFixture(osImage(testImageV2, testSourceV2)), func(m *clusterv1.Machine) {
		m.Spec.Version = testK8sV2
	})
	objs = append(objs, controlPlaneMachine("cp-0", testK8sV2), controlPlaneMachine("cp-1", testK8sV1))
	r, c := newReconciler(t, fc, objs)

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 0 {
		t.Fatalf("worker upgraded ahead of its control plane: %+v", fc.Upgrades)
	}
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Reason != infrav1.OSImageWaitingForControlPlaneReason {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageWaitingForControlPlaneReason)
	}

	cp := getMachine(t, c, "cp-1")
	cp.Spec.Version = testK8sV2
	if err := c.Update(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 {
		t.Fatalf("expected the upgrade once the control plane runs %s, got %+v", testK8sV2, fc.Upgrades)
	}
}

func TestOSImage_WaitsForClusterAPIToStartAnInPlaceUpdate(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	objs := withFleetMachine(provisionedFixture(osImage(testImageV2, testSourceV2)), func(kfm *infrav1.KairosFleetMachine) {
		kfm.Annotations[clusterv1.UpdateInProgressAnnotation] = ""
	})
	r, c := newReconciler(t, fc, objs)

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 0 {
		t.Fatalf("upgrade sent before Cluster API marked the update pending: %+v", fc.Upgrades)
	}

	m := getMachine(t, c, "m")
	m.Annotations = map[string]string{runtimev1.PendingHooksAnnotation: "UpdateMachine"}
	if err := c.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 {
		t.Fatalf("expected the upgrade once UpdateMachine is pending, got %+v", fc.Upgrades)
	}
}
