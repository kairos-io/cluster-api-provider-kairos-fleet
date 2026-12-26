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
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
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

// provisionedFixture is a machine whose node joined after its bootstrap reboot, and
// which Cluster API is updating in place with UpdateMachine pending, so its node
// may be upgraded.
func provisionedFixture(image *infrav1.OSImage) []client.Object {
	objs := withFleetMachine(unrequestedFixture(image), func(kfm *infrav1.KairosFleetMachine) {
		kfm.Annotations[clusterv1.UpdateInProgressAnnotation] = ""
	})
	return withMachine(objs, func(m *clusterv1.Machine) {
		m.Annotations = map[string]string{runtimev1.PendingHooksAnnotation: "UpdateMachine"}
	})
}

// unrequestedFixture is provisionedFixture with no owner having started an update.
func unrequestedFixture(image *infrav1.OSImage) []client.Object {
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

// upgradeCommands is a GetCommandsFunc reporting the fake upgrade command in phase.
func upgradeCommands(phase, result string) func(context.Context, string) ([]fleet.Command, error) {
	return func(context.Context, string) ([]fleet.Command, error) {
		return []fleet.Command{{ID: "fake-upgrade", Command: fleet.CommandUpgrade, Phase: phase, Result: result}}, nil
	}
}

func expireUpgradeRetryWindow(t *testing.T, c client.Client) {
	t.Helper()
	kfm := getKFM(t, c)
	if kfm.Annotations[upgradeRetryNotBeforeAnnotation] == "" {
		t.Fatalf("expected a refused upgrade to open a retry window, annotations: %v", kfm.Annotations)
	}
	kfm.Annotations[upgradeRetryNotBeforeAnnotation] = time.Now().Add(-time.Second).UTC().Format(time.RFC3339)
	if err := c.Update(context.Background(), kfm); err != nil {
		t.Fatalf("expiring the retry window: %v", err)
	}
}

func setOSImage(t *testing.T, c client.Client, image *infrav1.OSImage) {
	t.Helper()
	kfm := getKFM(t, c)
	kfm.Spec.OSImage = image
	if err := c.Update(context.Background(), kfm); err != nil {
		t.Fatalf("update: %v", err)
	}
}

func TestOSImage_RetriesAnUpgradeTheNodeRefusedAfterAPause(t *testing.T) {
	for _, tc := range []struct {
		phase, result, wantInMessage, notInMessage string
	}{
		{fleet.CommandPhaseFailed, "command not allowed", "refused or could not install it: command not allowed", ""},
		{fleet.CommandPhaseExpired, "", "expired before the node picked it up", "refused"},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			node := newReportedNode(testImageV1)
			fc := &fleet.FakeClient{GetNodeFunc: node.get, GetCommandsFunc: upgradeCommands(tc.phase, tc.result)}
			r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))

			reconcileKFM(t, r)
			res := reconcileKFM(t, r)
			cond := osImageCondition(t, getKFM(t, c))
			if cond == nil || cond.Reason != infrav1.OSImageUpgradingReason || !strings.Contains(cond.Message, tc.wantInMessage) ||
				(tc.notInMessage != "" && strings.Contains(cond.Message, tc.notInMessage)) {
				t.Fatalf("OSImageUpToDate = %+v, want reason %s naming %q", cond, infrav1.OSImageUpgradingReason, tc.wantInMessage)
			}
			if res.RequeueAfter <= 0 {
				t.Fatalf("no requeue after a refused upgrade: AuroraBoot is not watched")
			}

			// Not again inside the retry window.
			reconcileKFM(t, r)
			if len(fc.Upgrades) != 1 {
				t.Fatalf("upgrade sent again inside the retry window: %+v", fc.Upgrades)
			}

			fc.GetCommandsFunc = upgradeCommands(fleet.CommandPhasePending, "")
			expireUpgradeRetryWindow(t, c)
			reconcileKFM(t, r)
			if len(fc.Upgrades) != 2 {
				t.Fatalf("expected the upgrade sent again after the retry window, got %+v", fc.Upgrades)
			}
			if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Reason != infrav1.OSImageUpgradingReason {
				t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageUpgradingReason)
			}
		})
	}
}

func TestOSImage_IgnoresALeadingVInTheVersion(t *testing.T) {
	node := newReportedNode("v4.1.2")
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, claimedFixture(osImage("4.1.2", "oci:registry.example/kairos:v4.1.2")))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 0 || len(fc.Applies) != 1 {
		t.Fatalf("upgrades %+v, applies %+v; want none and one", fc.Upgrades, fc.Applies)
	}
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("OSImageUpToDate = %+v, want True", cond)
	}
}

