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
	// skipRemediationOwnerAnnotation marks a Machine whose
	// cluster.x-k8s.io/skip-remediation this controller set for an in-place upgrade,
	// so it removes only an annotation it added and leaves one a control plane set.
	skipRemediationOwnerAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/skip-remediation"

	// skipRemediationValue is the value this controller gives the
	// skip-remediation annotation it sets. Cluster API only looks at the key, so
	// the value says who set it: a skip-remediation someone set again after the
	// controller did no longer has this value, and is left in place.
	skipRemediationValue = "kairos-fleet-os-upgrade"

	// markerValue is the value of the marker annotations whose presence is what
	// counts: upgradeFailedAnnotation and skipRemediationOwnerAnnotation.
	markerValue = "true"
)

const (
	// upgradeVersionAnnotation records the spec.osImage.version the controller last
	// sent an upgrade for. A node that comes back from its passive slot, reports
	// another version once the upgrade is done, or passes upgradeTimeout is not
	// sent that version again: it would fail the same way and reboot every time. A
	// command the node refused, or one that failed or expired before it ran, is
	// sent again after retryUpgradeRequeue.
	upgradeVersionAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-version"

	// upgradeCommandIDAnnotation records the ID of the upgrade command, so its
	// outcome is read from that command and not an earlier upgrade of the node.
	upgradeCommandIDAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-command-id"

	// upgradeRequestedAtAnnotation records (RFC3339) when the upgrade was last sent.
	// AuroraBoot keeps the state of a node's last upgrade only, so its state counts
	// only for an upgrade requested at or after this time. It is removed when a
	// refused command is to be sent again.
	upgradeRequestedAtAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-requested-at"

	// upgradeStartedAtAnnotation records (RFC3339) when the controller first sent
	// the upgrade to upgradeVersionAnnotation. upgradeTimeout counts from it, and a
	// retried command does not restart it.
	upgradeStartedAtAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-started-at"

	// upgradePreviousRequestedAtAnnotation records (RFC3339) the upgradeRequestedAt
	// AuroraBoot reported for the node just before the controller sent its upgrade.
	// AuroraBoot's state counts for this upgrade only once that time has moved on,
	// so the outcome of the node's previous upgrade is never taken for this one.
	upgradePreviousRequestedAtAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-previous-requested-at"

	// upgradeFailedAnnotation records that the upgrade to upgradeVersionAnnotation
	// failed for good. It is removed when spec.osImage.version changes.
	upgradeFailedAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-failed"

	// upgradeRetryNotBeforeAnnotation records (RFC3339) the earliest time a refused
	// upgrade is sent again. It is apart from retryNotBeforeAnnotation, which paces
	// the bootstrap commands.
	upgradeRetryNotBeforeAnnotation = "kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-retry-not-before"

	// controlPlaneInPlaceUpdateAnnotation is the annotation KairosControlPlane puts
	// on a control-plane Machine it updates in place (cluster-api-provider-kairos,
	// ADR 0018). A provisioned control-plane node is upgraded only while its
	// Machine carries it, because the control plane checks etcd quorum first.
	controlPlaneInPlaceUpdateAnnotation = "controlplane.cluster.x-k8s.io/in-place-update"

	// waitForUpgradeRequeue is how often an upgrade in progress is looked at. The
	// node installs the image and reboots, which takes minutes.
	waitForUpgradeRequeue = 20 * time.Second

	// retryUpgradeRequeue paces sending an upgrade again after the node refused it
	// or the command failed or expired, for the reasons retryCloudConfigRequeue
	// gives.
	retryUpgradeRequeue = 60 * time.Second

	// upgradeFailedRequeue is how often a machine whose upgrade failed, or which
	// cannot be upgraded yet, is looked at. AuroraBoot is not watched, so a node an
	// operator fixes by hand is noticed only on a timer.
	upgradeFailedRequeue = 5 * time.Minute

	// upgradeTimeout is how long an upgrade may take, from the first time it was
	// sent, before the machine reports UpgradeFailed. An image install and a
	// reboot take minutes. It is shorter than KairosControlPlane's own in-place
	// deadline, so the reason the infrastructure gives is the one shown first.
	upgradeTimeout = 25 * time.Minute

	// upgradeStateSkew allows for the clocks of the controller and AuroraBoot
	// differing when matching AuroraBoot's upgradeRequestedAt to this controller's.
	upgradeStateSkew = 2 * time.Minute

	// minimumAuroraBoot names the first AuroraBoot releases that report a node's
	// boot slot, os-release and upgrade state.
	minimumAuroraBoot = "AuroraBoot v0.29.0, or the AuroraBoot released with Kairos v4.6.0 or later"
)

