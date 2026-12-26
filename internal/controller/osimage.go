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
	"strings"
	"time"

	"github.com/blang/semver/v4"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	"sigs.k8s.io/cluster-api/util/annotations"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

	// skipRemediationOwnerAnnotation marks a Machine whose
	// cluster.x-k8s.io/skip-remediation this controller set for an in-place upgrade,
	// so it removes only an annotation it added and leaves one a control plane set.
	skipRemediationOwnerAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/skip-remediation"

	// upgradeStateSkew allows for the clocks of the controller and AuroraBoot
	// differing when matching AuroraBoot's upgradeRequestedAt to this controller's.
	upgradeStateSkew = 2 * time.Minute
)

// reconcileOSImage brings the claimed node onto spec.osImage. It records what the
// node reports in status and sets OSImageUpToDate. It returns done once the node
// runs spec.osImage from its active slot, or when no image is asked for; otherwise
// the caller returns result, which requeues while an upgrade is in progress and not
// at all once it has failed.
func (r *KairosFleetMachineReconciler) reconcileOSImage(ctx context.Context, fc fleet.Client, fleetMachine *infrav1.KairosFleetMachine, machine *clusterv1.Machine, node *fleet.Node) (done bool, result ctrl.Result, err error) {
	log := logf.FromContext(ctx)

	fleetMachine.Status.OSVersion = node.OSRelease[fleet.OSReleaseVersion]
	fleetMachine.Status.BootState = node.BootState

	want := fleetMachine.Spec.OSImage
	if want == nil {
		meta.RemoveStatusCondition(&fleetMachine.Status.Conditions, infrav1.OSImageUpToDateCondition)
		clearUpgradeAnnotations(fleetMachine)
		return true, ctrl.Result{}, r.releaseSkipRemediation(ctx, machine)
	}

	if fleetMachine.Status.OSVersion == want.Version && node.BootState == fleet.BootStateActive {
		r.setOSImageCondition(fleetMachine, metav1.ConditionTrue, infrav1.OSImageUpToDateReason,
			fmt.Sprintf("The node runs %s", want.Version))
		clearUpgradeAnnotations(fleetMachine)
		return true, ctrl.Result{}, r.releaseSkipRemediation(ctx, machine)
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
		// Cluster API writes this machine before its Machine when it updates a
		// MachineSet's machine in place, and marks UpdateMachine pending last.
		// Until then the Machine still has its old version.
		if _, ok := fleetMachine.Annotations[clusterv1.UpdateInProgressAnnotation]; ok && !updateMachinePending(machine) {
			r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
				fmt.Sprintf("Waiting for Cluster API to start the in-place update to %s", want.Version))
			return false, ctrl.Result{RequeueAfter: waitForUpgradeRequeue}, nil
		}
		behind, err := r.controlPlaneBehind(ctx, machine)
		if err != nil {
			return false, ctrl.Result{}, err
		}
		if behind != "" {
			r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageWaitingForControlPlaneReason,
				fmt.Sprintf("Waiting for the control plane to run %s before upgrading the node to %s; %s",
					machine.Spec.Version, want.Version, behind))
			return false, ctrl.Result{RequeueAfter: waitForUpgradeRequeue}, nil
		}
		// A provisioned node reboots into the new image. The health check would
		// replace its Machine if the reboot outlasts its timeout.
		if ptr.Deref(fleetMachine.Status.Initialization.Provisioned, false) {
			if err := r.holdRemediation(ctx, machine); err != nil {
				return false, ctrl.Result{}, err
			}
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
		// The node runs its previous image, so the health check judges it again.
		return false, ctrl.Result{}, r.releaseSkipRemediation(ctx, machine)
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

// controlPlaneBehind returns why a worker Machine must wait before its node is
// upgraded, or "" when it needn't: when the Machine is a control-plane machine or
// has no version, or every control-plane Machine of its cluster has a version at
// least its own. A control plane that updates in place sets a Machine's version
// once the machine runs it, so this also waits for one still being updated.
func (r *KairosFleetMachineReconciler) controlPlaneBehind(ctx context.Context, machine *clusterv1.Machine) (string, error) {
	if machine == nil || machine.Spec.Version == "" {
		return "", nil
	}
	if _, ok := machine.Labels[clusterv1.MachineControlPlaneLabel]; ok {
		return "", nil
	}
	want, err := semver.ParseTolerant(machine.Spec.Version)
	if err != nil {
		return "", nil
	}
	cps := &clusterv1.MachineList{}
	if err := r.List(ctx, cps, client.InNamespace(machine.Namespace), client.MatchingLabels{
		clusterv1.ClusterNameLabel: machine.Spec.ClusterName,
	}, client.HasLabels{clusterv1.MachineControlPlaneLabel}); err != nil {
		return "", fmt.Errorf("listing the control-plane machines of cluster %s: %w", machine.Spec.ClusterName, err)
	}
	for i := range cps.Items {
		cp := &cps.Items[i]
		v, err := semver.ParseTolerant(cp.Spec.Version)
		if err != nil {
			continue
		}
		if coreVersion(v).LT(coreVersion(want)) {
			return fmt.Sprintf("control-plane machine %s has %s", cp.Name, cp.Spec.Version), nil
		}
	}
	return "", nil
}

func updateMachinePending(machine *clusterv1.Machine) bool {
	if machine == nil {
		return false
	}
	for _, h := range strings.Split(machine.Annotations[runtimev1.PendingHooksAnnotation], ",") {
		if strings.TrimSpace(h) == "UpdateMachine" {
			return true
		}
	}
	return false
}

// coreVersion drops pre-release and build parts: k0s versions carry "+k0s.0".
func coreVersion(v semver.Version) semver.Version {
	return semver.Version{Major: v.Major, Minor: v.Minor, Patch: v.Patch}
}

// holdRemediation sets cluster.x-k8s.io/skip-remediation on the Machine for the
// node's upgrade, unless it is already there.
func (r *KairosFleetMachineReconciler) holdRemediation(ctx context.Context, machine *clusterv1.Machine) error {
	if machine == nil {
		return nil
	}
	if _, ok := machine.Annotations[clusterv1.MachineSkipRemediationAnnotation]; ok {
		return nil
	}
	orig := machine.DeepCopy()
	annotations.AddAnnotations(machine, map[string]string{
		clusterv1.MachineSkipRemediationAnnotation: "",
		skipRemediationOwnerAnnotation:             "true",
	})
	if err := r.Patch(ctx, machine, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("setting %s on Machine %s: %w", clusterv1.MachineSkipRemediationAnnotation, machine.Name, err)
	}
	return nil
}

// releaseSkipRemediation removes the skip-remediation annotation holdRemediation set.
func (r *KairosFleetMachineReconciler) releaseSkipRemediation(ctx context.Context, machine *clusterv1.Machine) error {
	if machine == nil || machine.Annotations[skipRemediationOwnerAnnotation] == "" {
		return nil
	}
	orig := machine.DeepCopy()
	delete(machine.Annotations, clusterv1.MachineSkipRemediationAnnotation)
	delete(machine.Annotations, skipRemediationOwnerAnnotation)
	if err := r.Patch(ctx, machine, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("removing %s from Machine %s: %w", clusterv1.MachineSkipRemediationAnnotation, machine.Name, err)
	}
	return nil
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
