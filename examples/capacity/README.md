# Capacity Admission

The controller refuses to create a Pod for a Sandbox whose declared capacity does
not fit in the cluster budget. This directory shows both shapes of the refusal: a
plain `Sandbox` that queue behind others, and a `SandboxWarmPool` that stops
growing at what fits.

The semantics, the flag, and the limits of the estimate are documented in
[Capacity Admission](../../docs/configuration.md#capacity-admission).

## Files

*   `sandboxes.yaml`: three `Sandbox` objects, each declaring 2 CPU / 4Gi of
    limits. On a Node with 10 CPU / 16Gi, two of them fit next to the system
    Pods and the rest report `InsufficientCapacity`.
*   `sandboxwarmpool.yaml`: a `SandboxTemplate` plus a `SandboxWarmPool` asking
    for 10 members of the same size. The pool creates only what fits and reports
    `CapacityLimited=True`.

## Try it

```bash
kubectl apply -f sandboxwarmpool.yaml
kubectl get sandboxwarmpool cap-pool -o jsonpath='{.status.conditions}' | jq .
# CapacityLimited=True, reason=InsufficientCapacity,
# message="3 of 10 replicas fit: ..."

kubectl apply -f sandboxes.yaml
kubectl get sandbox -o custom-columns=\
NAME:.metadata.name,\
CAPACITY:.status.conditions[?\(@.type==\"CapacityAvailable\"\)].status,\
REASON:.status.conditions[?\(@.type==\"CapacityAvailable\"\)].reason,\
MESSAGE:.status.conditions[?\(@.type==\"CapacityAvailable\"\)].message
```

Delete one of the admitted Sandboxes and the first of the queue becomes Ready
without waiting for its retry delay, because a Sandbox deletion wakes the queue.

The queue is also visible as a metric:

```bash
kubectl -n agent-sandbox-system port-forward deploy/agent-sandbox-controller 8080:8080 &
curl -s localhost:8080/metrics | grep -E 'agent_sandbox_(capacity_queued|warmpool_capacity_limited)'
```

## Sizing the budget

`--capacity-overcommit-factor` multiplies the Nodes' allocatable CPU and memory.
`1.0` means the declared limits of all admitted Sandboxes may not exceed the
allocatable total; `> 1` is a deliberate overcommit, which is reasonable for a
fleet that idles most of the time and bursts occasionally, and unreasonable for a
fleet that holds its limits. It must be greater than `0`.
