package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/huggingface/hf-buckets-csi-driver/pkg/driver"
	"github.com/huggingface/hf-buckets-csi-driver/pkg/webhook"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlwebhook "sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func main() {
	var (
		mode = flag.String("mode", "node", "Run mode: 'node' (CSI driver) or 'webhook' (sidecar injector)")

		// Node mode flags
		endpoint         = flag.String("endpoint", "unix:///var/lib/kubelet/plugins/hf.csi.huggingface.co/csi.sock", "CSI endpoint")
		nodeID           = flag.String("node-id", "", "Node ID")
		cacheDir         = flag.String("cache-dir", driver.DefaultCacheBase, "Base directory for volume caches")
		mountImage       = flag.String("mount-image", "", "Container image for mount pods (required in node mode)")
		mountPullPolicy  = flag.String("mount-pull-policy", "IfNotPresent", "Image pull policy for mount pods")
		mountPullSecrets = flag.String("mount-pull-secrets", "", "Comma-separated image pull secret names for mount pods")
		mountServiceAcct = flag.String("mount-service-account", "hf-csi-driver", "Service account for mount pods")
		mountHostNetwork = flag.Bool("mount-host-network", true, "Enable hostNetwork on mount pods")
		mountReadyWait   = flag.Duration("mount-ready-timeout", driver.DefaultMountReadyTimeout, "How long NodePublishVolume waits for the mount pod's FUSE mount to appear before returning (pod is kept for the next retry)")
		namespace        = flag.String("namespace", "kube-system", "Namespace for mount pods")
		kubeletRoot      = flag.String("kubelet-root", "/var/lib/kubelet", "Kubelet root dir; scanned by the vol_data.json reconciler")
		fuseSweepEnabled = flag.Bool("fuse-sweep-enabled", true, "Periodically abort orphaned FUSE connections whose daemon is gone (requires hostPID)")
		fuseSweepIntvl   = flag.Duration("fuse-sweep-interval", driver.DefaultFuseSweepInterval, "Interval for the orphaned FUSE connection sweep")
		startupTaintKey  = flag.String("startup-taint-key", "", "Node taint key to remove once the driver is registered with kubelet (empty disables)")

		// Shared by both modes: defaults for the hf-mount container (mount pod
		// or injected sidecar) when the volume sets no memoryRequest.
		defaultMemReq   = flag.String("default-memory-request", driver.DefaultMountMemoryRequest.String(), "Default memory request for the hf-mount container of writable volumes")
		defaultMemReqRO = flag.String("default-memory-request-read-only", driver.DefaultMountMemoryRequestReadOnly.String(), "Default memory request for the hf-mount container of read-only volumes (including all repo sources)")

		// Webhook mode flags
		webhookPort      = flag.Int("webhook-port", 22030, "Webhook server port")
		webhookCertDir   = flag.String("webhook-cert-dir", "/etc/tls-certs", "Directory containing TLS cert and key")
		sidecarImage     = flag.String("sidecar-image", "", "Container image for the sidecar mounter (required in webhook mode)")
		sidecarLogFormat = flag.String("sidecar-log-format", "", "Optional RUST_LOG_FORMAT value for the sidecar mounter")
		sidecarMetrics   = flag.Int("sidecar-metrics-port", 0, "Port the sidecar mounter serves its Prometheus cache metrics on (0 disables). The sidecar image must support --metrics-addr")

		showVersion = flag.Bool("version", false, "Print version and exit")
	)

	klog.InitFlags(nil)
	flag.Parse()

	if *showVersion {
		fmt.Printf("hf-csi-driver %s\n", driver.Version)
		os.Exit(0)
	}

	if err := driver.SetDefaultMemoryRequests(*defaultMemReq, *defaultMemReqRO); err != nil {
		klog.Fatal(err)
	}

	switch *mode {
	case "node":
		runNode(*endpoint, *nodeID, *cacheDir, *mountImage, *mountPullPolicy, *mountPullSecrets, *mountServiceAcct, *namespace, *mountHostNetwork, *mountReadyWait, *kubeletRoot, *fuseSweepEnabled, *fuseSweepIntvl, *startupTaintKey)
	case "webhook":
		runWebhook(*webhookPort, *webhookCertDir, *sidecarImage, *sidecarLogFormat, *sidecarMetrics)
	default:
		klog.Fatalf("Unknown mode %q (must be 'node' or 'webhook')", *mode)
	}
}

