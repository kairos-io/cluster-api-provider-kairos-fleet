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
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/kairos-io/cluster-api-provider-kairos-fleet/api/v1alpha1"
	"github.com/kairos-io/cluster-api-provider-kairos-fleet/internal/fleet"
)

// clusterDeletingFixture is the deleting-machine graph (claimed node, finalizer,
// cluster-name label) with the KairosFleetCluster also deleting, owned by the CAPI
// Cluster and carrying its finalizer: what a "delete all the manifests at once"
// leaves behind.
func clusterDeletingFixture() []client.Object {
	objs := deletingFixture()
	now := metav1.Now()
	for _, o := range objs {
		switch obj := o.(type) {
		case *infrav1.KairosFleetCluster:
			obj.Finalizers = []string{infrav1.KairosFleetClusterFinalizer}
			obj.DeletionTimestamp = &now
			obj.OwnerReferences = []metav1.OwnerReference{{
				APIVersion: clusterv1.GroupVersion.String(), Kind: "Cluster", Name: "cl", UID: "cluster-uid",
			}}
		case *clusterv1.Cluster:
			obj.UID = "cluster-uid"
		case *infrav1.KairosFleetMachine:
			if obj.Labels == nil {
				obj.Labels = map[string]string{}
			}
			obj.Labels[clusterv1.ClusterNameLabel] = "cl"
		}
	}
	return objs
}

func reconcileKFC(t *testing.T, r *KairosFleetClusterReconciler) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "fc"},
	}); err != nil {
		t.Fatalf("Reconcile KairosFleetCluster: %v", err)
	}
}

func kfcGone(t *testing.T, c client.Client) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "fc"}, &infrav1.KairosFleetCluster{})
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		t.Fatalf("get KairosFleetCluster: %v", err)
	}
	return false
}

// Documents the bug in kairos-io/kairos#6356 as it behaves today: a deleting
// KairosFleetCluster drops its finalizer at once even though a KairosFleetMachine
// of the same cluster still holds a claimed node and has not been released.
// When the bug is fixed this assertion flips: the finalizer must stay until no
// machine of the cluster is left.
func TestClusterReconcile_Bug6356_DropsFinalizerWhileMachinesRemain(t *testing.T) {
	fc := &fleet.FakeClient{}
	mr, c := newReconciler(t, fc, clusterDeletingFixture())
	cr := &KairosFleetClusterReconciler{Client: c, Scheme: mr.Scheme, FleetClientFactory: mr.FleetClientFactory}

	// The machine is still there, with its node claimed.
	if kfm := getKFM(t, c); kfm.Annotations[infrav1.NodeIDAnnotation] != testNodeID {
		t.Fatalf("fixture: machine has no claimed node: %+v", kfm.Annotations)
	}

	reconcileKFC(t, cr)

	if !kfcGone(t, c) {
		t.Fatalf("current behaviour changed: KairosFleetCluster still present after delete reconcile with a machine remaining")
	}
	// The machine is untouched and still waiting for its release.
	getKFM(t, c)
	if len(fc.Releases) != 0 {
		t.Fatalf("unexpected release: %+v", fc.Releases)
	}
}

// Ordering half of the same bug: once the KairosFleetCluster is gone, the machine's
// delete cannot resolve the AuroraBoot connection, removes its finalizer and never
// calls Release, so the node keeps its claimKey in AuroraBoot.
func TestClusterThenMachineDelete_Bug6356_NodeIsNeverReleased(t *testing.T) {
	fc := &fleet.FakeClient{}
	mr, c := newReconciler(t, fc, clusterDeletingFixture())
	cr := &KairosFleetClusterReconciler{Client: c, Scheme: mr.Scheme, FleetClientFactory: mr.FleetClientFactory}

	reconcileKFC(t, cr)
	reconcileKFM(t, mr)

	assertKFMGone(t, c)
	if len(fc.Releases) != 0 {
		t.Fatalf("current behaviour changed: expected no release, got %+v", fc.Releases)
	}
}