// osImageResult is what reconcileOSImage found, for its callers to act on.
type osImageResult struct {
	// ready is true when the node runs spec.osImage, when no image is asked for,
	// or when the node cannot be upgraded because AuroraBoot does not report its
	// OS. A node that is not ready does not get its bootstrap cloud-config.
	ready bool
	// inFlight is true while an upgrade is running on the node, which installs the
	// image and reboots. A provisioned machine keeps its Ready condition meanwhile.
	inFlight bool
	// result is the requeue the state needs.
	result ctrl.Result
}

// upgradeProgress is the outcome of the upgrade the controller last sent.
type upgradeProgress int

const (
	upgradeRunning upgradeProgress = iota
	// upgradeRefused: the node refused the command, or it failed or expired before
	// the node ran it. Sending it again can succeed.
	upgradeRefused
	// upgradeFinished: AuroraBoot reports the upgrade done and the node runs the
	// version it was sent.
	upgradeFinished
	// upgradeFailedForGood: the node fell back to its passive slot, reports
	// another version than the one sent, or the deadline passed.
	upgradeFailedForGood
)

// reconcileOSImage brings the claimed node onto spec.osImage. It records what the
// node reports in status and sets OSImageUpToDate. Once no upgrade is running, it
// removes the skip-remediation it set on the Machine for one, so the health check
// judges the node again: after the upgrade succeeded, failed or passed its
// deadline, or while a refused one waits to be sent again.
func (r *KairosFleetMachineReconciler) reconcileOSImage(ctx context.Context, fc fleet.Client, fleetMachine *infrav1.KairosFleetMachine, machine *clusterv1.Machine, node *fleet.Node) (osImageResult, error) {
	res, err := r.reconcileOSImageState(ctx, fc, fleetMachine, machine, node)
	if err != nil || res.inFlight {
		return res, err
	}
	return res, r.releaseSkipRemediation(ctx, machine)
}