func runNode(endpoint, nodeID, cacheDir, mountImage, mountPullPolicy, mountPullSecrets, mountServiceAcct, namespace string, mountHostNetwork bool, mountReadyTimeout time.Duration, kubeletRoot string, fuseSweepEnabled bool, fuseSweepInterval time.Duration, startupTaintKey string) {
	if nodeID == "" {
		hostname, err := os.Hostname()
		if err != nil {
			klog.Fatalf("Failed to get hostname: %v", err)
		}
		nodeID = hostname
	}

	if mountImage == "" {
		klog.Fatal("--mount-image is required")
	}

	config, err := rest.InClusterConfig()
	if err != nil {
		klog.Fatalf("Failed to get in-cluster config: %v", err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Fatalf("Failed to create Kubernetes client: %v", err)
	}
	dynClient, err := dynamic.NewForConfig(config)
	if err != nil {
		klog.Fatalf("Failed to create dynamic Kubernetes client: %v", err)
	}

	var pullSecrets []corev1.LocalObjectReference
	if mountPullSecrets != "" {
		for _, name := range strings.Split(mountPullSecrets, ",") {
			name = strings.TrimSpace(name)
			if name != "" {
				pullSecrets = append(pullSecrets, corev1.LocalObjectReference{Name: name})
			}
		}
	}

	mounter := driver.NewPodMounter(client, dynClient, namespace, nodeID, mountImage, corev1.PullPolicy(mountPullPolicy), pullSecrets, mountServiceAcct, cacheDir, mountHostNetwork, mountReadyTimeout)
	drv := driver.NewDriver(endpoint, nodeID, cacheDir, mounter)

	// Reconcile stuck CSI volume dirs (missing vol_data.json) left by pods
	// deleted mid-init, which otherwise wedge kubelet's UnmountVolume forever.
	// Ownership is verified against live pod specs (our CSI driver only).
	reconcilerStop := make(chan struct{})
	ownedLister := driver.NewNodeOwnedVolumeLister(client, nodeID)
	go driver.StartVolDataReconciler(kubeletRoot, nodeID, driver.DefaultVolDataReconcileInterval, ownedLister, reconcilerStop)

	// Sweep for orphaned FUSE connections (daemon zombie/gone, no NodeUnpublish
	// in flight) and abort them, so a wedged mount cannot strand unrelated pods
	// on the node via a node-wide sync(2) blocking on the dead superblock.
	sweeperStop := make(chan struct{})
	if fuseSweepEnabled {
		go driver.StartFuseSweeper(fuseSweepInterval, sweeperStop)
	}

	// Lift the node's startup taint once kubelet lists us in its CSINode, i.e. once a
	// NodePublishVolume on this node can actually reach the driver.
	taintCtx, cancelTaint := context.WithCancel(context.Background())
	if startupTaintKey != "" {
		go func() {
			if err := driver.RemoveStartupTaint(taintCtx, client, nodeID, startupTaintKey); err != nil {
				klog.Warningf("Startup taint removal aborted: %v", err)
			}
		}()
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		klog.Infof("Received signal %v, shutting down", sig)
		cancelTaint()
		close(reconcilerStop)
		close(sweeperStop)
		drv.Stop()
	}()

	if err := drv.Run(); err != nil {
		if err == grpc.ErrServerStopped {
			klog.Info("gRPC server stopped")
		} else {
			klog.Fatalf("Failed to run driver: %v", err)
		}
	}
}

func runWebhook(port int, certDir, sidecarImage, sidecarLogFormat string, sidecarMetricsPort int) {
	if sidecarImage == "" {
		klog.Fatal("--sidecar-image is required in webhook mode")
	}
	if sidecarMetricsPort < 0 || sidecarMetricsPort > 65535 {
		klog.Fatalf("--sidecar-metrics-port must be between 0 and 65535, got %d", sidecarMetricsPort)
	}

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: ":22031",
		WebhookServer: ctrlwebhook.NewServer(ctrlwebhook.Options{
			Port:    port,
			CertDir: certDir,
		}),
	})
	if err != nil {
		klog.Fatalf("Failed to create manager: %v", err)
	}

	if err := mgr.AddReadyzCheck("readyz", func(_ *http.Request) error { return nil }); err != nil {
		klog.Fatalf("Failed to add readyz check: %v", err)
	}

	config := webhook.Config{SidecarImage: sidecarImage, SidecarLogFormat: sidecarLogFormat, SidecarMetricsPort: sidecarMetricsPort}
	decoder := admission.NewDecoder(scheme)
	injector := webhook.NewInjector(config, mgr.GetAPIReader(), decoder)

	hookServer := mgr.GetWebhookServer()
	hookServer.Register("/inject", &ctrlwebhook.Admission{Handler: injector})

	klog.Infof("Starting webhook server on port %d", port)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		klog.Fatalf("Webhook server failed: %v", err)
	}
}
