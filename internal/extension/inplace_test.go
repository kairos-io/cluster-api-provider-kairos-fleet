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

package extension

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	runtimecatalog "sigs.k8s.io/cluster-api/exp/runtime/catalog"
	runtimeserver "sigs.k8s.io/cluster-api/exp/runtime/server"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infrav1 "github.com/kairos-io/cluster-api-provider-kairos-fleet/api/v1alpha1"
)

const (
	ns        = "default"
	imageV1   = "v1.0.0"
	imageV2   = "v2.0.0"
	sourceV1  = "oci:registry.example/kairos:v1.0.0"
	sourceV2  = "oci:registry.example/kairos:v2.0.0"
	k8sV1     = "v1.36.2+k0s.0"
	k8sV2     = "v1.37.1+k0s.0"
	infraAPI  = "infrastructure.cluster.x-k8s.io/v1alpha1"
	bootAPI   = "bootstrap.cluster.x-k8s.io/v1beta2"
	otherKind = "DockerMachineTemplate"
)

func raw(t *testing.T, apiVersion, kind, name string, spec map[string]any) runtime.RawExtension {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"apiVersion": apiVersion, "kind": kind,
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     spec,
	})
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: b}
}

func image(version, source string) map[string]any {
	return map[string]any{"version": version, "source": source}
}

func templateSpec(spec map[string]any) map[string]any {
	return map[string]any{"template": map[string]any{"spec": spec}}
}

func machineSet(version string) clusterv1.MachineSet {
	ms := clusterv1.MachineSet{ObjectMeta: metav1.ObjectMeta{Name: "md-abc", Namespace: ns}}
	ms.Spec.Template.Spec.Version = version
	return ms
}

// applied applies p to the object in r and returns the value at path.
func applied(t *testing.T, r runtime.RawExtension, p runtimehooksv1.Patch, path ...string) any {
	t.Helper()
	o, err := decode(r)
	if err != nil {
		t.Fatal(err)
	}
	if p.IsDefined() {
		var ops []map[string]any
		if err := json.Unmarshal(p.Patch, &ops); err != nil {
			t.Fatalf("patch is not a JSON patch: %v", err)
		}
		for _, op := range ops {
			if op["op"] != "add" {
				t.Fatalf("unexpected op %v", op)
			}
			setPath(o.Spec, op["path"].(string)[len("/spec/"):], op["value"])
		}
	}
	return o.field(path...)
}

func setPath(m map[string]any, path string, v any) {
	parts := splitPath(path)
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = v
}

func splitPath(p string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(p); i++ {
		if i == len(p) || p[i] == '/' {
			out = append(out, p[start:i])
			start = i + 1
		}
	}
	return out
}

func TestCanUpdateMachineSet_CoversANewImageAndItsKubernetesVersion(t *testing.T) {
	req := &runtimehooksv1.CanUpdateMachineSetRequest{
		Current: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV1),
			InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v1", templateSpec(map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)})),
			BootstrapConfigTemplate:       raw(t, bootAPI, bootstrapConfigTemplateKind, "md-v1", templateSpec(map[string]any{"role": "worker", "kubernetesVersion": k8sV1})),
		},
		Desired: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV2),
			InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v2", templateSpec(map[string]any{"group": "workers", "osImage": image(imageV2, sourceV2)})),
			BootstrapConfigTemplate:       raw(t, bootAPI, bootstrapConfigTemplateKind, "md-v2", templateSpec(map[string]any{"role": "worker", "kubernetesVersion": k8sV2})),
		},
	}
	resp := &runtimehooksv1.CanUpdateMachineSetResponse{}
	(&Handlers{}).CanUpdateMachineSet(context.Background(), req, resp)

	if resp.Status != runtimehooksv1.ResponseStatusSuccess {
		t.Fatalf("status %s: %s", resp.Status, resp.Message)
	}
	if got := applied(t, req.Current.InfrastructureMachineTemplate, resp.InfrastructureMachineTemplatePatch, "template", "spec", "osImage", "version"); got != imageV2 {
		t.Fatalf("osImage.version after the patch = %v, want %s", got, imageV2)
	}
	if got := applied(t, req.Current.BootstrapConfigTemplate, resp.BootstrapConfigTemplatePatch, "template", "spec", "kubernetesVersion"); got != k8sV2 {
		t.Fatalf("kubernetesVersion after the patch = %v, want %s", got, k8sV2)
	}
	var ops []map[string]any
	if err := json.Unmarshal(resp.MachineSetPatch.Patch, &ops); err != nil || len(ops) != 1 ||
		ops[0]["path"] != "/spec/template/spec/version" || ops[0]["value"] != k8sV2 {
		t.Fatalf("MachineSet patch = %s, want the version set to %s", resp.MachineSetPatch.Patch, k8sV2)
	}
}

