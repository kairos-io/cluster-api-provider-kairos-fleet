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
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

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

// A deleting KairosFleetCluster keeps its finalizer while a KairosFleetMachine of
// the same cluster is left, and drops it once that machine has released its node
// and gone.
func TestClusterReconcile_KeepsFinalizerWhileMachinesRemain(t *testing.T) {
	fc := &fleet.FakeClient{}
	mr, c := newReconciler(t, fc, clusterDeletingFixture())
	cr := &KairosFleetClusterReconciler{Client: c, Scheme: mr.Scheme, FleetClientFactory: mr.FleetClientFactory}

	if kfm := getKFM(t, c); kfm.Annotations[infrav1.NodeIDAnnotation] != testNodeID {
		t.Fatalf("fixture: machine has no claimed node: %+v", kfm.Annotations)
	}

	reconcileKFC(t, cr)

	if kfcGone(t, c) {
		t.Fatalf("KairosFleetCluster removed while a machine of its cluster remains")
	}
	kfc := &infrav1.KairosFleetCluster{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "fc"}, kfc); err != nil {
		t.Fatalf("get KairosFleetCluster: %v", err)
	}
	if !controllerutil.ContainsFinalizer(kfc, infrav1.KairosFleetClusterFinalizer) {
		t.Fatalf("finalizer dropped while a machine remains: %v", kfc.Finalizers)
	}
	getKFM(t, c)
	if len(fc.Releases) != 0 {
		t.Fatalf("unexpected release: %+v", fc.Releases)
	}

	reconcileKFM(t, mr)
	assertKFMGone(t, c)

	reconcileKFC(t, cr)
	if !kfcGone(t, c) {
		t.Fatalf("KairosFleetCluster still present once no machine of its cluster is left")
	}
}

// With the cluster and its machine deleted together, the machine still reaches
// AuroraBoot through the KairosFleetCluster and releases its node exactly once.
func TestClusterThenMachineDelete_ReleasesNode(t *testing.T) {
	fc := &fleet.FakeClient{}
	mr, c := newReconciler(t, fc, clusterDeletingFixture())
	cr := &KairosFleetClusterReconciler{Client: c, Scheme: mr.Scheme, FleetClientFactory: mr.FleetClientFactory}

	reconcileKFC(t, cr)
	reconcileKFM(t, mr)

	assertKFMGone(t, c)
	if len(fc.Releases) != 1 || fc.Releases[0].NodeID != testNodeID || fc.Releases[0].ClaimKey != "kfm-uid" {
		t.Fatalf("expected one release of %s with claim key kfm-uid, got %+v", testNodeID, fc.Releases)
	}
}

// A KairosFleetMachine maps to the KairosFleetCluster named by its Cluster's
// infrastructureRef, so the cluster is reconciled again when a machine goes away.
func TestFleetMachineToFleetCluster(t *testing.T) {
	objs := clusterDeletingFixture()
	for _, o := range objs {
		if cl, ok := o.(*clusterv1.Cluster); ok {
			cl.Spec.InfrastructureRef.APIGroup = infrav1.GroupVersion.Group
		}
	}
	mr, c := newReconciler(t, &fleet.FakeClient{}, objs)
	cr := &KairosFleetClusterReconciler{Client: c, Scheme: mr.Scheme}

	kfm := getKFM(t, c)
	got := cr.fleetMachineToFleetCluster(context.Background(), kfm)
	want := types.NamespacedName{Namespace: testNS, Name: "fc"}
	if len(got) != 1 || got[0].NamespacedName != want {
		t.Fatalf("expected a request for %s, got %+v", want, got)
	}

	delete(kfm.Labels, clusterv1.ClusterNameLabel)
	if got := cr.fleetMachineToFleetCluster(context.Background(), kfm); len(got) != 0 {
		t.Fatalf("expected no request for a machine without the cluster-name label, got %+v", got)
	}
}
