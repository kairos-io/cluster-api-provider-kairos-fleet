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

// Package extension is a Cluster API runtime extension that updates Kairos fleet
// machines in place: a new Kairos image, and the Kubernetes version it carries,
// become an A/B upgrade of the machine's node through AuroraBoot instead of a new
// machine. Cluster API writes the new spec.osImage to the KairosFleetMachine, whose
// controller upgrades the node; UpdateMachine reports when the node runs it.
package extension

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/blang/semver/v4"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	runtimeserver "sigs.k8s.io/cluster-api/exp/runtime/server"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	infrav1 "github.com/kairos-io/cluster-api-provider-kairos-fleet/api/v1alpha1"
)

// addOp is the JSON patch operation that sets the field at path to value.
func addOp(path string, value any) map[string]any {
	return map[string]any{"op": "add", "path": path, "value": value}
}

const (
	infraMachineKind            = "KairosFleetMachine"
	infraMachineTemplateKind    = "KairosFleetMachineTemplate"
	bootstrapAPIGroup           = "bootstrap.cluster.x-k8s.io"
	bootstrapConfigKind         = "KairosConfig"
	bootstrapConfigTemplateKind = "KairosConfigTemplate"

	// kubeadmDistribution is the KairosConfig distribution whose Kubernetes
	// version does not come from the image alone: a kubeadm worker needs
	// "kubeadm upgrade node" as well, which an image upgrade does not run.
	kubeadmDistribution = "kubeadm"

	// updateRetrySeconds is how often Cluster API asks again while a node installs
	// its image and reboots, which takes minutes.
	updateRetrySeconds = 15
)

// Handlers serve the in-place update hooks. Client reads KairosFleetMachines and
// Machines.
type Handlers struct {
	Client client.Client
}

// ExtensionHandlers are the handlers to add to a runtime extension server.
func (h *Handlers) ExtensionHandlers() []runtimeserver.ExtensionHandler {
	return []runtimeserver.ExtensionHandler{
		{Hook: runtimehooksv1.CanUpdateMachine, Name: "can-update-machine", HandlerFunc: h.CanUpdateMachine},
		{Hook: runtimehooksv1.CanUpdateMachineSet, Name: "can-update-machineset", HandlerFunc: h.CanUpdateMachineSet},
		{Hook: runtimehooksv1.UpdateMachine, Name: "update-machine", HandlerFunc: h.UpdateMachine},
	}
}

// object is the part of a hook's object the handlers read.
type object struct {
	APIVersion string         `json:"apiVersion"`
	Kind       string         `json:"kind"`
	Metadata   objectMeta     `json:"metadata"`
	Spec       map[string]any `json:"spec"`
}

type objectMeta struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
}

func decode(raw runtime.RawExtension) (*object, error) {
	data := raw.Raw
	if len(data) == 0 && raw.Object != nil {
		var err error
		if data, err = json.Marshal(raw.Object); err != nil {
			return nil, err
		}
	}
	if len(data) == 0 {
		return nil, nil
	}
	o := &object{}
	if err := json.Unmarshal(data, o); err != nil {
		return nil, err
	}
	return o, nil
}

func (o *object) is(group, kind string) bool {
	return o != nil && o.Kind == kind && strings.HasPrefix(o.APIVersion, group+"/")
}

// field returns the value at path under spec, or nil.
func (o *object) field(path ...string) any {
	if o == nil {
		return nil
	}
	var cur any = o.Spec
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
}

// jsonPatch builds the JSON patch that sets each changed field. Fields are paths
// under spec; a field the desired object leaves out is skipped, since Cluster API
// then has a difference left and rolls the machine instead.
type jsonPatch []map[string]any

func (p *jsonPatch) set(current, desired *object, path ...string) {
	want := desired.field(path...)
	if want == nil || reflect.DeepEqual(current.field(path...), want) {
		return
	}
	*p = append(*p, addOp("/spec/"+strings.Join(path, "/"), want))
}

func (p jsonPatch) patch() (runtimehooksv1.Patch, error) {
	if len(p) == 0 {
		return runtimehooksv1.Patch{}, nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return runtimehooksv1.Patch{}, err
	}
	return runtimehooksv1.Patch{PatchType: runtimehooksv1.JSONPatchType, Patch: b}, nil
}

// newImage returns why a change cannot be carried out as an image upgrade, or ""
// when it can: the desired osImage names another version than the current one. A
// Kubernetes version moves only with a new image, so a version change with the
// same image is declined and Cluster API replaces the machines. So is an image
// change for kubeadm workers, whose kubelet an image upgrade would swap without
// "kubeadm upgrade node".
func newImage(curImage, desImage any, curBoot, desBoot *object, distribution ...string) string {
	des, _ := desImage.(map[string]any)
	if des == nil {
		return "the desired machine names no osImage"
	}
	cur, _ := curImage.(map[string]any)
	desVersion, _ := des["version"].(string)
	curVersion, _ := cur["version"].(string)
	if cur != nil && normalizeImageVersion(curVersion) == normalizeImageVersion(desVersion) {
		return "osImage.version does not change, and the Kubernetes version moves only with a new image"
	}
	for _, boot := range []*object{curBoot, desBoot} {
		isKairos := boot.is(bootstrapAPIGroup, bootstrapConfigKind) || boot.is(bootstrapAPIGroup, bootstrapConfigTemplateKind)
		if d, _ := boot.field(distribution...).(string); isKairos && d == kubeadmDistribution {
			return "kubeadm workers need kubeadm upgrade node, which an image upgrade does not run"
		}
	}
	return ""
}