func TestCanUpdateMachineSet_LeavesOtherChangesToARollout(t *testing.T) {
	req := &runtimehooksv1.CanUpdateMachineSetRequest{
		Current: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV1),
			InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v1", templateSpec(map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)})),
		},
		Desired: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV1),
			InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v2", templateSpec(map[string]any{"group": "other", "osImage": image(imageV1, sourceV1)})),
		},
	}
	resp := &runtimehooksv1.CanUpdateMachineSetResponse{}
	(&Handlers{}).CanUpdateMachineSet(context.Background(), req, resp)

	if got := applied(t, req.Current.InfrastructureMachineTemplate, resp.InfrastructureMachineTemplatePatch, "template", "spec", "group"); got != "workers" {
		t.Fatalf("group after the patch = %v; a group change must be left for Cluster API to roll out", got)
	}
}

func TestCanUpdateMachineSet_CoversNothingWithoutAnImage(t *testing.T) {
	req := &runtimehooksv1.CanUpdateMachineSetRequest{
		Current: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV1),
			InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md", templateSpec(map[string]any{"group": "workers"})),
		},
		Desired: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV2),
			InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md", templateSpec(map[string]any{"group": "workers"})),
		},
	}
	resp := &runtimehooksv1.CanUpdateMachineSetResponse{}
	(&Handlers{}).CanUpdateMachineSet(context.Background(), req, resp)

	if resp.Status != runtimehooksv1.ResponseStatusSuccess || resp.MachineSetPatch.IsDefined() || resp.InfrastructureMachineTemplatePatch.IsDefined() {
		t.Fatalf("a new Kubernetes version with no image to carry it was covered: %+v", resp)
	}
}

func TestCanUpdateMachineSet_IgnoresOtherProviders(t *testing.T) {
	req := &runtimehooksv1.CanUpdateMachineSetRequest{
		Current: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV1),
			InfrastructureMachineTemplate: raw(t, infraAPI, otherKind, "md", templateSpec(map[string]any{"osImage": image(imageV1, sourceV1)})),
		},
		Desired: runtimehooksv1.CanUpdateMachineSetRequestObjects{
			MachineSet:                    machineSet(k8sV2),
			InfrastructureMachineTemplate: raw(t, infraAPI, otherKind, "md", templateSpec(map[string]any{"osImage": image(imageV2, sourceV2)})),
		},
	}
	resp := &runtimehooksv1.CanUpdateMachineSetResponse{}
	(&Handlers{}).CanUpdateMachineSet(context.Background(), req, resp)

	if resp.MachineSetPatch.IsDefined() || resp.InfrastructureMachineTemplatePatch.IsDefined() {
		t.Fatalf("covered a change for another provider's machines: %+v", resp)
	}
}

func TestCanUpdateMachine_CoversANewImageAndItsKubernetesVersion(t *testing.T) {
	m := func(v string) clusterv1.Machine {
		return clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: ns}, Spec: clusterv1.MachineSpec{Version: v}}
	}
	req := &runtimehooksv1.CanUpdateMachineRequest{
		Current: runtimehooksv1.CanUpdateMachineRequestObjects{
			Machine:               m(k8sV1),
			InfrastructureMachine: raw(t, infraAPI, infraMachineKind, "kfm", map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)}),
			BootstrapConfig:       raw(t, bootAPI, bootstrapConfigKind, "kc", map[string]any{"kubernetesVersion": k8sV1}),
		},
		Desired: runtimehooksv1.CanUpdateMachineRequestObjects{
			Machine:               m(k8sV2),
			InfrastructureMachine: raw(t, infraAPI, infraMachineKind, "kfm", map[string]any{"group": "workers", "osImage": image(imageV2, sourceV2)}),
			BootstrapConfig:       raw(t, bootAPI, bootstrapConfigKind, "kc", map[string]any{"kubernetesVersion": k8sV2}),
		},
	}
	resp := &runtimehooksv1.CanUpdateMachineResponse{}
	(&Handlers{}).CanUpdateMachine(context.Background(), req, resp)

	if got := applied(t, req.Current.InfrastructureMachine, resp.InfrastructureMachinePatch, "osImage", "source"); got != sourceV2 {
		t.Fatalf("osImage.source after the patch = %v, want %s", got, sourceV2)
	}
	if got := applied(t, req.Current.BootstrapConfig, resp.BootstrapConfigPatch, "kubernetesVersion"); got != k8sV2 {
		t.Fatalf("kubernetesVersion after the patch = %v, want %s", got, k8sV2)
	}
	if !resp.MachinePatch.IsDefined() {
		t.Fatal("the Machine's version change was not covered")
	}
}