func (r *KairosFleetMachineReconciler) reconcileOSImageState(ctx context.Context, fc fleet.Client, fleetMachine *infrav1.KairosFleetMachine, machine *clusterv1.Machine, node *fleet.Node) (osImageResult, error) {
	log := logf.FromContext(ctx)

	fleetMachine.Status.OSVersion = node.OSRelease[fleet.OSReleaseVersion]
	fleetMachine.Status.BootState = node.BootState

	want := fleetMachine.Spec.OSImage
	if want == nil {
		meta.RemoveStatusCondition(&fleetMachine.Status.Conditions, infrav1.OSImageUpToDateCondition)
		clearUpgradeAnnotations(fleetMachine)
		return osImageResult{ready: true}, nil
	}

	// An AuroraBoot that does not report the node's boot slot and version leaves
	// nothing to compare with. Upgrading anyway would reinstall every node that
	// names an image, and no upgrade could ever be seen to finish.
	if node.BootState == "" || fleetMachine.Status.OSVersion == "" {
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageNotReportedReason,
			fmt.Sprintf("AuroraBoot does not report the node's boot slot and Kairos version, so the node is not upgraded to %s. "+
				"That needs %s, and a node agent that reports its boot state", want.Version, minimumAuroraBoot))
		return osImageResult{ready: true, result: ctrl.Result{RequeueAfter: upgradeFailedRequeue}}, nil
	}

	if sameVersion(fleetMachine.Status.OSVersion, want.Version) && node.BootState == fleet.BootStateActive {
		r.setOSImageCondition(fleetMachine, metav1.ConditionTrue, infrav1.OSImageUpToDateReason,
			fmt.Sprintf("The node runs %s", want.Version))
		clearUpgradeAnnotations(fleetMachine)
		return osImageResult{ready: true}, nil
	}

	now := time.Now()
	sent := fleetMachine.Annotations[upgradeVersionAnnotation]
	if sent != "" && sameVersion(sent, want.Version) {
		if fleetMachine.Annotations[upgradeFailedAnnotation] != "" {
			// Keep the message that said why; it is not recomputed.
			if cond := meta.FindStatusCondition(fleetMachine.Status.Conditions, infrav1.OSImageUpToDateCondition); cond == nil ||
				cond.Reason != infrav1.OSImageUpgradeFailedReason {
				r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradeFailedReason,
					fmt.Sprintf("The upgrade to %s failed. The node runs %s from its %s slot", want.Version,
						orUnknown(fleetMachine.Status.OSVersion), orUnknownSlot(node.BootState)))
			}
			return osImageResult{result: ctrl.Result{RequeueAfter: upgradeFailedRequeue}}, nil
		}
		if fleetMachine.Annotations[upgradeRequestedAtAnnotation] != "" {
			progress, why := r.upgradeProgress(ctx, fc, fleetMachine, node, now)
			switch progress {
			case upgradeFailedForGood:
				log.Info("Node upgrade failed", "nodeID", node.ID, "version", want.Version, "reason", why)
				annotations.AddAnnotations(fleetMachine, map[string]string{upgradeFailedAnnotation: markerValue})
				r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradeFailedReason,
					fmt.Sprintf("The upgrade to %s failed: %s. The node runs %s from its %s slot. "+
						"It is not sent again until spec.osImage.version changes", want.Version, why,
						orUnknown(fleetMachine.Status.OSVersion), orUnknownSlot(node.BootState)))
				return osImageResult{result: ctrl.Result{RequeueAfter: upgradeFailedRequeue}}, nil
			case upgradeRefused:
				// Not terminal, as for apply-cloud-config: the usual cause is a
				// phonehome policy the operator fixes on the node. Drop the command
				// markers and send a fresh one after the retry window. The deadline
				// keeps counting from the first send.
				log.Info("Node did not take the upgrade; sending it again after a pause", "nodeID", node.ID, "version", want.Version, "reason", why)
				delete(fleetMachine.Annotations, upgradeCommandIDAnnotation)
				delete(fleetMachine.Annotations, upgradeRequestedAtAnnotation)
				openRetryWindowFor(fleetMachine, upgradeRetryNotBeforeAnnotation, now, retryUpgradeRequeue)
				r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
					fmt.Sprintf("The upgrade to %s did not run: %s. Sending it again in %s", want.Version, why, retryUpgradeRequeue))
				return osImageResult{result: ctrl.Result{RequeueAfter: retryUpgradeRequeue}}, nil
			default:
				r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
					fmt.Sprintf("Upgrading the node to %s; it reports %s from its %s slot", want.Version,
						orUnknown(fleetMachine.Status.OSVersion), orUnknownSlot(node.BootState)))
				return osImageResult{inFlight: true, result: ctrl.Result{RequeueAfter: waitForUpgradeRequeue}}, nil
			}
		}
		// A refused command waits for its retry window below. Its deadline still
		// counts, so a node that keeps refusing ends in UpgradeFailed.
		if startedAt, err := time.Parse(time.RFC3339, fleetMachine.Annotations[upgradeStartedAtAnnotation]); err == nil &&
			now.After(startedAt.Add(upgradeTimeout)) {
			annotations.AddAnnotations(fleetMachine, map[string]string{upgradeFailedAnnotation: markerValue})
			r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradeFailedReason,
				fmt.Sprintf("The upgrade to %s did not run within %s: the node kept refusing it or AuroraBoot could not deliver it. "+
					"It is not sent again until spec.osImage.version changes", want.Version, upgradeTimeout))
			return osImageResult{result: ctrl.Result{RequeueAfter: upgradeFailedRequeue}}, nil
		}
	} else if sent != "" && fleetMachine.Annotations[upgradeFailedAnnotation] == "" &&
		fleetMachine.Annotations[upgradeRequestedAtAnnotation] != "" {
		// spec.osImage.version changed while an upgrade to another version was sent.
		// Sending the next one while the node installs the last would have both
		// race, and AuroraBoot would keep the first one's state for both.
		if progress, _ := r.upgradeProgress(ctx, fc, fleetMachine, node, now); progress == upgradeRunning {
			r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
				fmt.Sprintf("Waiting for the upgrade to %s to finish before upgrading the node to %s", sent, want.Version))
			return osImageResult{inFlight: true, result: ctrl.Result{RequeueAfter: waitForUpgradeRequeue}}, nil
		}
	}

	return r.sendUpgrade(ctx, fc, fleetMachine, machine, node, now)
}