func TestOSImage_FailsAnUpgradeThatEndsOnAnotherVersion(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))
	reconcileKFM(t, r)

	// AuroraBoot has the upgrade done and the node is on its active slot, but the
	// image reports another version than osImage.version says.
	now := time.Now()
	node.set(func(n *fleet.Node) {
		n.OSRelease[fleet.OSReleaseVersion] = "v2.0.0-rc1"
		n.UpgradeState = fleet.UpgradeStateDone
		n.UpgradeRequestedAt = &now
		n.LastUpgrade = &now
	})
	reconcileKFM(t, r)
	reconcileKFM(t, r)
	cond := osImageCondition(t, getKFM(t, c))
	if cond == nil || cond.Reason != infrav1.OSImageUpgradeFailedReason ||
		!strings.Contains(cond.Message, "reports version v2.0.0-rc1 after the upgrade, expected v2.0.0") {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s naming both versions", cond, infrav1.OSImageUpgradeFailedReason)
	}
	if len(fc.Upgrades) != 1 {
		t.Fatalf("upgrade that ended on another version sent again: %+v", fc.Upgrades)
	}
}

func TestOSImage_WaitsForARunningUpgradeBeforeSendingTheNext(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))
	reconcileKFM(t, r)

	sentAt := time.Now()
	node.set(func(n *fleet.Node) {
		n.UpgradeState = fleet.UpgradeStatePending
		n.UpgradeRequestedAt = &sentAt
	})
	setOSImage(t, c, osImage("v2.0.1", "oci:registry.example/kairos:v2.0.1"))
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 {
		t.Fatalf("second upgrade sent while the first was running: %+v", fc.Upgrades)
	}
	kfm := getKFM(t, c)
	if cond := osImageCondition(t, kfm); cond == nil || cond.Reason != infrav1.OSImageUpgradingReason ||
		!strings.Contains(cond.Message, "Waiting for the upgrade to v2.0.0 to finish") {
		t.Fatalf("OSImageUpToDate = %+v, want a wait for the running upgrade", cond)
	}
	if !meta.IsStatusConditionTrue(kfm.Status.Conditions, clusterv1.ReadyCondition) {
		t.Fatalf("Ready changed while the node installs its image: %+v", kfm.Status.Conditions)
	}

	// The first upgrade fails: the node falls back. That is not the second
	// upgrade's failure, even though AuroraBoot's record is within the skew window.
	node.set(func(n *fleet.Node) {
		n.UpgradeState = fleet.UpgradeStateFailed
		n.BootState = fleet.BootStatePassive
	})
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 2 || fc.Upgrades[1].Source != "oci:registry.example/kairos:v2.0.1" {
		t.Fatalf("expected the second upgrade once the first ended, got %+v", fc.Upgrades)
	}
	reconcileKFM(t, r)
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Reason != infrav1.OSImageUpgradingReason {
		t.Fatalf("OSImageUpToDate = %+v: the first upgrade's failure was counted against the second", cond)
	}

	// AuroraBoot records the second upgrade, and the node comes back on it.
	second := time.Now().Add(time.Second)
	node.set(func(n *fleet.Node) {
		n.UpgradeState = fleet.UpgradeStateDone
		n.UpgradeRequestedAt = &second
		n.BootState = fleet.BootStateActive
		n.OSRelease[fleet.OSReleaseVersion] = "v2.0.1"
	})
	reconcileKFM(t, r)
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("OSImageUpToDate = %+v, want True", cond)
	}
}

func TestOSImage_StopsWhenOSImageIsRemovedMidUpgrade(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))
	reconcileKFM(t, r)

	setOSImage(t, c, nil)
	node.set(func(n *fleet.Node) { n.Phase = fleet.PhaseOffline })
	reconcileKFM(t, r)
	kfm := getKFM(t, c)
	if osImageCondition(t, kfm) != nil {
		t.Fatalf("OSImageUpToDate kept with no image asked for")
	}
	for _, key := range []string{upgradeVersionAnnotation, upgradeRequestedAtAnnotation, upgradeStartedAtAnnotation, upgradeCommandIDAnnotation} {
		if _, ok := kfm.Annotations[key]; ok {
			t.Fatalf("upgrade bookkeeping %s left after osImage was removed: %v", key, kfm.Annotations)
		}
	}
	// With no upgrade to wait for, an Offline node is reported as it is.
	if meta.IsStatusConditionTrue(kfm.Status.Conditions, clusterv1.ReadyCondition) {
		t.Fatalf("Ready still True for an Offline node once no upgrade runs: %+v", kfm.Status.Conditions)
	}
}