// updateFixture is a worker whose KairosFleetMachine names imageV2 at generation 2.
type updateFixture struct {
	cond        *metav1.Condition
	kubelet     string
	osImageSpec map[string]any
}

func (f updateFixture) run(t *testing.T) *runtimehooksv1.UpdateMachineResponse {
	t.Helper()
	s := runtime.NewScheme()
	if err := clusterv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := infrav1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	kfm := &infrav1.KairosFleetMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "kfm", Namespace: ns, Generation: 2},
		Spec:       infrav1.KairosFleetMachineSpec{Group: "workers", OSImage: &infrav1.OSImage{Version: imageV2, Source: sourceV2}},
	}
	if f.cond != nil {
		kfm.Status.Conditions = []metav1.Condition{*f.cond}
	}
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: ns},
		Spec:       clusterv1.MachineSpec{Version: k8sV2},
	}
	if f.kubelet != "" {
		machine.Status.NodeInfo = &corev1.NodeSystemInfo{KubeletVersion: f.kubelet}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects([]client.Object{kfm, machine}...).
		WithStatusSubresource(kfm, machine).Build()
	if err := c.Status().Update(context.Background(), kfm); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(context.Background(), machine); err != nil {
		t.Fatal(err)
	}

	spec := f.osImageSpec
	if spec == nil {
		spec = image(imageV2, sourceV2)
	}
	req := &runtimehooksv1.UpdateMachineRequest{Desired: runtimehooksv1.UpdateMachineRequestObjects{
		Machine:               *machine,
		InfrastructureMachine: raw(t, infraAPI, infraMachineKind, "kfm", map[string]any{"group": "workers", "osImage": spec}),
	}}
	resp := &runtimehooksv1.UpdateMachineResponse{}
	(&Handlers{Client: c}).UpdateMachine(context.Background(), req, resp)
	return resp
}

func osImageCond(status metav1.ConditionStatus, reason string, generation int64) *metav1.Condition {
	return &metav1.Condition{
		Type: infrav1.OSImageUpToDateCondition, Status: status, Reason: reason,
		Message: "the fleet machine's own words", ObservedGeneration: generation, LastTransitionTime: metav1.Now(),
	}
}

func TestUpdateMachine_DoneOnceTheNodeRunsTheImageAndVersion(t *testing.T) {
	resp := updateFixture{cond: osImageCond(metav1.ConditionTrue, infrav1.OSImageUpToDateReason, 2), kubelet: "v1.37.1+k0s"}.run(t)
	if resp.Status != runtimehooksv1.ResponseStatusSuccess || resp.RetryAfterSeconds != 0 {
		t.Fatalf("got %+v, want done", resp)
	}
}

func TestUpdateMachine_InProgressWhileTheNodeUpgrades(t *testing.T) {
	resp := updateFixture{cond: osImageCond(metav1.ConditionFalse, infrav1.OSImageUpgradingReason, 2)}.run(t)
	if resp.Status != runtimehooksv1.ResponseStatusSuccess || resp.RetryAfterSeconds == 0 {
		t.Fatalf("got %+v, want in progress", resp)
	}
	if resp.Message != "the fleet machine's own words" {
		t.Fatalf("message %q doesn't pass on the machine's condition", resp.Message)
	}
}

func TestUpdateMachine_InProgressUntilTheMachineSeesTheNewImage(t *testing.T) {
	resp := updateFixture{cond: osImageCond(metav1.ConditionTrue, infrav1.OSImageUpToDateReason, 1), kubelet: "v1.37.1+k0s"}.run(t)
	if resp.RetryAfterSeconds == 0 {
		t.Fatalf("got %+v; a condition from an earlier generation must not finish the update", resp)
	}
}