// sendUpgrade sends the upgrade to spec.osImage once the node can take it.
func (r *KairosFleetMachineReconciler) sendUpgrade(ctx context.Context, fc fleet.Client, fleetMachine *infrav1.KairosFleetMachine, machine *clusterv1.Machine, node *fleet.Node, now time.Time) (osImageResult, error) {
	log := logf.FromContext(ctx)
	want := fleetMachine.Spec.OSImage

	// A node that is down can't take the command now. Waiting keeps the upgrade
	// from being delivered at a random later boot.
	if node.Phase != fleet.PhaseOnline {
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
			fmt.Sprintf("Waiting for the node to be Online to upgrade it to %s", want.Version))
		return osImageResult{result: ctrl.Result{RequeueAfter: waitForUpgradeRequeue}}, nil
	}

	// Once the node has its bootstrap cloud-config it is, or is becoming, a member
	// of the cluster. Only its owner may reboot it then: a control plane checks
	// etcd quorum first, and Cluster API orders a MachineDeployment's machines.
	if fleetMachine.Annotations[cloudConfigAppliedAnnotation] == cloudConfigAppliedValue {
		if hold := upgradeNotStarted(fleetMachine, machine); hold != "" {
			r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageWaitingForOwnerReason,
				fmt.Sprintf("spec.osImage names %s and the node runs %s, but %s", want.Version,
					orUnknown(fleetMachine.Status.OSVersion), hold))
			return osImageResult{result: ctrl.Result{RequeueAfter: upgradeFailedRequeue}}, nil
		}
	}

	// Cluster API writes this machine before its Machine when it updates a
	// MachineSet's machine in place, and marks UpdateMachine pending last. Until
	// then the Machine still has its old version.
	if _, ok := fleetMachine.Annotations[clusterv1.UpdateInProgressAnnotation]; ok && !updateMachinePending(machine) {
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
			fmt.Sprintf("Waiting for Cluster API to start the in-place update to %s", want.Version))
		return osImageResult{result: ctrl.Result{RequeueAfter: waitForUpgradeRequeue}}, nil
	}
	behind, err := r.controlPlaneBehind(ctx, machine)
	if err != nil {
		return osImageResult{}, err
	}
	if behind != "" {
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageWaitingForControlPlaneReason,
			fmt.Sprintf("Waiting for the control plane to run %s before upgrading the node to %s; %s",
				machine.Spec.Version, want.Version, behind))
		return osImageResult{result: ctrl.Result{RequeueAfter: waitForUpgradeRequeue}}, nil
	}

	// AuroraBoot keeps one upgrade state per node, and an upgrade sent while one is
	// pending does not start a new state. With no upgrade on record, wait for one
	// AuroraBoot reports pending: someone else's, or one this controller sent and
	// could not record because it stopped before saving. With one on record, the
	// code above has already found it finished, failed or refused; AuroraBoot does
	// not settle the state of an expired command, so its pending is stale then.
	sent := fleetMachine.Annotations[upgradeVersionAnnotation]
	if sent == "" && node.UpgradeState == fleet.UpgradeStatePending && node.UpgradeRequestedAt != nil &&
		now.Before(node.UpgradeRequestedAt.Add(upgradeTimeout)) {
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
			fmt.Sprintf("Waiting for the upgrade AuroraBoot reports in progress on the node to finish before upgrading it to %s", want.Version))
		return osImageResult{inFlight: true, result: ctrl.Result{RequeueAfter: waitForUpgradeRequeue}}, nil
	}

	// A refused upgrade is sent again only after its retry window. A new version
	// does not wait for the window of the previous one.
	resend := sent != "" && sameVersion(sent, want.Version)
	if wait := retryWaitFor(fleetMachine, upgradeRetryNotBeforeAnnotation, now); resend && wait > 0 {
		return osImageResult{result: ctrl.Result{RequeueAfter: wait}}, nil
	}

	// A provisioned node reboots into the new image. The health check would
	// replace its Machine if the reboot outlasted its timeout.
	if ptr.Deref(fleetMachine.Status.Initialization.Provisioned, false) {
		if err := r.holdRemediation(ctx, machine); err != nil {
			return osImageResult{}, err
		}
	}
	cmd, err := fc.Upgrade(ctx, node.ID, want.Source)
	if err != nil {
		r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
			fmt.Sprintf("Could not ask AuroraBoot to upgrade the node to %s: %v", want.Version, err))
		return osImageResult{}, fmt.Errorf("upgrading node %s to %s: %w", node.ID, want.Version, err)
	}

	startedAt := fleetMachine.Annotations[upgradeStartedAtAnnotation]
	if !resend || startedAt == "" {
		startedAt = now.UTC().Format(time.RFC3339)
	}
	clearUpgradeAnnotations(fleetMachine)
	record := map[string]string{
		upgradeVersionAnnotation:     want.Version,
		upgradeRequestedAtAnnotation: now.UTC().Format(time.RFC3339),
		upgradeStartedAtAnnotation:   startedAt,
	}
	if cmd != nil && cmd.ID != "" {
		record[upgradeCommandIDAnnotation] = cmd.ID
	}
	if node.UpgradeRequestedAt != nil {
		record[upgradePreviousRequestedAtAnnotation] = node.UpgradeRequestedAt.UTC().Format(time.RFC3339Nano)
	}
	annotations.AddAnnotations(fleetMachine, record)
	log.Info("Requested node upgrade", "nodeID", node.ID, "version", want.Version, "running", fleetMachine.Status.OSVersion)
	r.setOSImageCondition(fleetMachine, metav1.ConditionFalse, infrav1.OSImageUpgradingReason,
		fmt.Sprintf("Upgrading the node from %s to %s", orUnknown(fleetMachine.Status.OSVersion), want.Version))
	return osImageResult{inFlight: true, result: ctrl.Result{RequeueAfter: waitForUpgradeRequeue}}, nil
}

