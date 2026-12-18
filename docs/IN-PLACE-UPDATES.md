# In-place updates of workers

A MachineDeployment's workers can move to a new Kairos image where they are: each worker's node
gets an A/B upgrade through AuroraBoot, and keeps its Machine, its node and its box. A cluster
needs no spare box in its group to roll its workers.

The provider serves a Cluster API runtime extension for Cluster API's in-place updates. For a
MachineDeployment whose `KairosFleetMachineTemplate` names an `osImage`, it covers these changes:

| Object | Field |
| --- | --- |
| MachineDeployment | `spec.template.spec.version` |
| KairosFleetMachineTemplate | `spec.template.spec.osImage` |
| KairosConfigTemplate | `spec.template.spec.kubernetesVersion` |

Any other change, or a template with no `osImage`, rolls out the usual way, by replacing machines.

## How an update runs

1. Cluster API asks the extension whether it can update the MachineSet in place
   (`CanUpdateMachineSet`), then moves the workers to the new MachineSet one at a time.
2. For each worker, Cluster API writes the new `osImage` to its `KairosFleetMachine` and the new
   version to its Machine. The `KairosFleetMachine` controller waits until every control-plane
   Machine of the cluster has that version, sets `cluster.x-k8s.io/skip-remediation` on the
   Machine, and sends AuroraBoot's `upgrade` command.
3. Cluster API calls `UpdateMachine` until the extension reports the update done: once the
   `KairosFleetMachine` reports `OSImageUpToDate` for its current spec and the node reports the new
   Kubernetes version.

A node that fails the upgrade, or comes back from its passive slot, makes `UpdateMachine` fail with
the reason from `OSImageUpToDate`. Cluster API keeps the Machine updating and retries; the
controller doesn't send that upgrade again. A new `osImage.version` starts another.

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
