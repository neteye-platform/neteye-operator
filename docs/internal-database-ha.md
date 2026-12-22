# High availability of the Internal database

Scope: the CloudNativePG `Cluster` that the operator runs for a tenant
(`spec.database.internal`). CloudNativePG 1.31, PostgreSQL 19, OpenEBS LVM.

## Why the primary restarted when `instances` changed

CloudNativePG stores the rendered `pod.Spec` in the annotation `cnpg.io/podSpec`
of every pod and compares it with the one it renders from the Cluster
(`checkPodSpecIsOutdated`). A difference starts a rolling update: replicas
first, the primary last. The default `primaryUpdateMethod: restart` restarts the
primary in place, without a switchover ("Primary instance is being restarted
without a switchover"); with one instance the pod is deleted.

`spec.instances` is not part of the pod spec. `spec.affinity.podAntiAffinityType`
is: `preferred` renders a weighted term, `required` a hard one. Before `fed74bd`
the operator used `preferred` with one instance and `required` with more, so
every change between 1 and more than 1 changed the pod spec.

This comes from reading the CloudNativePG source; the check on the real cluster
(plan below) is the proof.

## What the operator does now

- `podAntiAffinityType: required` whatever the number of instances. With one
  instance nothing else of the Cluster shares its node, so nothing changes. The
  term selects `cnpg.io/cluster=<name>` pods of the namespace of the tenant, so
  databases of different tenants share workers.
- Changing only `instances` changes only `spec.instances` of the Cluster (unit
  and envtest tests).
- The operator writes only the fields it owns (`instances`, anti-affinity type,
  `enableSuperuserAccess`, `storage.size`, `imageName`, `pg_hba`, managed
  roles) and only when they differ. It never writes the status, never chooses
  the primary, never deletes pods or volumes, and never lowers `instances`
  because of the nodes.

### Limits that stay

- Any other change of the pod spec (a new image on upgrade, a change of
  resources, a restart annotation) makes CloudNativePG roll the pods. With one
  instance this is a restart of the only pod; with more, replicas first and then
  the primary. `primaryUpdateMethod` is left to CloudNativePG (default
  `restart`); `switchover` would avoid the downtime of the primary with more than
  one instance, but changes a policy of CloudNativePG, and is not forced.
- `required` anti-affinity: an instance whose node is down or drained stays
  Pending until a node is available, as its local volume pins it to the node.
  With 2 workers and 2 instances, draining a worker leaves one instance down.

## State of the database

The component `database` of the tenant uses the existing states; the new part
is the `reason`. Each entry gives the state, the reason, and whether the
services are held back.

- Primary serves, every instance ready: Ready, `ClusterReady`, not held back.
- Primary serves, fewer instances ready: Progressing, `RedundancyDegraded`, not
  held back.
- Primary changes (`targetPrimary` differs from `currentPrimary`): Progressing,
  `FailoverInProgress`, held back.
- No primary serves: Progressing, then Degraded after 2 minutes,
  `PrimaryUnavailable`, held back.
- New Cluster: Progressing, `WaitingForCluster`, held back.
- Instance Pending, node down or cordoned: Progressing, `WaitingForNode`, held
  back only if the primary does not serve.
- Instance Pending, fewer nodes than instances: Degraded,
  `InstanceUnschedulable`, held back.
- Volume Pending on a node that is up: Degraded, `VolumePending`, held back.

"The primary serves" means: `currentPrimary` is set and equals `targetPrimary`,
its pod is Ready, and the Service `neteye-database-rw` has a ready endpoint (when
the pods or the slices cannot be read, the condition Ready of the Cluster is
used). The free text of `status.phase` decides nothing; it is copied in the
message, with the reason and the message of the condition Ready, so that what
CloudNativePG says is never hidden. The 2 minutes are the wait that the database
already has for pods and volumes.

A tenant with a lost replica is therefore not Ready (phase `NotReady`): the
redundancy is not there.

## Changes from the earlier builds of this branch

- A tenant with one instance created before `fed74bd` has the `preferred`
  anti-affinity: the first reconciliation sets `required` and CloudNativePG rolls
  its only pod once (a short downtime, same volume). Tenants with more instances
  already had `required`: no change.
- A lost replica no longer leaves the tenant Ready.
- An instance that cannot be scheduled because a node is down is no longer
  Degraded.
- A database with no primary is reported at once as not ready; before, the same.
  It becomes Degraded only after 2 minutes.
- RBAC: the operator reads `nodes` and `discovery.k8s.io/endpointslices`
  (`get`, `list`).

The CRD of the tenant does not change.

## What the automated tests cover and what they do not

Unit and envtest (fake API server, CRDs of CloudNativePG 1.31.0): the Cluster
spec for 0/1/2/3/5 instances; scaling 1→2, 2→1, 2→3, 3→5, 5→2 changes only
`instances`; repeated reconciliation writes nothing through a failover;
the assessment of lost replica, failover, new primary, old primary back,
transient and persistent unrecoverable, endpoints, unschedulable pod, Pending
volume, missing nodes; the NetworkPolicy selects the instances by label only and
keeps tenants apart; a Cluster of an older build.

They cannot tell whether CloudNativePG rolls the pods, nor how the real status
moves. That is the plan below.

## Plan of the checks on a real cluster

Record before and after each step: UID, `restartCount` and `startTime` of every
`neteye-database-*` pod (a recreated pod resets the restart count, so the UID is
the proof), the annotation `cnpg.io/podSpec`, the PVC names and UIDs, the events
of the Cluster.

1. 1 → 2 instances: UID and start time of `neteye-database-1` are unchanged; the
   annotation `cnpg.io/podSpec` is identical; `-2` is added with a new PVC.
2. 2 → 1: the surviving pod is unchanged. 2 → 3 and 3 → 2 likewise.
3. A tenant created by an earlier build with one instance: one rollout, then no
   more at later scalings. Measure the downtime.
4. Continuous writes (a counter every 100 ms) and the Service `neteye-database-rw`
   during every step above: no failed write on scaling.
5. Classis Server: restarts count and when, during scaling and during a failover.
6. Lose a replica (stop the node): the tenant is `NotReady` with
   `RedundancyDegraded`, the Classis Server keeps running, the writes go on.
7. Lose the primary: `FailoverInProgress`, then Ready after the old primary
   returns as a replica; compare the timeline and the SQL markers; time to a ready
   tenant and to the first write.
8. Lose the primary with one and with two CloudNativePG controllers (the
   controller is sized by neteye-setup): confirm 387 s and 80 s.
9. Cluster of 2 workers with 3 instances: the third stays Pending, the tenant is
   Degraded `InstanceUnschedulable`, `spec.instances` stays 3. Cordon one of 2
   workers with 2 instances: `WaitingForNode`, not Degraded.
10. A volume group missing on one worker: `VolumePending` names it.
11. Two tenants on the same workers: both schedule; neither reaches the other's
    PostgreSQL on 5432 (test from a pod of the other tenant).
12. Replication on 5432 works after a promotion, after the pods are recreated
    with new addresses, and with 3 instances.
13. Transient `unrecoverable` on a node restart: the tenant is Progressing, not
    Failed, if it clears within 2 minutes.
14. The reconciliation does not write the Cluster: `resourceVersion` stays the
    same over several minutes with a stable cluster, and while CloudNativePG
    changes its status.
