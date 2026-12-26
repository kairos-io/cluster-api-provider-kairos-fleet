# API reference

> Last verified against: cluster-api-provider-kairos-fleet v0.1.4 (CRDs in
> `config/crd/bases/` and controllers at the v0.1.4 tag), API group
> `infrastructure.cluster.x-k8s.io/v1alpha1`.

A hand-written field reference for the four Kairos Fleet API kinds. For the
generated schema (types, validation, defaults), use `kubectl explain` against
a cluster with the CRDs installed, for example `kubectl explain
kairosfleetmachine.spec`, or read `api/v1alpha1/*_types.go` directly.

## KairosFleetCluster

The infrastructure side of a Cluster API `Cluster`.

### spec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `controlPlaneEndpoint` | object | No | Endpoint of the workload cluster's API server. Operator-supplied; this provider does not allocate it. The object has no required fields in the schema, but the `KairosFleetCluster` does not become provisioned until `host` is set. |
| `controlPlaneEndpoint.host` | string | No (needed for provisioned) | Host of the workload cluster's API server. |
| `controlPlaneEndpoint.port` | int32 | No | Port of the workload cluster's API server, 1 to 65535. The default template sets 6443. |
| `auroraboot.url` | string | Yes | Base URL of the AuroraBoot fleet API. |
| `auroraboot.adminTokenSecretRef.name` | string | Yes | Name of a Secret in the same namespace holding the AuroraBoot admin bearer token under its `token` data key. |

### status

| Field | Type | Description |
| --- | --- | --- |
| `initialization.provisioned` | bool | The Cluster API v1beta2 InfraCluster readiness signal. True once the AuroraBoot connection is complete (`spec.auroraboot.url` is set and the admin-token Secret exists with a non-empty `token`) and `spec.controlPlaneEndpoint.host` is set. The controller does not call AuroraBoot to check the connection. |
| `conditions` | `[]metav1.Condition` | Includes a `Ready` condition with the reason `AuroraBootConnectionNotReady`, `WaitingForControlPlaneEndpoint` or `Provisioned`. |
| `failureReason` / `failureMessage` | string | Reserved for a terminal failure. The controller does not set them on a `KairosFleetCluster`: every state it reports can be fixed. |

## KairosFleetMachine

The infrastructure side of a Cluster API `Machine`, backed by a claimed
AuroraBoot node.

### spec

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `group` | string | Yes | AuroraBoot group to claim a node from. Accepts either the group's name or its ID; the controller resolves it to the ID before claiming. Must already exist and hold unclaimed, enrolled nodes; a name that does not (yet) resolve is a transient `GroupNotFound` wait, not a terminal failure. Only read while no node is claimed; changing it afterwards does not move the machine. |
| `providerID` | string | No, set by the controller | `kairos-fleet://<node-id>` once a node is claimed and confirmed rejoined. Do not set it yourself: the controller writes it, and the CRD does not enforce immutability or reject a user-supplied value. |
| `osImage.source` | string | With `osImage` | The Kairos image for the node to run, in the agent's upgrade source format, such as `oci:quay.io/example/kairos-k0s:v1.2.3`. Only registry images are accepted: it must start with `oci:` or `docker:` (the agent pulls both from a registry), hold no spaces, and be at most 512 characters. The agent's other forms (`dir:`, `file:`, `ocifile:`, or a name with no scheme) are refused, because they name paths on the node. A digest, as in `oci:quay.io/example/kairos-k0s@sha256:...`, pins the exact image. |
| `osImage.version` | string | With `osImage` | The `KAIROS_VERSION` that image reports in its os-release. A node reports its version, not the image it runs, so the controller compares versions, and every image needs its own. A leading `v` does not matter: `4.1.2` and `v4.1.2` are the same version. Letters, digits, `.`, `_`, `+` and `-`, at most 128 characters. |

With `osImage` set, a node that reports another version, or boots from another slot than `active`, is
upgraded with AuroraBoot's `upgrade` command:
- a newly claimed node, before its bootstrap cloud-config is applied, so it joins on that image;
- a machine whose node has its bootstrap cloud-config, in place, when `osImage` changes and the
  machine's owner has started an update. For a control-plane machine that means its Machine carries
  the `controlplane.cluster.x-k8s.io/in-place-update` annotation, which `KairosControlPlane` sets
  after it has checked etcd quorum. For any other machine it means Cluster API's in-place update
  marker (`in-place-updates.internal.cluster.x-k8s.io/update-in-progress`) is on it or on its
  Machine. Editing `osImage` on such a machine directly does not reboot it: `OSImageUpToDate`
  stays `False` with `WaitingForOwner` until the owner starts the update. The node installs the
  image and reboots. `Ready` keeps its value while the upgrade runs, and `OSImageUpToDate` reports
  progress. The Machine carries `cluster.x-k8s.io/skip-remediation` while the upgrade runs, so a
  health check doesn't replace it while it reboots.

