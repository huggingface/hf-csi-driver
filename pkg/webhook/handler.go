// Package webhook implements a mutating admission webhook that injects
// hf-mount sidecar containers into pods that use HF CSI volumes.
package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/huggingface/hf-buckets-csi-driver/pkg/driver"
)

const (
	// CSIDriverName is the CSI driver name to detect in pod volumes.
	CSIDriverName = "hf.csi.huggingface.co"

	// SidecarContainerName is the name of the injected sidecar container.
	SidecarContainerName = "hf-mount"

	// TmpVolumeName is the emptyDir volume used for fd-passing communication.
	TmpVolumeName = "hf-csi-tmp"

	// TmpVolumeMountPath is the mount path of the tmp volume inside the sidecar.
	TmpVolumeMountPath = "/hf-csi-tmp"

	// SidecarMetricsPortName names the sidecar's metrics port (15 characters at most).
	SidecarMetricsPortName = "hfmount-metrics"

	// volumeAttrMountMode opts a volume out of sidecar injection when set to
	// "mountpod". Must stay in sync with pkg/driver: volumeCtxMountMode.
	volumeAttrMountMode  = "mountMode"
	volumeAttrLogFormat  = "logFormat"
	volumeAttrSourceType = "sourceType"
	// volumeAttrMountFlags carries comma-separated hf-mount flags for inline
	// volumes. Must stay in sync with pkg/driver: volumeCtxMountFlags.
	volumeAttrMountFlags = "mountFlags"
	mountModeMountPod    = "mountpod"
)

// mergeMaxResources combines another per-volume hint into dst by taking, per
// field, the larger of the two quantities. The sidecar is a single container
// shared by every HF CSI volume in the pod, so conflicting per-volume hints
// cannot both be honoured; picking the max is order-independent and biases
// toward the most generous hint, which is safe for a shared FUSE process.
func mergeMaxResources(dst *driver.MountResources, other driver.MountResources) {
	dst.MemoryLimit = maxQuantity(dst.MemoryLimit, other.MemoryLimit)
	dst.MemoryRequest = maxQuantity(dst.MemoryRequest, other.MemoryRequest)
	dst.CPULimit = maxQuantity(dst.CPULimit, other.CPULimit)
	dst.CPURequest = maxQuantity(dst.CPURequest, other.CPURequest)
}

// maxQuantity returns the larger of a and b, treating nil as "not set".
func maxQuantity(a, b *resource.Quantity) *resource.Quantity {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case a.Cmp(*b) < 0:
		return b
	default:
		return a
	}
}

// Config holds the webhook configuration.
type Config struct {
	// SidecarImage is the container image for the sidecar mounter.
	SidecarImage string

	// SidecarLogFormat is the optional RUST_LOG_FORMAT value for the sidecar mounter.
	SidecarLogFormat string

	// SidecarMetricsPort is the port the sidecar serves its Prometheus cache
	// metrics on. 0 disables them.
	SidecarMetricsPort int
}

// Injector is a mutating admission webhook handler that injects the hf-mount
// sidecar into pods that reference HF CSI volumes.
type Injector struct {
	Config  Config
	client  client.Reader
	decoder admission.Decoder
}

// NewInjector creates a new sidecar injector webhook handler.
func NewInjector(config Config, client client.Reader, decoder admission.Decoder) *Injector {
	return &Injector{Config: config, client: client, decoder: decoder}
}