// normalizeImageVersion matches the controller's comparison: "4.1.2" and "v4.1.2"
// are the same version.
func normalizeImageVersion(v string) string {
	return strings.TrimPrefix(strings.TrimSpace(v), "v")
}

// CanUpdateMachineSet covers a MachineSet's Kubernetes version, its
// KairosFleetMachineTemplate's osImage, and its KairosConfigTemplate's
// kubernetesVersion, when the desired template names an image with a new version.
// Any other change, a version change with the same image, and any change for
// kubeadm workers are left for Cluster API to roll out by replacing machines.
func (h *Handlers) CanUpdateMachineSet(ctx context.Context, req *runtimehooksv1.CanUpdateMachineSetRequest, resp *runtimehooksv1.CanUpdateMachineSetResponse) {
	resp.SetStatus(runtimehooksv1.ResponseStatusSuccess)
	log := logf.FromContext(ctx).WithValues("MachineSet", req.Desired.MachineSet.Name)

	curInfra, err := decode(req.Current.InfrastructureMachineTemplate)
	if err != nil {
		fail(resp, "reading the current infrastructure machine template: %v", err)
		return
	}
	desInfra, err := decode(req.Desired.InfrastructureMachineTemplate)
	if err != nil {
		fail(resp, "reading the desired infrastructure machine template: %v", err)
		return
	}
	if !curInfra.is(infrav1.GroupVersion.Group, infraMachineTemplateKind) || !desInfra.is(infrav1.GroupVersion.Group, infraMachineTemplateKind) {
		return
	}
	curBoot, err := decode(req.Current.BootstrapConfigTemplate)
	if err != nil {
		fail(resp, "reading the current bootstrap config template: %v", err)
		return
	}
	desBoot, err := decode(req.Desired.BootstrapConfigTemplate)
	if err != nil {
		fail(resp, "reading the desired bootstrap config template: %v", err)
		return
	}
	if why := newImage(curInfra.field("template", "spec", "osImage"), desInfra.field("template", "spec", "osImage"),
		curBoot, desBoot, "template", "spec", "distribution"); why != "" {
		log.Info("Not updating in place: " + why)
		return
	}

	var infra jsonPatch
	infra.set(curInfra, desInfra, "template", "spec", "osImage")

	var ms jsonPatch
	if cur, des := req.Current.MachineSet.Spec.Template.Spec.Version, req.Desired.MachineSet.Spec.Template.Spec.Version; des != "" && cur != des {
		ms = append(ms, addOp("/spec/template/spec/version", des))
	}

	var boot jsonPatch
	if curBoot.is(bootstrapAPIGroup, bootstrapConfigTemplateKind) && desBoot.is(bootstrapAPIGroup, bootstrapConfigTemplateKind) {
		boot.set(curBoot, desBoot, "template", "spec", "kubernetesVersion")
	}

	if resp.InfrastructureMachineTemplatePatch, err = infra.patch(); err != nil {
		fail(resp, "%v", err)
		return
	}
	if resp.MachineSetPatch, err = ms.patch(); err != nil {
		fail(resp, "%v", err)
		return
	}
	if resp.BootstrapConfigTemplatePatch, err = boot.patch(); err != nil {
		fail(resp, "%v", err)
	}
}

// CanUpdateMachine covers the same changes on one Machine, its KairosFleetMachine
// and its KairosConfig.
func (h *Handlers) CanUpdateMachine(ctx context.Context, req *runtimehooksv1.CanUpdateMachineRequest, resp *runtimehooksv1.CanUpdateMachineResponse) {
	resp.SetStatus(runtimehooksv1.ResponseStatusSuccess)
	log := logf.FromContext(ctx).WithValues("Machine", req.Desired.Machine.Name)

	curInfra, err := decode(req.Current.InfrastructureMachine)
	if err != nil {
		fail(resp, "reading the current infrastructure machine: %v", err)
		return
	}
	desInfra, err := decode(req.Desired.InfrastructureMachine)
	if err != nil {
		fail(resp, "reading the desired infrastructure machine: %v", err)
		return
	}
	if !curInfra.is(infrav1.GroupVersion.Group, infraMachineKind) || !desInfra.is(infrav1.GroupVersion.Group, infraMachineKind) {
		return
	}
	curBoot, err := decode(req.Current.BootstrapConfig)
	if err != nil {
		fail(resp, "reading the current bootstrap config: %v", err)
		return
	}
	desBoot, err := decode(req.Desired.BootstrapConfig)
	if err != nil {
		fail(resp, "reading the desired bootstrap config: %v", err)
		return
	}
	if why := newImage(curInfra.field("osImage"), desInfra.field("osImage"), curBoot, desBoot, "distribution"); why != "" {
		log.Info("Not updating in place: " + why)
		return
	}

	var infra jsonPatch
	infra.set(curInfra, desInfra, "osImage")

	var m jsonPatch
	if cur, des := req.Current.Machine.Spec.Version, req.Desired.Machine.Spec.Version; des != "" && cur != des {
		m = append(m, addOp("/spec/version", des))
	}

	var boot jsonPatch
	if curBoot.is(bootstrapAPIGroup, bootstrapConfigKind) && desBoot.is(bootstrapAPIGroup, bootstrapConfigKind) {
		boot.set(curBoot, desBoot, "kubernetesVersion")
	}

	if resp.InfrastructureMachinePatch, err = infra.patch(); err != nil {
		fail(resp, "%v", err)
		return
	}
	if resp.MachinePatch, err = m.patch(); err != nil {
		fail(resp, "%v", err)
		return
	}
	if resp.BootstrapConfigPatch, err = boot.patch(); err != nil {
		fail(resp, "%v", err)
	}
}