// upgradeNotStarted returns why a node that has joined its cluster must not be
// upgraded now, or "" when its owner started the update: KairosControlPlane's
// in-place annotation on a control-plane Machine, or Cluster API's in-place
// update marker on any other.
func upgradeNotStarted(fleetMachine *infrav1.KairosFleetMachine, machine *clusterv1.Machine) string {
	if machine == nil {
		return "the machine has no Machine to say an update started"
	}
	if _, controlPlane := machine.Labels[clusterv1.MachineControlPlaneLabel]; controlPlane {
		if _, ok := machine.Annotations[controlPlaneInPlaceUpdateAnnotation]; ok {
			return ""
		}
		return "a control-plane node is upgraded in place only when its control plane starts the update, " +
			"after checking etcd quorum. Change the image through the control plane"
	}
	if _, ok := fleetMachine.Annotations[clusterv1.UpdateInProgressAnnotation]; ok {
		return ""
	}
	if _, ok := machine.Annotations[clusterv1.UpdateInProgressAnnotation]; ok {
		return ""
	}
	return "a node that has joined its cluster is upgraded in place only during a Cluster API in-place update. " +
		"Change the image through the MachineDeployment"
}

// upgradeProgress reads the outcome of the upgrade the controller last sent.
func (r *KairosFleetMachineReconciler) upgradeProgress(ctx context.Context, fc fleet.Client, fleetMachine *infrav1.KairosFleetMachine, node *fleet.Node, now time.Time) (upgradeProgress, string) {
	sent := fleetMachine.Annotations[upgradeVersionAnnotation]
	if upgradeStateIsOurs(fleetMachine, node) {
		switch {
		case node.UpgradeState == fleet.UpgradeStateFailed && node.BootState != fleet.BootStateActive:
			return upgradeFailedForGood, fmt.Sprintf("the node came back from its %s slot", node.BootState)
		case node.UpgradeState == fleet.UpgradeStateDone && node.BootState == fleet.BootStateActive:
			if sameVersion(fleetMachine.Status.OSVersion, sent) {
				return upgradeFinished, ""
			}
			return upgradeFailedForGood, fmt.Sprintf("the node reports version %s after the upgrade, expected %s; "+
				"check that osImage.version is the KAIROS_VERSION of the image osImage.source names",
				orUnknown(fleetMachine.Status.OSVersion), sent)
		}
	}

	var refused string
	// Only a node that is Online can have refused the command. A node that is down
	// is plausibly installing the image, and a terminal phase on its command was
	// not written by it (see rebootFailed).
	if node.Phase == fleet.PhaseOnline {
		if cmd := r.findCommand(ctx, fc, node.ID, fleetMachine.Annotations[upgradeCommandIDAnnotation], fleet.CommandUpgrade); cmd != nil {
			switch cmd.Phase {
			case fleet.CommandPhaseFailed:
				refused = "the node refused or could not install it: " + orUnknown(cmd.Result)
			case fleet.CommandPhaseExpired:
				refused = "the upgrade command expired before the node picked it up"
			}
		}
		if refused == "" && upgradeStateIsOurs(fleetMachine, node) && node.UpgradeState == fleet.UpgradeStateFailed {
			refused = "AuroraBoot reports the upgrade command failed"
		}
	}

	if startedAt, err := time.Parse(time.RFC3339, fleetMachine.Annotations[upgradeStartedAtAnnotation]); err == nil &&
		now.After(startedAt.Add(upgradeTimeout)) {
		why := fmt.Sprintf("it did not finish within %s", upgradeTimeout)
		if refused != "" {
			why += "; last, " + refused
		}
		return upgradeFailedForGood, why
	}
	if refused != "" {
		return upgradeRefused, refused
	}
	return upgradeRunning, ""
}