A worker's upgrade waits until every control-plane Machine of its cluster has a version at least
the worker Machine's, so a worker never runs a newer Kubernetes than its control plane.
A MachineDeployment's workers move to a new image in place through the runtime extension in
[IN-PLACE-UPDATES.md](IN-PLACE-UPDATES.md). It does not update kubeadm workers in place.

How failures are handled:
- A command the node refuses, or one that fails or expires before the node runs it, is sent again
  about a minute later, under `Upgrading`, with the reason in the message. The usual cause is a
  node whose `phonehome.allowed_commands` does not include `upgrade`, which the operator fixes on
  the node.
- A node that comes back from its passive slot, or that reports another version than
  `osImage.version` once AuroraBoot has the upgrade done, ends in `UpgradeFailed`. That version is
  not sent again; a new `osImage.version` starts another upgrade. A version that never matches
  usually means `osImage.version` is not the `KAIROS_VERSION` of the image `osImage.source` names.
- An upgrade that has not finished 25 minutes after it was first sent ends in `UpgradeFailed`.
  From then on `Ready` follows the node again, so a node that stays down is reported as down.
- When `osImage.version` changes while an upgrade is running, the controller waits for that upgrade
  to finish or fail before it sends the next one.

The controller reads the node's boot slot, Kairos version and upgrade state from AuroraBoot. They
need AuroraBoot v0.29.0 or later, or the AuroraBoot released with Kairos v4.6.0 or later (from
then on AuroraBoot is released with Kairos). The node agent must report its boot slot too, which
kairos-agent does from v2.31.0. When AuroraBoot does not report them, the node is not upgraded:
`OSImageUpToDate` is `False` with `OSVersionNotReported`, and a new node is bootstrapped on the
image it has.

The node must allow `upgrade` in its `phonehome.allowed_commands`, and reach the image's registry,
with `upgrade.registry-auth` or `upgrade.allow-insecure-registries` in its cloud-config where the
registry needs them.

**MachineHealthCheck.** The upgrade of a newly claimed node happens before it joins, so pulling and
installing the image, applying the bootstrap cloud-config and two reboots all count against a
MachineHealthCheck's `nodeStartupTimeout`. Nothing holds remediation off during that time. Set
`nodeStartupTimeout` long enough for an image install on your hardware and network, for example
30 minutes, or enrol nodes that already run the image, so that no upgrade comes before the join.

### status

| Field | Type | Description |
| --- | --- | --- |
| `initialization.provisioned` | bool | The Cluster API v1beta2 InfraMachine readiness signal. True once the node is claimed, its cloud-config applied, and it has rejoined `Online`. |
| `osVersion` | string | The `KAIROS_VERSION` the node last reported. Empty with an AuroraBoot that does not report it. |
| `bootState` | string | The boot slot the node last reported: `active`, `passive` or `recovery`. Empty with an AuroraBoot that does not report it. |
| `addresses` | `[]clusterv1.MachineAddress` | The node's hostname, followed by the addresses the node reported to AuroraBoot, in the order it reported them (see [ARCHITECTURE.md](ARCHITECTURE.md)). An agent that reports no addresses leaves only the hostname. |
| `conditions` | `[]metav1.Condition` | Includes a `Ready` condition; see [QUICKSTART.md](QUICKSTART.md) for the reason values it cycles through. With `spec.osImage` set, also `OSImageUpToDate`: `True` (`UpToDate`) once the node reports `osImage.version` from its active slot; `False` with `Upgrading` while an upgrade is in progress or waits to be sent again, `WaitingForControlPlane` while a worker waits for its control plane, `UpgradeFailed` when the node came back from its passive slot, reported another version, or passed the deadline, `WaitingForOwner` when `osImage` changed on a joined node and no owner started an update, or `OSVersionNotReported` when AuroraBoot does not report the node's version. |
| `failureReason` / `failureMessage` | string | Set only on a terminal, unrecoverable failure: a claimed node that disappears from AuroraBoot entirely. A failed or expired `apply-cloud-config` or `reboot` command is not terminal; it sets a `CloudConfigFailed` or `RebootFailed` `Ready` condition and is retried automatically (see [QUICKSTART.md](QUICKSTART.md)). |