// Handle processes admission requests and injects the sidecar if needed.
func (i *Injector) Handle(ctx context.Context, req admission.Request) admission.Response {
	pod := &corev1.Pod{}
	if err := i.decoder.Decode(req, pod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	// Only process CREATE operations.
	if req.Operation != "CREATE" {
		return admission.Allowed("not a create")
	}

	// Count HF CSI volumes (inline or PV-backed) and collect sidecar hints
	// from their volumeAttributes.
	volumeCount, resources, sidecarLogFormat, allReadOnly := i.scanHFCSIVolumes(ctx, pod, req.Namespace)
	if volumeCount == 0 {
		return admission.Allowed("no HF CSI volumes")
	}

	// Check if sidecar is already injected (idempotency).
	if hasSidecar(pod) {
		return admission.Allowed("sidecar already injected")
	}

	klog.Infof("Injecting sidecar into pod %s/%s", req.Namespace, pod.GenerateName)

	// Inject the sidecar container and shared volume.
	config := i.Config
	if config.SidecarLogFormat == "" {
		config.SidecarLogFormat = sidecarLogFormat
	}
	injectSidecar(pod, config, volumeCount, resources, allReadOnly)

	marshaledPod, err := json.Marshal(pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}

	return admission.PatchResponseFromRaw(req.Object.Raw, marshaledPod)
}

// scanHFCSIVolumes returns the number of HF CSI volumes in the pod that
// require sidecar injection (inline ephemeral or PV-backed via PVC), plus
// sidecar hints collected from their volumeAttributes and whether every such
// volume is read-only (repos are structurally read-only). Volumes explicitly
// opted out via mountMode=mountpod are skipped.
func (i *Injector) scanHFCSIVolumes(ctx context.Context, pod *corev1.Pod, namespace string) (int, driver.MountResources, string, bool) {
	count := 0
	var resources driver.MountResources
	var logFormat string
	allReadOnly := true
	for _, vol := range pod.Spec.Volumes {
		switch {
		case vol.CSI != nil && vol.CSI.Driver == CSIDriverName:
			attrs := vol.CSI.VolumeAttributes
			if attrs[volumeAttrMountMode] == mountModeMountPod {
				continue
			}
			count++
			if !volumeIsReadOnly(vol.CSI.ReadOnly, attrs) {
				allReadOnly = false
			}
			mergeMaxResources(&resources, driver.ParseMountResources(attrs))
			if logFormat == "" {
				logFormat = attrs[volumeAttrLogFormat]
			}
		case vol.PersistentVolumeClaim != nil:
			if pv := i.resolvePVFromPVC(ctx, vol.PersistentVolumeClaim.ClaimName, namespace); pv != nil {
				attrs := pv.Spec.CSI.VolumeAttributes
				if attrs[volumeAttrMountMode] == mountModeMountPod {
					continue
				}
				count++
				ro := vol.PersistentVolumeClaim.ReadOnly || pv.Spec.CSI.ReadOnly || pvMountOptionsReadOnly(pv)
				if !volumeIsReadOnly(&ro, attrs) {
					allReadOnly = false
				}
				mergeMaxResources(&resources, driver.ParseMountResources(attrs))
				if logFormat == "" {
					logFormat = attrs[volumeAttrLogFormat]
				}
			}
		}
	}
	return count, resources, logFormat, allReadOnly
}

// volumeIsReadOnly reports whether an HF CSI volume can never write: either
// explicitly read-only, mounted with the read-only hf-mount flag, or backed
// by a repo source (always read-only).
func volumeIsReadOnly(readOnly *bool, attrs map[string]string) bool {
	if readOnly != nil && *readOnly {
		return true
	}
	if attrs[volumeAttrSourceType] == "repo" {
		return true
	}
	for _, flag := range strings.Split(attrs[volumeAttrMountFlags], ",") {
		if strings.TrimSpace(flag) == "read-only" {
			return true
		}
	}
	return false
}

// pvMountOptionsReadOnly reports whether the PV's mountOptions force the
// mount read-only. The driver passes each option to hf-mount as "--<option>",
// so "read-only" is the only spelling that yields a read-only mount.
func pvMountOptionsReadOnly(pv *corev1.PersistentVolume) bool {
	for _, opt := range pv.Spec.MountOptions {
		if opt == "read-only" {
			return true
		}
	}
	return false
}

// resolvePVFromPVC returns the PV backing the given PVC if (and only if) it
// uses the HF CSI driver, otherwise nil.
func (i *Injector) resolvePVFromPVC(ctx context.Context, pvcName, namespace string) *corev1.PersistentVolume {
	pvc := &corev1.PersistentVolumeClaim{}
	if err := i.client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: pvcName}, pvc); err != nil {
		klog.V(4).Infof("Webhook: cannot resolve PVC %s/%s: %v", namespace, pvcName, err)
		return nil
	}
	pvName := pvc.Spec.VolumeName
	if pvName == "" {
		return nil
	}
	pv := &corev1.PersistentVolume{}
	if err := i.client.Get(ctx, client.ObjectKey{Name: pvName}, pv); err != nil {
		klog.V(4).Infof("Webhook: cannot resolve PV %s: %v", pvName, err)
		return nil
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != CSIDriverName {
		return nil
	}
	return pv
}

// hasSidecar returns true if the sidecar is already injected.
func hasSidecar(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == SidecarContainerName {
			return true
		}
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == SidecarContainerName {
			return true
		}
	}
	return false
}