func TestOSImage_ReportsAFailedUpgradeRequest(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{
		GetNodeFunc: node.get,
		UpgradeFunc: func(context.Context, string, string) (*fleet.Command, error) {
			return nil, errors.New("connection refused")
		},
	}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))

	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "kfm"},
	}); err == nil {
		t.Fatalf("expected the failed upgrade request to be returned")
	}
	kfm := getKFM(t, c)
	if kfm.Annotations[upgradeVersionAnnotation] != "" {
		t.Fatalf("an upgrade that was never queued is on record: %v", kfm.Annotations)
	}
	if cond := osImageCondition(t, kfm); cond == nil || !strings.Contains(cond.Message, "connection refused") {
		t.Fatalf("OSImageUpToDate = %+v, want the request's error", cond)
	}

	fc.UpgradeFunc = nil
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 2 || getKFM(t, c).Annotations[upgradeVersionAnnotation] != testImageV2 {
		t.Fatalf("expected the upgrade sent on the next reconcile, got %+v", fc.Upgrades)
	}
}

func TestOSImage_FailsAnUpgradeThatPassesItsDeadline(t *testing.T) {
	node := newReportedNode(testImageV1)
	node.set(func(n *fleet.Node) { n.Phase = fleet.PhaseOffline })
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	started := time.Now().Add(-upgradeTimeout - time.Minute).UTC().Format(time.RFC3339)
	r, c := newReconciler(t, fc, withFleetMachine(provisionedFixture(osImage(testImageV2, testSourceV2)), func(kfm *infrav1.KairosFleetMachine) {
		kfm.Annotations[upgradeVersionAnnotation] = testImageV2
		kfm.Annotations[upgradeRequestedAtAnnotation] = started
		kfm.Annotations[upgradeStartedAtAnnotation] = started
		kfm.Annotations[upgradeCommandIDAnnotation] = "fake-upgrade"
	}))

	res := reconcileKFM(t, r)
	kfm := getKFM(t, c)
	cond := osImageCondition(t, kfm)
	if cond == nil || cond.Reason != infrav1.OSImageUpgradeFailedReason || !strings.Contains(cond.Message, "did not finish within") {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s for the deadline", cond, infrav1.OSImageUpgradeFailedReason)
	}
	// Offline tracking is back: the node is down, so the machine is not Ready.
	if ready := meta.FindStatusCondition(kfm.Status.Conditions, clusterv1.ReadyCondition); ready == nil ||
		ready.Status != metav1.ConditionFalse || ready.Reason != "WaitingForNodeRejoin" {
		t.Fatalf("Ready = %+v, want False WaitingForNodeRejoin", ready)
	}
	if res.RequeueAfter <= 0 {
		t.Fatalf("no requeue after the deadline")
	}
	if len(fc.Upgrades) != 0 {
		t.Fatalf("upgrade sent again after its deadline: %+v", fc.Upgrades)
	}

	// Once it is back it is Ready, still UpgradeFailed, and not upgraded again.
	node.set(func(n *fleet.Node) { n.Phase = fleet.PhaseOnline })
	reconcileKFM(t, r)
	kfm = getKFM(t, c)
	if !meta.IsStatusConditionTrue(kfm.Status.Conditions, clusterv1.ReadyCondition) || len(fc.Upgrades) != 0 {
		t.Fatalf("Ready = %+v, upgrades %+v; want True and none", kfm.Status.Conditions, fc.Upgrades)
	}
	if cond := osImageCondition(t, kfm); cond == nil || cond.Reason != infrav1.OSImageUpgradeFailedReason {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageUpgradeFailedReason)
	}

	// A new version starts a new upgrade.
	setOSImage(t, c, osImage("v2.0.1", "oci:registry.example/kairos:v2.0.1"))
	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 || fc.Upgrades[0].Source != "oci:registry.example/kairos:v2.0.1" {
		t.Fatalf("expected an upgrade to the new version, got %+v", fc.Upgrades)
	}
	if cond := osImageCondition(t, getKFM(t, c)); cond == nil || cond.Reason != infrav1.OSImageUpgradingReason {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageUpgradingReason)
	}
}

func TestOSImage_DoesNotUpgradeWhenAuroraBootReportsNoOSState(t *testing.T) {
	node := newReportedNode("")
	node.set(func(n *fleet.Node) {
		n.BootState = ""
		n.OSRelease = nil
	})
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, claimedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 0 {
		t.Fatalf("upgrade sent to a node whose version AuroraBoot does not report: %+v", fc.Upgrades)
	}
	if len(fc.Applies) != 1 {
		t.Fatalf("bootstrap held for a node whose version is not reported: %+v", fc.Applies)
	}
	cond := osImageCondition(t, getKFM(t, c))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != infrav1.OSImageNotReportedReason ||
		!strings.Contains(cond.Message, "v0.29.0") {
		t.Fatalf("OSImageUpToDate = %+v, want reason %s naming the AuroraBoot needed", cond, infrav1.OSImageNotReportedReason)
	}
}