// upgradeStateIsOurs reports whether the upgrade state AuroraBoot reports for the
// node is that of the upgrade the controller last sent: requested at or after it
// was sent, allowing for clock skew, and after the upgrade the node had before.
func upgradeStateIsOurs(fleetMachine *infrav1.KairosFleetMachine, node *fleet.Node) bool {
	if node.UpgradeRequestedAt == nil {
		return false
	}
	sentAt, err := time.Parse(time.RFC3339, fleetMachine.Annotations[upgradeRequestedAtAnnotation])
	if err != nil || node.UpgradeRequestedAt.Before(sentAt.Add(-upgradeStateSkew)) {
		return false
	}
	if prev, err := time.Parse(time.RFC3339Nano, fleetMachine.Annotations[upgradePreviousRequestedAtAnnotation]); err == nil &&
		!node.UpgradeRequestedAt.After(prev) {
		return false
	}
	return true
}

// sameVersion compares two Kairos versions the way people write them: "4.1.2"
// and "v4.1.2" are the same version.
func sameVersion(a, b string) bool {
	return normalizeVersion(a) == normalizeVersion(b)
}

func normalizeVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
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
// node's upgrade, unless it is already there, in which case someone else owns it.
func (r *KairosFleetMachineReconciler) holdRemediation(ctx context.Context, machine *clusterv1.Machine) error {
	if machine == nil {
		return nil
	}
	if _, ok := machine.Annotations[clusterv1.MachineSkipRemediationAnnotation]; ok {
		return nil
	}
	orig := machine.DeepCopy()
	annotations.AddAnnotations(machine, map[string]string{
		clusterv1.MachineSkipRemediationAnnotation: skipRemediationValue,
		skipRemediationOwnerAnnotation:             markerValue,
	})
	if err := r.Patch(ctx, machine, client.MergeFrom(orig)); err != nil {
		return fmt.Errorf("setting %s on Machine %s: %w", clusterv1.MachineSkipRemediationAnnotation, machine.Name, err)
	}
	return nil
}

// releaseSkipRemediation removes the skip-remediation annotation holdRemediation
// set. A skip-remediation whose value is no longer the controller's was set again
// by someone else after the controller set it; it stays, and only the marker goes.
func (r *KairosFleetMachineReconciler) releaseSkipRemediation(ctx context.Context, machine *clusterv1.Machine) error {
	if machine == nil || machine.Annotations[skipRemediationOwnerAnnotation] == "" {
		return nil
	}
	orig := machine.DeepCopy()
	if v, ok := machine.Annotations[clusterv1.MachineSkipRemediationAnnotation]; ok && v == skipRemediationValue {
		delete(machine.Annotations, clusterv1.MachineSkipRemediationAnnotation)
	}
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
	for _, key := range []string{
		upgradeVersionAnnotation,
		upgradeCommandIDAnnotation,
		upgradeRequestedAtAnnotation,
		upgradeStartedAtAnnotation,
		upgradePreviousRequestedAtAnnotation,
		upgradeFailedAnnotation,
		upgradeRetryNotBeforeAnnotation,
	} {
		delete(fleetMachine.Annotations, key)
	}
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