func TestUpdateMachine_InProgressUntilTheNodeReportsTheNewVersion(t *testing.T) {
	resp := updateFixture{cond: osImageCond(metav1.ConditionTrue, infrav1.OSImageUpToDateReason, 2), kubelet: "v1.36.2+k0s"}.run(t)
	if resp.RetryAfterSeconds == 0 {
		t.Fatalf("got %+v, want in progress until the kubelet reports %s", resp, k8sV2)
	}
}

func TestUpdateMachine_FailsWithTheMachinesReasonWhenTheUpgradeFailed(t *testing.T) {
	resp := updateFixture{cond: osImageCond(metav1.ConditionFalse, infrav1.OSImageUpgradeFailedReason, 2)}.run(t)
	if resp.Status != runtimehooksv1.ResponseStatusFailure || resp.Message != "the fleet machine's own words" {
		t.Fatalf("got %+v, want a failure carrying the machine's reason", resp)
	}
}

func TestUpdateMachine_InProgressUntilTheMachineNamesTheDesiredImage(t *testing.T) {
	resp := updateFixture{
		cond:        osImageCond(metav1.ConditionTrue, infrav1.OSImageUpToDateReason, 2),
		kubelet:     "v1.37.1+k0s",
		osImageSpec: image("v3.0.0", "oci:registry.example/kairos:v3.0.0"),
	}.run(t)
	if resp.RetryAfterSeconds == 0 {
		t.Fatalf("got %+v, want in progress while the machine names another image", resp)
	}
}

func TestHandlersMatchTheirHooks(t *testing.T) {
	catalog := runtimecatalog.New()
	if err := runtimehooksv1.AddToCatalog(catalog); err != nil {
		t.Fatal(err)
	}
	srv, err := runtimeserver.New(runtimeserver.Options{Catalog: catalog})
	if err != nil {
		t.Fatal(err)
	}
	for _, eh := range (&Handlers{}).ExtensionHandlers() {
		if err := srv.AddExtensionHandler(eh); err != nil {
			t.Fatalf("%s: %v", eh.Name, err)
		}
	}
}

func TestCanUpdateMachineSet_DeclinesAVersionChangeWithTheSameImage(t *testing.T) {
	for name, desImage := range map[string]map[string]any{
		"same image":                  image(imageV1, sourceV1),
		"same version with a v added": image("1.0.0", sourceV1),
		"same version, other source":  image(imageV1, "oci:registry.example/kairos@sha256:"+strings.Repeat("a", 64)),
	} {
		t.Run(name, func(t *testing.T) {
			req := &runtimehooksv1.CanUpdateMachineSetRequest{
				Current: runtimehooksv1.CanUpdateMachineSetRequestObjects{
					MachineSet:                    machineSet(k8sV1),
					InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v1", templateSpec(map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)})),
					BootstrapConfigTemplate:       raw(t, bootAPI, bootstrapConfigTemplateKind, "md-v1", templateSpec(map[string]any{"role": "worker", "kubernetesVersion": k8sV1})),
				},
				Desired: runtimehooksv1.CanUpdateMachineSetRequestObjects{
					MachineSet:                    machineSet(k8sV2),
					InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v2", templateSpec(map[string]any{"group": "workers", "osImage": desImage})),
					BootstrapConfigTemplate:       raw(t, bootAPI, bootstrapConfigTemplateKind, "md-v2", templateSpec(map[string]any{"role": "worker", "kubernetesVersion": k8sV2})),
				},
			}
			resp := &runtimehooksv1.CanUpdateMachineSetResponse{}
			(&Handlers{}).CanUpdateMachineSet(context.Background(), req, resp)

			if resp.Status != runtimehooksv1.ResponseStatusSuccess || resp.MachineSetPatch.IsDefined() ||
				resp.InfrastructureMachineTemplatePatch.IsDefined() || resp.BootstrapConfigTemplatePatch.IsDefined() {
				t.Fatalf("a Kubernetes version change with no new image was claimed: %+v", resp)
			}
		})
	}
}

