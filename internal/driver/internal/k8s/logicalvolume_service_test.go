package k8s

import (
	"context"
	"testing"

	"github.com/topolvm/topolvm"
	topolvmv1 "github.com/topolvm/topolvm/api/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newService constructs a LogicalVolumeService backed purely by a controller-runtime fake client.
// Because the test lives in-package it can wire otherwise-private service fields directly,
// sidestepping manager/envtest machinery.
func newService(initObjs ...client.Object) *LogicalVolumeService {
	sc := runtime.NewScheme()
	utilruntime.Must(topolvmv1.AddToScheme(sc))
	utilruntime.Must(corev1.AddToScheme(sc))
	utilruntime.Must(clientgoscheme.AddToScheme(sc))

	cl := fake.NewClientBuilder().
		WithScheme(sc).
		WithObjects(initObjs...).
		Build()

	return &LogicalVolumeService{
		writer:       cl,
		getter:       newRetryMissingGetter(cl, cl),
		volumeGetter: &volumeGetter{cacheReader: cl, apiReader: cl},
	}
}

func annotatedPVC(namespace, name, golden string) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
	if golden != "" {
		pvc.Annotations = map[string]string{topolvm.GoldenSourceKey: golden}
	}
	return pvc
}

// Seeds carry a ready status.volumeID/currentSize so that an existing-and-compatible retry does NOT
// stall forever inside waitForVolumeProvisioning waiting for node-side reconciliation this harness
// deliberately omits.
func seedRawCloneLV(name, nodeName, deviceClass, lvmSource string, bytes int64) *topolvmv1.LogicalVolume {
	return &topolvmv1.LogicalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: topolvmv1.LogicalVolumeSpec{
			Name:            name,
			NodeName:        nodeName,
			DeviceClass:     deviceClass,
			Size:            *apiresource.NewQuantity(bytes, apiresource.BinarySI),
			LVMSourceVolume: lvmSource,
			AccessType:      "rw",
		},
		Status: topolvmv1.LogicalVolumeStatus{
			VolumeID:    name,
			CurrentSize: apiresource.NewQuantity(bytes, apiresource.BinarySI),
		},
	}
}

const rawSize int64 = 4 << 30 // 4GiB

// When neither PVC coordinate is supplied (e.g. --extra-create-metadata disabled),
// resolution silently yields ("",nil) so callers fall back to standard provisioning.
func Test_ResolveLVMSourceVolume_missingParameters_returnsEmpty(t *testing.T) {
	svc := newService()
	got, err := svc.ResolveLVMSourceVolume(context.Background(), "", "")
	if err != nil || got != "" {
		t.Fatalf("expected ('',nil), got (%q,%v)", got, err)
	}
}

func Test_ResolveLVMSourceVolume_annotationAbsent_returnsEmpty(t *testing.T) {
	svc := newService(annotatedPVC("default", "my-pvc", ""))
	got, err := svc.ResolveLVMSourceVolume(context.Background(), "default", "my-pvc")
	if err != nil || got != "" {
		t.Fatalf("annotation-free PVC must yield ('',nil), got (%q,%v)", got, err)
	}
}

func Test_ResolveLVMSourceVolume_annotationPresent_returnsValue(t *testing.T) {
	svc := newService(annotatedPVC("default", "my-pvc", "golden-store-v1"))
	got, err := svc.ResolveLVMSourceVolume(context.Background(), "default", "my-pvc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "golden-store-v1" {
		t.Fatalf("unexpected golden value %q", got)
	}
}

// A referenced-but-missing PVC surfaces as a hard error instead of silent fallback, letting the CSI
// layer surface misconfiguration/races rather than provisioning an unrelated volume.
func Test_ResolveLVMSourceVolume_pvcMissing_propagatesError(t *testing.T) {
	svc := newService()
	if _, err := svc.ResolveLVMSourceVolume(context.Background(), "default", "ghost"); err == nil {
		t.Fatal("expected error looking up a non-existent PVC")
	}
}