func TestOSImage_HoldsAnUpgradeNoOwnerStarted(t *testing.T) {
	for _, tc := range []struct {
		name         string
		controlPlane bool
		annotate     map[string]string
		wantUpgrade  bool
	}{
		{name: "worker without an in-place update"},
		{name: "control plane without its annotation", controlPlane: true,
			annotate: map[string]string{clusterv1.UpdateInProgressAnnotation: ""}},
		{name: "control plane updating in place", controlPlane: true,
			annotate: map[string]string{controlPlaneInPlaceUpdateAnnotation: "v1.36.1"}, wantUpgrade: true},
		{name: "worker the Machine says is updating", annotate: map[string]string{clusterv1.UpdateInProgressAnnotation: ""}, wantUpgrade: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newReportedNode(testImageV1)
			fc := &fleet.FakeClient{GetNodeFunc: node.get}
			objs := withMachine(unrequestedFixture(osImage(testImageV2, testSourceV2)), func(m *clusterv1.Machine) {
				if tc.controlPlane {
					m.Labels[clusterv1.MachineControlPlaneLabel] = ""
				}
				m.Annotations = tc.annotate
			})
			r, c := newReconciler(t, fc, objs)

			reconcileKFM(t, r)
			kfm := getKFM(t, c)
			cond := osImageCondition(t, kfm)
			if tc.wantUpgrade {
				if len(fc.Upgrades) != 1 {
					t.Fatalf("expected an upgrade, got %+v", fc.Upgrades)
				}
				return
			}
			if len(fc.Upgrades) != 0 {
				t.Fatalf("node upgraded with no owner asking: %+v", fc.Upgrades)
			}
			if cond == nil || cond.Reason != infrav1.OSImageWaitingForOwnerReason {
				t.Fatalf("OSImageUpToDate = %+v, want reason %s", cond, infrav1.OSImageWaitingForOwnerReason)
			}
			if !meta.IsStatusConditionTrue(kfm.Status.Conditions, clusterv1.ReadyCondition) {
				t.Fatalf("a held upgrade changed Ready: %+v", kfm.Status.Conditions)
			}
		})
	}
}