func TestCanUpdateMachine_DeclinesAVersionChangeWithTheSameImage(t *testing.T) {
	m := func(v string) clusterv1.Machine {
		return clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: ns}, Spec: clusterv1.MachineSpec{Version: v}}
	}
	req := &runtimehooksv1.CanUpdateMachineRequest{
		Current: runtimehooksv1.CanUpdateMachineRequestObjects{
			Machine:               m(k8sV1),
			InfrastructureMachine: raw(t, infraAPI, infraMachineKind, "kfm", map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)}),
			BootstrapConfig:       raw(t, bootAPI, bootstrapConfigKind, "kc", map[string]any{"kubernetesVersion": k8sV1}),
		},
		Desired: runtimehooksv1.CanUpdateMachineRequestObjects{
			Machine:               m(k8sV2),
			InfrastructureMachine: raw(t, infraAPI, infraMachineKind, "kfm", map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)}),
			BootstrapConfig:       raw(t, bootAPI, bootstrapConfigKind, "kc", map[string]any{"kubernetesVersion": k8sV2}),
		},
	}
	resp := &runtimehooksv1.CanUpdateMachineResponse{}
	(&Handlers{}).CanUpdateMachine(context.Background(), req, resp)

	if resp.MachinePatch.IsDefined() || resp.InfrastructureMachinePatch.IsDefined() || resp.BootstrapConfigPatch.IsDefined() {
		t.Fatalf("a Kubernetes version change with no new image was claimed: %+v", resp)
	}
}

func TestCanUpdate_DeclinesKubeadmWorkers(t *testing.T) {
	t.Run("MachineSet", func(t *testing.T) {
		req := &runtimehooksv1.CanUpdateMachineSetRequest{
			Current: runtimehooksv1.CanUpdateMachineSetRequestObjects{
				MachineSet:                    machineSet(k8sV1),
				InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v1", templateSpec(map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)})),
				BootstrapConfigTemplate:       raw(t, bootAPI, bootstrapConfigTemplateKind, "md-v1", templateSpec(map[string]any{"role": "worker", "distribution": "kubeadm"})),
			},
			Desired: runtimehooksv1.CanUpdateMachineSetRequestObjects{
				MachineSet:                    machineSet(k8sV2),
				InfrastructureMachineTemplate: raw(t, infraAPI, infraMachineTemplateKind, "md-v2", templateSpec(map[string]any{"group": "workers", "osImage": image(imageV2, sourceV2)})),
				BootstrapConfigTemplate:       raw(t, bootAPI, bootstrapConfigTemplateKind, "md-v2", templateSpec(map[string]any{"role": "worker", "distribution": "kubeadm"})),
			},
		}
		resp := &runtimehooksv1.CanUpdateMachineSetResponse{}
		(&Handlers{}).CanUpdateMachineSet(context.Background(), req, resp)
		if resp.MachineSetPatch.IsDefined() || resp.InfrastructureMachineTemplatePatch.IsDefined() || resp.BootstrapConfigTemplatePatch.IsDefined() {
			t.Fatalf("an image change for kubeadm workers was claimed: %+v", resp)
		}
	})
	t.Run("Machine", func(t *testing.T) {
		req := &runtimehooksv1.CanUpdateMachineRequest{
			Current: runtimehooksv1.CanUpdateMachineRequestObjects{
				InfrastructureMachine: raw(t, infraAPI, infraMachineKind, "kfm", map[string]any{"group": "workers", "osImage": image(imageV1, sourceV1)}),
				BootstrapConfig:       raw(t, bootAPI, bootstrapConfigKind, "kc", map[string]any{"distribution": "kubeadm"}),
			},
			Desired: runtimehooksv1.CanUpdateMachineRequestObjects{
				InfrastructureMachine: raw(t, infraAPI, infraMachineKind, "kfm", map[string]any{"group": "workers", "osImage": image(imageV2, sourceV2)}),
				BootstrapConfig:       raw(t, bootAPI, bootstrapConfigKind, "kc", map[string]any{"distribution": "kubeadm"}),
			},
		}
		resp := &runtimehooksv1.CanUpdateMachineResponse{}
		(&Handlers{}).CanUpdateMachine(context.Background(), req, resp)
		if resp.MachinePatch.IsDefined() || resp.InfrastructureMachinePatch.IsDefined() || resp.BootstrapConfigPatch.IsDefined() {
			t.Fatalf("an image change for a kubeadm worker was claimed: %+v", resp)
		}
	})
}

func TestUpdateMachine_FailsWhenAuroraBootDoesNotReportTheOS(t *testing.T) {
	resp := updateFixture{cond: osImageCond(metav1.ConditionFalse, infrav1.OSImageNotReportedReason, 2)}.run(t)
	if resp.Status != runtimehooksv1.ResponseStatusFailure {
		t.Fatalf("got %+v, want a failure: the node will never be upgraded", resp)
	}
}