### Annotations the controller manages

These are set by the controller, not the user:

| Annotation | Purpose |
| --- | --- |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/node-id` | The claimed AuroraBoot node's ID. Source of `spec.providerID` and the release call on delete. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/claim-key` | The key the node was claimed with: the KairosFleetMachine's UID at claim time. The release on delete presents this key, not the current UID, because `clusterctl move` and a backup and restore recreate the object with a new UID and AuroraBoot refuses a release with any other key. A machine claimed before this annotation existed falls back to its UID. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/cloud-config-applied` | Marks that the bootstrap cloud-config has been handed to AuroraBoot, so it is not re-applied on every reconcile. Cleared automatically if the apply-cloud-config command later reports `Failed` or `Expired`, so a fixed node gets a fresh apply on the next reconcile. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/cloud-config-command-id` | The ID of the apply-cloud-config command the controller queued. Its outcome is read back from this exact command, not the first apply-cloud-config found for the node: AuroraBoot never prunes a node's command history, so an earlier failed attempt would otherwise shadow every later success. Cleared alongside `cloud-config-applied` on a `Failed` or `Expired` outcome. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/reboot-requested-at` | RFC 3339 timestamp of the reboot the controller requested to apply the staged config; used to detect rejoin. Cleared, with `reboot-command-id`, if that reboot reports `Failed` or `Expired`, so a fresh one is issued. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/reboot-command-id` | The ID of the reboot command the controller queued, so its outcome is read back from that exact command and an earlier failed reboot of the same node cannot shadow it. Same reasoning as `cloud-config-command-id`. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-version` | The `osImage.version` the controller last sent an upgrade for. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-command-id` | The ID of that upgrade command, so its outcome is read from it. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-requested-at` | RFC 3339 timestamp of the last time that upgrade was sent. AuroraBoot keeps the state of a node's last upgrade only, so its state counts only for an upgrade requested at or after it. Removed when a refused command is to be sent again. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-started-at` | RFC 3339 timestamp of the first time that version was sent. The 25 minute deadline counts from it; sending a refused command again does not restart it. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-previous-requested-at` | The upgrade time AuroraBoot reported for the node just before the controller sent its upgrade, so the outcome of an earlier upgrade is never taken for this one. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-failed` | Set when that version failed for good. Removed when `osImage.version` changes. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/upgrade-retry-not-before` | RFC 3339 timestamp before which a refused upgrade is not sent again. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/skip-remediation` | On the Machine: the controller set its `cluster.x-k8s.io/skip-remediation` (with the value `kairos-fleet-os-upgrade`) for an upgrade, and removes both when the upgrade is no longer running. A `skip-remediation` the controller didn't set, or one whose value someone changed, is left alone. |
| `kairos-fleet.infrastructure.cluster.x-k8s.io/retry-not-before` | RFC 3339 timestamp before which the controller will not queue a fresh `apply-cloud-config` or `reboot` after the node reported the previous one `Failed` or `Expired`. It paces those retries to about once a minute. It has to be recorded on the object, because clearing the command markers to allow the retry triggers an immediate reconcile. Removed when the fresh command is queued. |

## KairosFleetClusterTemplate

Wraps `KairosFleetClusterSpec` for `ClusterClass` use.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `template.metadata` | `clusterv1.ObjectMeta` | No | Metadata stamped onto each created `KairosFleetCluster`. |
| `template.spec` | `KairosFleetClusterSpec` | Yes | Same shape as `KairosFleetCluster.spec`, above. |

## KairosFleetMachineTemplate

Wraps `KairosFleetMachineSpec` for `MachineDeployment`/`MachineSet` (and
`ClusterClass`) use.

| Field | Type | Required | Description |
| --- | --- | --- | --- |
| `template.metadata` | `clusterv1.ObjectMeta` | No | Metadata stamped onto each created `KairosFleetMachine`. |
| `template.spec` | `KairosFleetMachineSpec` | Yes | Same shape as `KairosFleetMachine.spec`, above. A `MachineDeployment` of N replicas referencing this template claims N nodes from `template.spec.group`. |
