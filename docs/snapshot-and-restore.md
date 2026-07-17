# Snapshot and Restore

See also [the proposal of the functionality](https://github.com/topolvm/topolvm/blob/main/docs/proposals/thin-snapshots-restore.md).

## Getting Started

### Prerequisites

You need to create a thin pool of LVM beforehand, because TopoLVM doesn't create one. For example:
```
lvcreate -T -n pool0 -L 4G myvg1
```

You also need to install the CRDs and the controller for volume snapshots. Please follow [the official document](https://github.com/kubernetes-csi/external-snapshotter#usage) to install them.

### Set up a Device Class

Change your lvmd settings to use the thin pool you've created. For example, if you are using the Helm charts, modify your values.yaml as follows:
```yaml
lvmd:
  deviceClasses:
    # ...
    # Other device classes are here.
    # ...
    - name: "thin"
      volume-group: "myvg1"
      type: thin
      thin-pool:
        name: "pool0"
        overprovision-ratio: 5.0
```

### Set up a Storage Class

Create a storage class for the DeviceClass for the thin pool. For example, if you are using the Helm charts, modify your values.yaml as follows:
```yaml
storageClasses:
  # ...
  # Other storage classes are here.
  # ...
  - name: topolvm-provisioner-thin
    storageClass:
      fsType: xfs
      isDefaultClass: false
      volumeBindingMode: WaitForFirstConsumer
      allowVolumeExpansion: true
      additionalParameters:
        '{{ include "topolvm.pluginName" . }}/device-class': "thin"
```

### Deploy TopoLVM

Deploy TopoLVM with the settings you updated above. See also the [Getting Started](https://github.com/topolvm/topolvm/blob/main/docs/getting-started.md) guide.

Run the following command to deploy `my-pvc` and `my-pod`, which use `topolvm-provisioner-thin`.

```sh
kubectl apply -f - <<EOF
kind: PersistentVolumeClaim
apiVersion: v1
metadata:
  name: my-pvc
spec:
  accessModes:
  - ReadWriteOnce
  resources:
    requests:
      storage: 1Gi
  storageClassName: topolvm-provisioner-thin
---
apiVersion: v1
kind: Pod
metadata:
  name: my-pod
spec:
  containers:
  - name: pause
    image: ubuntu:22.04
    command:
    - bash
    - -c
    - |
      sleep infinity
    volumeMounts:
    - mountPath: /data
      name: volume
  volumes:
  - name: volume
    persistentVolumeClaim:
      claimName: my-pvc
EOF
```

Write some data to the volume:
```sh
$ kubectl exec -it my-pod -- bash
root@my-pod:/# echo hello > /data/world
root@my-pod:/# ls /data/world
/data/world
root@my-pod:/# cat /data/world
hello
```

### Take a Snapshot

Before taking snapshots, you need to prepare `VolumeSnapshotClass` as follows:

```sh
kubectl apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: topolvm-provisioner-thin
driver: topolvm.io
deletionPolicy: Delete
EOF
```

Then run the following command to take a snapshot:

```sh
kubectl apply -f - <<EOF
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: my-snapshot
spec:
  volumeSnapshotClassName: topolvm-provisioner-thin
  source:
    persistentVolumeClaimName: my-pvc
EOF
```

### Restore a PV from the Snapshot

Run the following command to restore a PV from the snapshot taken above:

```sh
kubectl apply -f - <<EOF
kind: PersistentVolumeClaim
apiVersion: v1
metadata:
  name: my-pvc2
spec:
  accessModes:
  - ReadWriteOnce
  resources:
    requests:
      storage: 1Gi
  storageClassName: topolvm-provisioner-thin
  dataSourceRef:
    name: my-snapshot
    kind: VolumeSnapshot
    apiGroup: snapshot.storage.k8s.io
---
apiVersion: v1
kind: Pod
metadata:
  name: my-pod2
spec:
  containers:
  - name: pause
    image: ubuntu:22.04
    command:
    - bash
    - -c
    - |
      sleep infinity
    volumeMounts:
    - mountPath: /data
      name: volume
  volumes:
  - name: volume
    persistentVolumeClaim:
      claimName: my-pvc2
EOF
```

And check the content of the volume:
```sh
$ kubectl exec -it my-pod2 -- cat /data/world
hello
```

## PVC Annotation-based Clone from a Pre-provisioned Snapshot

Besides the standard CSI `dataSourceRef`/`VolumeContentSource` flows shown above, TopoLVM offers a
lightweight clone shortcut triggered entirely by a PersistentVolumeClaim annotation. This fits
"golden image" distribution use cases where one fixed, pre-seeded data volume needs to be cloned out
to many PVCs without creating a `VolumeSnapshot` object per consumer.

### Prerequisites

As with snapshots generally, the StorageClass must reference a **thin** device-class (see
[*Set up a Device Class*](#set-up-a-device-class)). Thick device-classes cannot serve as origins.

### Step 1 — Prepare the golden logical volume on each candidate node

Create the underlying LVM logical volume once on *every* node that may host pods consuming this
golden image. Its name is free-form (`golden-store-v1` here); it lives in the VG/thin-pool behind the
device-class your StorageClass points at and does **not** need to map to any Kubernetes
`LogicalVolume`, `PersistentVolume` or `VolumeSnapshot` resource.

```sh
for n in worker-a worker-b worker-c; do
    ssh "$n" sudo lvcreate -T myvg1/pool0 -n golden-store-v1 -V 4G
done
# seed some initial contents into golden-store-v1 however suits your workflow
```

### Step 2 — Request a cloned PVC via annotation

```yaml
kind: PersistentVolumeClaim
apiVersion: v1
metadata:
  name: cloned-pvc
  annotations:
    miaoda.io/golden-source: golden-store-v1
spec:
  accessModes:
  - ReadWriteOnce
  resources:
    requests:
      storage: 4Gi
  storageClassName: topolvm-provisioner-thin
---
apiVersion: v1
kind: Pod
metadata:
  name: cloned-pod
spec:
  containers:
  - name: app
    image: ubuntu:22.04
    command: ["sleep", "infinity"]
    volumeMounts:
    - mountPath: /data
      name: vol
  volumes:
  - name: vol
    persistentVolumeClaim:
      claimName: cloned-pvc
```

### What happens underneath

1. Because the PVC declares no `spec.dataSourceRef`, csi-provisioner issues `CreateVolume` with a nil
   `VolumeContentSource`.
2. With `--extra-create-metadata` enabled on csi-provisioner, the request carries
   `csi.storage.k8s.io/pvc/{namespace,name}` parameters identifying the originating PVC. TopoLVM fetches
   that PVC, reads its `miaoda.io/golden-source` annotation, and builds the `LogicalVolume` CRD with
   `.spec.lvmSourceVolume=<annotation-value>` and `accessType="rw"` instead of looking up another CR.
3. topolvm-node reconciles such a CR by skipping K8s-resource resolution entirely and asking lvmd to create
   a writable thin-snapshot whose origin is the bare LVM LV named verbatim in `lvmSourceVolume`.
4. The bound PV exposes whatever data had been written into the golden LV.

After mount, confirm the seeded payload reached the clone:

```sh
$ kubectl exec -it cloned-pod -- ls /data
<contents seeded into golden-store-v1>
```

### Enabling extra-create-metadata

The bundled Helm chart turns this on by default through `.Values.controller.enableExtraCreateMetadata`,
which renders `- --extra-create-metadata` into the controller pod's csi-provisioner container args. If you
deploy the sidecar manifest yourself, you must pass `--extra-create-metadata=true` explicitly; otherwise the
driver never learns the PVC identity and the annotation silently falls back to ordinary provisioning.

### Limitations

* **Thin-only**: thick device-classes reject snapshot-origin creation (lvmd returns Unimplemented).
* **Node locality**: clones execute against an LV physically present on the scheduled node, so the same-named
  golden LV must exist across every node eligible for the chosen storage class / topology segment. If the
  scheduler lands the pod on a node missing that LV, provisioning fails and surfaces via `LogicalVolume.status`;
  retry proceeds normally. No built-in affinity redirects scheduling toward golden-bearing nodes today.
* **No client-side size guard**: unlike the `dataSourceRef` restore path, the origin size isn't checked up front
  because the origin has no associated CR. Set `requests.storage` sensibly; lvmd rejects unworkable sizes.
* **Mutual exclusion**: when both a CSI `VolumeContentSource` and the annotation could apply, the standard
  content-source flow takes precedence and the annotation is ignored.

## See Also

- [The proposal of the functionality](https://github.com/topolvm/topolvm/blob/main/docs/proposals/thin-snapshots-restore.md)
- Issue [#827](https://github.com/topolvm/topolvm/issues/827)
