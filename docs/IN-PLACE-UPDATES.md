# In-place updates of workers

A MachineDeployment's workers can move to a new Kairos image where they are: each worker's node
gets an A/B upgrade through AuroraBoot, and keeps its Machine, its node and its box. A cluster
needs no spare box in its group to roll its workers.

The provider serves a Cluster API runtime extension for Cluster API's in-place updates. For a
MachineDeployment whose `KairosFleetMachineTemplate` names an `osImage` with a new
`osImage.version`, it covers these changes:

| Object | Field |
| --- | --- |
| MachineDeployment | `spec.template.spec.version` |
| KairosFleetMachineTemplate | `spec.template.spec.osImage` |
| KairosConfigTemplate | `spec.template.spec.kubernetesVersion` |

Any other change rolls out the usual way, by replacing machines. So do these, which the extension
declines:

- A template with no `osImage`.
- A change of the Kubernetes version (`spec.template.spec.version` or `kubernetesVersion`) while
  `osImage.version` stays the same. A Kairos node gets its Kubernetes version from its image, so
  only a new image can move it. Change `osImage` with the version.
- A change of `osImage.source` alone, with the same `osImage.version`. The version names the image,
  so the node already counts as running it.
- Workers whose `KairosConfigTemplate` has `distribution: kubeadm`. Their kubelet comes with the
  image, but a kubeadm node also needs `kubeadm upgrade node`, which an image upgrade does not run.
  Cluster API replaces those workers.

## How an update runs

1. Cluster API asks the extension whether it can update the MachineSet in place
   (`CanUpdateMachineSet`), then moves the workers to the new MachineSet one at a time.
2. For each worker, Cluster API writes the new `osImage` to its `KairosFleetMachine` and the new
   version to its Machine. The `KairosFleetMachine` controller waits until every control-plane
   Machine of the cluster has that version, sets `cluster.x-k8s.io/skip-remediation` on the
   Machine, and sends AuroraBoot's `upgrade` command. It upgrades a joined worker only while Cluster
   API's in-place update is going on, so an edit of a `KairosFleetMachine` alone does not reboot the
   node.
3. Cluster API calls `UpdateMachine` until the extension reports the update done: once the
   `KairosFleetMachine` reports `OSImageUpToDate` for its current spec and the node reports the new
   Kubernetes version.

A node that comes back from its passive slot, reports another version than `osImage.version`, or
has not finished 25 minutes after the upgrade was first sent makes `UpdateMachine` fail with the
reason from `OSImageUpToDate`, and so does an AuroraBoot that does not report the node's version
(see [API.md](API.md#kairosfleetmachine) for the release needed). Cluster API keeps the Machine
updating and retries; the controller doesn't send that upgrade again. A new `osImage.version`
starts another. A command the node refuses, or one that expires before the node picks it up, is
sent again about a minute later, and `UpdateMachine` stays in progress meanwhile.

The controller sets `cluster.x-k8s.io/skip-remediation` only when the Machine does not have it, and
marks it as its own. It removes it once the upgrade is no longer running: done, failed, past its
deadline, or waiting to be sent again. A `skip-remediation` set by anyone else, including one set
again by hand while the upgrade ran, is left in place.

A MachineHealthCheck is not held off for new machines: their nodes are upgraded before they join,
so the image install counts against `nodeStartupTimeout`. See
[API.md](API.md#kairosfleetmachine) for guidance.

## Turning it on

The extension's Service and certificate are part of the provider's components. Cluster API calls it
only when these are in place:

- Cluster API's `RuntimeSDK` and `InPlaceUpdates` feature gates, on the core provider
  (`EXP_RUNTIME_SDK=true` and `EXP_IN_PLACE_UPDATES=true` with clusterctl).
- An `ExtensionConfig` naming the extension, with a namespace selector:

  ```yaml
  apiVersion: runtime.cluster.x-k8s.io/v1beta2
  kind: ExtensionConfig
  metadata:
    name: kairos-fleet-in-place
    annotations:
      runtime.cluster.x-k8s.io/inject-ca-from-secret: capi-kairos-fleet-system/capi-kairos-fleet-runtime-extension-cert
  spec:
    clientConfig:
      service:
        name: capi-kairos-fleet-runtime-extension
        namespace: capi-kairos-fleet-system
        port: 443
    namespaceSelector:
      matchLabels:
        kairos.io/in-place-updates: "true"
  ```

- MachineDeployments that don't surge: `spec.rollout.strategy.rollingUpdate` with `maxSurge: 0`
  and `maxUnavailable: 1`.

Cluster API calls exactly one extension for each machine. If another provider's extension also
selects a namespace, rollouts there stop, with the reason only in Cluster API's log. Select the
namespaces of Kairos clusters only, and keep other in-place extensions off them.

## Not covered

- Control-plane machines. `KairosControlPlane` updates its own machines in place with
  `rolloutStrategy.type: InPlace`, without these hooks.
- Rolling back. A node that falls back to its previous image stays on it; move the template back,
  or on to a fixed image.
