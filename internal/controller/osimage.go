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
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/cluster-api/util/annotations"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	infrav1 "github.com/kairos-io/cluster-api-provider-kairos-fleet/api/v1alpha1"
	"github.com/kairos-io/cluster-api-provider-kairos-fleet/internal/fleet"
)

const (
	// upgradeVersionAnnotation records the spec.osImage.version the controller last
	// sent an upgrade for. An upgrade is sent once per version: a failed one is not
	// resent until spec.osImage.version changes, because the node would fall back
	// the same way and reboot every time.
	upgradeVersionAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-version"

	// upgradeCommandIDAnnotation records the ID of the upgrade command, so its
	// outcome is read from that command and not an earlier upgrade of the node.
	upgradeCommandIDAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-command-id"

	// upgradeRequestedAtAnnotation records (RFC3339) when the upgrade was sent.
	// AuroraBoot keeps the state of a node's last upgrade only, so a failed state
	// counts only for an upgrade requested at or after this time.
	upgradeRequestedAtAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-requested-at"

	// waitForUpgradeRequeue is how often an upgrade in progress is looked at. The
	// node installs the image and reboots, which takes minutes.
	waitForUpgradeRequeue = 20 * time.Second

	// upgradeStateSkew allows for the clocks of the controller and AuroraBoot
	// differing when matching AuroraBoot's upgradeRequestedAt to this controller's.
	upgradeStateSkew = 2 * time.Minute
)

// reconcileOSImage brings the claimed node onto spec.osImage. It records what the
// node reports in status and sets OSImageUpToDate. It returns done once the node
// runs spec.osImage from its active slot, or when no image is asked for; otherwise
// the caller returns result, which requeues while an upgrade is in progress and not
// at all once it has failed.
func (r *KairosFleetMachineReconciler) reconcileOSImage(ctx context.Context, fc fleet.Client, fleetMachine *infrav1.KairosFleetMachine, node *fleet.Node) (done bool, result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	fleetMachine.Status.OSVersion = node.OSRelease[fleet.OSReleaseVersion]
	fleetMachine.Status.BootState = node.BootState

	want := fleetMachine.Spec.OSImage
	if want == nil {
		meta.RemoveStatusCondition(&fleetMachine.Status.Conditions, infrav1.OSImageUpToDateCondition)
		clearUpgradeAnnotations(fleetMachine)
		return true, ctrl.Result{}, nil
	}

	if fleetMachine.Status.OSVersion == want.Version && node.BootState == fleet.BootStateActive {
		r.setOSImageCondition(fleetMachine, metav1.ConditionTrue, infrav1.OSImageUpToDateReason,
			fmt.Sprintf("The node runs %s", want.Version))
		clearUpgradeAnnotations(fleetMachine)
		return true, ctrl.Result{}, nil
	}

	nodeID := node.ID
	if fleetMachine.Annotations[upgradeVersionAnnotation] != want.Version {
		// A node that is down can't take the command now. Waiting keeps the
		// upgrade from being delivered at a random later boot.
		if node.Phase != fleet.PhaseOnline {
			r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
				fmt.Sprintf("Waiting for the node to be Online to upgrade it to %s", want.Version))
			return false, ctrl.Result{RequeueAfter: waitForUpgradeRequeue}, nil
		}
		cmd, err := fc.Upgrade(ctx, nodeID, want.Source)
		if err != nil {
			return false, ctrl.Result{}, fmt.Errorf("upgrading node %s to %s: %w", nodeID, want.Version, err)
		}
		sent := map[string]string{
			upgradeVersionAnnotation:     want.Version,
			upgradeRequestedAtAnnotation: time.Now().UTC().Format(time.RFC3339),
		}
		delete(fleetMachine.Annotations, upgradeCommandIDAnnotation)
		if cmd != nil && cmd.ID != "" {
			sent[upgradeCommandIDAnnotation] = cmd.ID
		}
		annotations.AddAnnotations(fleetMachine, sent)
		log.Info("Requested node upgrade", "nodeID", nodeID, "version", want.Version, "running", fleetMachine.Status.OSVersion)
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
			fmt.Sprintf("Upgrading the node from %s to %s", orUnknown(fleetMachine.Status.OSVersion), want.Version))
		return false, ctrl.Result{RequeueAfter: waitForUpgradeRequeue}, nil
	}

	if failed, why := r.upgradeFailed(ctx, fc, fleetMachine, node); failed {
		log.Info("Node upgrade failed", "nodeID", nodeID, "version", want.Version, "reason", why)
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradeFailedReason,
			fmt.Sprintf("The upgrade to %s failed: %s. The node runs %s from its %s slot", want.Version, why,
				orUnknown(fleetMachine.Status.OSVersion), orUnknownSlot(node.BootState)))
		return false, ctrl.Result{}, nil
	}

	r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
		fmt.Sprintf("Upgrading the node to %s; it reports %s from its %s slot", want.Version,
			orUnknown(fleetMachine.Status.OSVersion), orUnknownSlot(node.BootState)))
	return false, ctrl.Result{RequeueAfter: waitForUpgradeRequeue}, nil
}

// upgradeFailed reports whether the upgrade the controller sent has failed: the
// command failed on the node, or AuroraBoot recorded a failed upgrade for this
// request, which it does when the node comes back from any slot but active.
func (r *KairosFleetMachineReconciler) upgradeFailed(ctx context.Context, fc fleet.Client, fleetMachine *infrav1.KairosFleetMachine, node *fleet.Node) (bool, string) {
	if cmdID := fleetMachine.Annotations[upgradeCommandIDAnnotation]; cmdID != "" {
		if _, failed, msg := r.commandState(ctx, fc, node.ID, cmdID, fleet.CommandUpgrade); failed {
			return true, "the node refused or could not install it: " + orUnknown(msg)
		}
	}
	if node.UpgradeState != fleet.UpgradeStateFailed || node.UpgradeRequestedAt == nil {
		return false, ""
	}
	sentAt, err := time.Parse(time.RFC3339, fleetMachine.Annotations[upgradeRequestedAtAnnotation])
	if err != nil || node.UpgradeRequestedAt.Before(sentAt.Add(-upgradeStateSkew)) {
		return false, ""
	}
	if node.BootState != "" && node.BootState != fleet.BootStateActive {
		return true, fmt.Sprintf("the node came back from its %s slot", node.BootState)
	}
	return true, "AuroraBoot reports the upgrade failed"
}

func (r *KairosFleetMachineReconciler) setOSImageCondition(fleetMachine *infrav1.KairosFleetMachine, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&fleetMachine.Status.Conditions, metav1.Condition{
		Type:               infrav1.OSImageUpToDateCondition,
		Status:             status,
		ObservedGeneration: fleetMachine.Generation,
		Reason:             reason,
		Message:            message,
	})
}

func clearUpgradeAnnotations(fleetMachine *infrav1.KairosFleetMachine) {
	delete(fleetMachine.Annotations, upgradeVersionAnnotation)
	delete(fleetMachine.Annotations, upgradeCommandIDAnnotation)
	delete(fleetMachine.Annotations, upgradeRequestedAtAnnotation)
}

func orUnknown(version string) string {
	if version == "" {
		return "an unknown version"
	}
	return version
}

func orUnknownSlot(bootState string) string {
	if bootState == "" {
		return "unknown"
	}
	return bootState
}