// UpdateMachine reports the update done once the KairosFleetMachine's node runs
// the desired osImage from its active slot and the Machine's node reports the
// desired Kubernetes version. The KairosFleetMachine controller sends the upgrade
// when Cluster API writes the new osImage, so this only reads.
func (h *Handlers) UpdateMachine(ctx context.Context, req *runtimehooksv1.UpdateMachineRequest, resp *runtimehooksv1.UpdateMachineResponse) {
	desInfra, err := decode(req.Desired.InfrastructureMachine)
	if err != nil {
		fail(resp, "reading the infrastructure machine: %v", err)
		return
	}
	if !desInfra.is(infrav1.GroupVersion.Group, infraMachineKind) {
		fail(resp, "Machine %s is not a Kairos fleet machine", req.Desired.Machine.Name)
		return
	}

	kfm := &infrav1.KairosFleetMachine{}
	if err := h.Client.Get(ctx, types.NamespacedName{Namespace: desInfra.Metadata.Namespace, Name: desInfra.Metadata.Name}, kfm); err != nil {
		fail(resp, "reading KairosFleetMachine %s: %v", desInfra.Metadata.Name, err)
		return
	}

	want := kfm.Spec.OSImage
	if want == nil {
		done(resp, "The machine names no Kairos image")
		return
	}
	if v, _ := desInfra.field("osImage", "version").(string); v != "" && v != want.Version {
		inProgress(resp, "Waiting for the machine to name image %s", v)
		return
	}

	cond := meta.FindStatusCondition(kfm.Status.Conditions, infrav1.OSImageUpToDateCondition)
	switch {
	case cond == nil || cond.ObservedGeneration < kfm.Generation:
		inProgress(resp, "Waiting for the node's upgrade to %s to start", want.Version)
		return
	case cond.Reason == infrav1.OSImageUpgradeFailedReason, cond.Reason == infrav1.OSImageNotReportedReason:
		fail(resp, "%s", cond.Message)
		return
	case cond.Status != "True":
		inProgress(resp, "%s", cond.Message)
		return
	}

	machine := &clusterv1.Machine{}
	if err := h.Client.Get(ctx, types.NamespacedName{Namespace: req.Desired.Machine.Namespace, Name: req.Desired.Machine.Name}, machine); err != nil {
		fail(resp, "reading Machine %s: %v", req.Desired.Machine.Name, err)
		return
	}
	if wantK8s := req.Desired.Machine.Spec.Version; wantK8s != "" {
		var got string
		if machine.Status.NodeInfo != nil {
			got = machine.Status.NodeInfo.KubeletVersion
		}
		if !sameVersion(got, wantK8s) {
			inProgress(resp, "The node runs %s; waiting for it to report Kubernetes %s", want.Version, wantK8s)
			return
		}
	}
	done(resp, "The node runs %s", want.Version)
}

// sameVersion compares major, minor and patch: a node reports v1.2.3+k0s while
// the Machine asks for v1.2.3+k0s.0.
func sameVersion(a, b string) bool {
	va, errA := semver.ParseTolerant(a)
	vb, errB := semver.ParseTolerant(b)
	if errA != nil || errB != nil {
		return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v")
	}
	return va.Major == vb.Major && va.Minor == vb.Minor && va.Patch == vb.Patch
}

func fail(resp runtimehooksv1.ResponseObject, format string, args ...any) {
	resp.SetStatus(runtimehooksv1.ResponseStatusFailure)
	resp.SetMessage(fmt.Sprintf(format, args...))
}

func inProgress(resp *runtimehooksv1.UpdateMachineResponse, format string, args ...any) {
	resp.SetStatus(runtimehooksv1.ResponseStatusSuccess)
	resp.SetMessage(fmt.Sprintf(format, args...))
	resp.RetryAfterSeconds = updateRetrySeconds
}

func done(resp *runtimehooksv1.UpdateMachineResponse, format string, args ...any) {
	resp.SetStatus(runtimehooksv1.ResponseStatusSuccess)
	resp.SetMessage(fmt.Sprintf(format, args...))
	resp.RetryAfterSeconds = 0
}