// A request carrying lvmSource builds a LogicalVolume whose spec.lvmSourceVolume/accessType match an
// identically-shaped pre-existing CR, so reissuing the same provision succeeds idempotently (no
// AlreadyExists conflict) — proving the raw-clone branch populates spec consistently without needing
// live node-side reconciliation in this harness.
func Test_CreateVolume_lvmSourceBranch_isIdempotentWhenCompatible(t *testing.T) {
	const (
		name        = "vol-a"
		node        = "worker-x"
		deviceClass = "thin"
		lvm         = "golden-store-v1"
	)
	svc := newService(seedRawCloneLV(name, node, deviceClass, lvm, rawSize))

	lv, err := svc.CreateVolume(context.Background(), node, deviceClass, "", name, "", lvm, rawSize)
	if err != nil {
		t.Fatalf("compatible reissue must succeed, got %v", err)
	}
	if lv == nil || lv.Spec.LVMSourceVolume != lvm || lv.Spec.AccessType != "rw" || lv.Spec.Source != "" {
		t.Fatalf("raw-clone branch produced unexpected LV: %+v", lv)
	}
}

// Changing either lvmSourceVolume or requested size makes the rebuilt spec diverge from the seeded CR,
// surfacing AlreadyExists — confirming IsCompatibleWith gates on these dimensions for the raw path too.
func Test_CreateVolume_lvmSourceBranch_conflictsOnDivergentShape(t *testing.T) {
	cases := []struct {
		name          string
		callLvmSource string
		callSize      int64
	}{
		{"different-lvm-source", "other-golden", rawSize},
		{"different-size", "golden-store-v1", rawSize << 1},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			svc := newService(seedRawCloneLV("vol-b", "worker-y", "thin", "golden-store-v1", rawSize))
			_, err := svc.CreateVolume(
				context.Background(), "worker-y", "thin", "",
				"vol-b", "", tc.callLvmSource, tc.callSize,
			)
			if err == nil {
				t.Fatalf("expected AlreadyExists for %q, got nil", tc.name)
			}
			if status.Code(err) != codes.AlreadyExists {
				t.Fatalf("expected codes.AlreadyExists for %q, got %v", tc.name, err)
			}
		})
	}
}

// Mirrors the legacy dataSourceRef-backed clone branch: setting sourceName (with empty lvmSource)
// keeps producing a compatible restore-style snapshot LV rather than colliding with a raw-clone seed.
func Test_CreateVolume_sourceNameBranch_isIdempotentWhenCompatible(t *testing.T) {
	const (
		name   = "vol-c"
		source = "snapcontent-abcd"
		size   = rawSize
	)
	seed := &topolvmv1.LogicalVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: topolvmv1.LogicalVolumeSpec{
			Name:        name,
			NodeName:    "node-z",
			DeviceClass: "thin",
			Size:        *apiresource.NewQuantity(size, apiresource.BinarySI),
			Source:      source,
			AccessType:  "rw",
		},
		Status: topolvmv1.LogicalVolumeStatus{
			VolumeID:    name,
			CurrentSize: apiresource.NewQuantity(size, apiresource.BinarySI),
		},
	}
	svc := newService(seed)

	if _, err := svc.CreateVolume(
		context.Background(), "node-z", "thin", "",
		name, source /*lvmSource=*/, "", size,
	); err != nil {
		t.Fatalf("compatible clone reissue must succeed, got %v", err)
	}

	// Mixing modes — supplying both a legacy sourceName AND an lvmSource — must differ from the pure-clone
	// seed shape and therefore collide, guarding the mutually-exclusive contract enforced by IsCompatibleWith.
	if _, err := svc.CreateVolume(
		context.Background(), "node-z", "thin", "",
		name, source, "stray-golden", size,
	); err == nil || status.Code(err) != codes.AlreadyExists {
		t.Fatalf("mixed-mode reissue must conflict, got %v", err)
	}
}