// TestOSImage_UpgradesBeforeJoinThenBootstraps drives a newly claimed node through
// its upgrade, the bootstrap apply, the reboot and the rejoin.
func TestOSImage_UpgradesBeforeJoinThenBootstraps(t *testing.T) {
	node := newReportedNode(testImageV1)
	var mu sync.Mutex
	cmds := []fleet.Command{}
	setPhase := func(id, phase string) {
		mu.Lock()
		defer mu.Unlock()
		for i := range cmds {
			if cmds[i].ID == id {
				cmds[i].Phase = phase
			}
		}
	}
	fc := &fleet.FakeClient{
		GetNodeFunc: node.get,
		GetCommandsFunc: func(context.Context, string) ([]fleet.Command, error) {
			mu.Lock()
			defer mu.Unlock()
			return append([]fleet.Command(nil), cmds...), nil
		},
		UpgradeFunc: func(context.Context, string, string) (*fleet.Command, error) {
			mu.Lock()
			defer mu.Unlock()
			cmds = append(cmds, fleet.Command{ID: "up-1", Command: fleet.CommandUpgrade, Phase: fleet.CommandPhasePending})
			return &cmds[len(cmds)-1], nil
		},
		ApplyCloudConfigFunc: func(context.Context, string, string) (*fleet.Command, error) {
			mu.Lock()
			defer mu.Unlock()
			cmds = append(cmds, fleet.Command{ID: "apply-1", Command: fleet.CommandApplyCloudConfig, Phase: fleet.CommandPhasePending})
			return &cmds[len(cmds)-1], nil
		},
	}
	r, c := newReconciler(t, fc, claimedFixture(osImage(testImageV2, testSourceV2)))

	reconcileKFM(t, r)
	if len(fc.Upgrades) != 1 || len(fc.Applies) != 0 {
		t.Fatalf("upgrades %+v, applies %+v; want one and none", fc.Upgrades, fc.Applies)
	}
	if ready := meta.FindStatusCondition(getKFM(t, c).Status.Conditions, clusterv1.ReadyCondition); ready == nil ||
		ready.Reason != infrav1.OSImageUpgradingReason {
		t.Fatalf("Ready = %+v, want reason %s before the join", ready, infrav1.OSImageUpgradingReason)
	}

	// The node installs the image and reboots.
	setPhase("up-1", fleet.CommandPhaseCompleted)
	upAt := time.Now()
	node.set(func(n *fleet.Node) {
		n.Phase = fleet.PhaseOffline
		n.UpgradeState = fleet.UpgradeStatePending
		n.UpgradeRequestedAt = &upAt
	})
	reconcileKFM(t, r)
	if len(fc.Applies) != 0 || len(fc.Upgrades) != 1 {
		t.Fatalf("upgrades %+v, applies %+v during the upgrade reboot", fc.Upgrades, fc.Applies)
	}

	node.set(func(n *fleet.Node) {
		n.Phase = fleet.PhaseOnline
		n.UpgradeState = fleet.UpgradeStateDone
		n.OSRelease[fleet.OSReleaseVersion] = testImageV2
	})
	reconcileKFM(t, r)
	if len(fc.Applies) != 1 {
		t.Fatalf("expected the bootstrap cloud-config once the node runs its image, got %+v", fc.Applies)
	}

	setPhase("apply-1", fleet.CommandPhaseCompleted)
	reconcileKFM(t, r)
	if len(fc.Reboots) != 1 {
		t.Fatalf("expected a reboot to apply the cloud-config, got %+v", fc.Reboots)
	}

	// The node comes back: its heartbeat is newer than the reboot request.
	reconcileKFM(t, r)
	kfm := getKFM(t, c)
	if !ptr.Deref(kfm.Status.Initialization.Provisioned, false) ||
		!meta.IsStatusConditionTrue(kfm.Status.Conditions, clusterv1.ReadyCondition) {
		t.Fatalf("machine not provisioned and Ready after the rejoin: %+v", kfm.Status)
	}
	if cond := osImageCondition(t, kfm); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("OSImageUpToDate = %+v, want True", cond)
	}
	if len(fc.Upgrades) != 1 {
		t.Fatalf("node upgraded again after the join: %+v", fc.Upgrades)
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
	objs := withFleetMachine(unrequestedFixture(osImage(testImageV2, testSourceV2)), func(kfm *infrav1.KairosFleetMachine) {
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

func TestOSImage_KeepsASkipRemediationSetAgainAfterTheController(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))
	reconcileKFM(t, r)

	// An operator sets skip-remediation themselves while the upgrade runs.
	m := getMachine(t, c, "m")
	if m.Annotations[skipRemediationOwnerAnnotation] == "" {
		t.Fatalf("the controller did not mark the skip-remediation it set: %v", m.Annotations)
	}
	m.Annotations[clusterv1.MachineSkipRemediationAnnotation] = ""
	if err := c.Update(context.Background(), m); err != nil {
		t.Fatal(err)
	}

	node.set(func(n *fleet.Node) { n.OSRelease[fleet.OSReleaseVersion] = testImageV2 })
	reconcileKFM(t, r)
	m = getMachine(t, c, "m")
	if _, ok := m.Annotations[clusterv1.MachineSkipRemediationAnnotation]; !ok {
		t.Fatal("removed a skip-remediation the operator set after the controller did")
	}
	if _, ok := m.Annotations[skipRemediationOwnerAnnotation]; ok {
		t.Fatal("the controller's marker left after the upgrade ended")
	}
}

func TestOSImage_ReleasesRemediationAtTheDeadline(t *testing.T) {
	node := newReportedNode(testImageV1)
	fc := &fleet.FakeClient{GetNodeFunc: node.get}
	r, c := newReconciler(t, fc, provisionedFixture(osImage(testImageV2, testSourceV2)))
	reconcileKFM(t, r)
	if _, ok := getMachine(t, c, "m").Annotations[clusterv1.MachineSkipRemediationAnnotation]; !ok {
		t.Fatal("expected skip-remediation while the node upgrades")
	}

	kfm := getKFM(t, c)
	past := time.Now().Add(-upgradeTimeout - time.Minute).UTC().Format(time.RFC3339)
	kfm.Annotations[upgradeStartedAtAnnotation] = past
	if err := c.Update(context.Background(), kfm); err != nil {
		t.Fatal(err)
	}
	node.set(func(n *fleet.Node) { n.Phase = fleet.PhaseOffline })
	reconcileKFM(t, r)
	if _, ok := getMachine(t, c, "m").Annotations[clusterv1.MachineSkipRemediationAnnotation]; ok {
		t.Fatal("skip-remediation left on the Machine after the upgrade passed its deadline")
	}
}
