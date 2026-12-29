/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"cel.dev/cel-go/cel"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/dranet/pkg/apis"
	"sigs.k8s.io/dranet/pkg/inventory"
	"sigs.k8s.io/dranet/pkg/metrics"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	"sigs.k8s.io/dranet/internal/nlwrap"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	v1core "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/klog/v2"
	registerapi "k8s.io/kubelet/pkg/apis/pluginregistration/v1"
	"k8s.io/utils/clock"
)

const (
	// maxAttempts indicates the number of times the driver will try to recover itself before failing
	maxAttempts = 5

	// The driver waits before each new connection of the NRI plugin. The wait
	// starts at nriInitialBackoff and doubles up to nriMaxBackoff.
	nriInitialBackoff = time.Second
	nriMaxBackoff     = 16 * time.Second

	// startPollInterval is the time between two checks of a condition in Start.
	startPollInterval = 100 * time.Millisecond
)

// startTimeout is the time that Start gives to the first connection of the NRI
// plugin and to the registration of the DRA plugin in the kubelet, together.
// It is a variable so that the tests can use a shorter time.
//
// A start takes less than 2s on a kind node: the NRI plugin connects in
// milliseconds, and the plugin manager of the kubelet reconciles one time each
// second. The timeout is longer for two reasons:
//   - When the runtime does not serve the NRI socket, runNRI stops the driver
//     after 15s (maxAttempts failures with waits of 1s, 2s, 4s and 8s) with
//     an error that shows the cause. The timeout must not end the start
//     before that.
//   - The NRI stub has no time limit when it waits for the runtime to
//     configure the plugin. Only this timeout ends that wait.
//
// It must also stay below the time that the startup probe of the DaemonSet
// gives to the container: 70s (failureThreshold 14 x periodSeconds 5). The
// difference is for the setup before Start, which includes the discovery of
// the cloud provider.
var startTimeout = 30 * time.Second

// This interface is our internal contract for the behavior we need from a *kubeletplugin.Helper, created specifically so we can fake it in tests.
type pluginHelper interface {
	PublishResources(context.Context, resourceslice.DriverResources) error
	Stop()
	RegistrationStatus() *registerapi.RegistrationStatus
}

// This interface is our internal contract for the behavior we need from a *inventory.DB, created specifically so we can fake it in tests.
type inventoryDB interface {
	Run(context.Context) error
	GetResources(context.Context) <-chan []resourceapi.Device
	GetDevice(deviceName string) (resourceapi.Device, bool)
	GetNetInterfaceName(string) (string, error)
	IsIBOnlyDevice(deviceName string) bool
	GetRDMADeviceName(deviceName string) (string, error)
	GetDeviceConfig(deviceName string) (*apis.NetworkConfig, bool)
	RequestRescan()
	GetProfileConfig(deviceName string, claim *resourceapi.ResourceClaim, config *apis.NetworkConfig) (*apis.NetworkConfig, error)
	ReleaseProfileConfig(deviceName string, claimUID types.UID, config *apis.NetworkConfig) error
}

// WithFilter
func WithFilter(filter cel.Program) Option {
	return func(o *NetworkDriver) {
		o.celProgram = filter
	}
}

// WithInventory sets the inventory database for the driver.
func WithInventory(db inventoryDB) Option {
	return func(o *NetworkDriver) {
		o.netdb = db
	}
}

// WithKubeletRootDir sets the kubelet data directory (its --root-dir). The
// driver's registration socket lives under <dir>/plugins_registry and its
// dra.sock under <dir>/plugins. Set this when the kubelet runs with a
// non-default --root-dir.
func WithKubeletRootDir(dir string) Option {
	return func(o *NetworkDriver) {
		o.kubeletRootDir = dir
	}
}

// WithRDMACounterReader sets the RDMA sysfs counter reader used to snapshot
// baselines when the RDMAMetrics feature gate is enabled.
func WithRDMACounterReader(reader metrics.CounterReader) Option {
	return func(o *NetworkDriver) {
		o.rdmaCounterReader = reader
	}
}

// WithRDMAPFCReader sets the ethtool PFC pause duration reader used to snapshot
// baselines when the RDMAMetrics feature gate is enabled. Sharing one instance
// with the workload metrics collector preserves cached stat layouts and
// unsupported-NIC probes across PrepareResourceClaims and scrapes.
func WithRDMAPFCReader(reader metrics.PFCReader) Option {
	return func(o *NetworkDriver) {
		o.rdmaPFCReader = reader
	}
}

type NetworkDriver struct {
	draPlugin     pluginHelper
	driverName    string
	eventRecorder record.EventRecorder
	nodeName      string
	nriPlugin     stub.Stub
	kubeClient    kubernetes.Interface

	// contains the host interfaces
	netdb      inventoryDB
	celProgram cel.Program

	// Cache the rdma shared mode state
	rdmaSharedMode    bool
	podConfigStore    *PodConfigStore
	rdmaCounterReader metrics.CounterReader
	rdmaPFCReader     metrics.PFCReader
	sysfsRoot         string

	// republishCh carries the requests to PublishResources to publish again
	// from the last inventory. See requestRepublish.
	republishCh chan struct{}

	// kubeletRootDir is the kubelet data directory (its --root-dir). Set when the
	// kubelet runs with a non-default --root-dir.
	kubeletRootDir string

	clock clock.WithTicker // Injectable clock for testing

	// draRegistered is true from the registration of the DRA plugin in the
	// kubelet until Stop.
	draRegistered atomic.Bool
	// nriConnected is true while the NRI plugin has a connection to the
	// container runtime. Only runNRI changes it.
	nriConnected atomic.Bool
}

// RDMASharedMode reports whether the kernel RDMA subsystem is operating in
// shared network namespace mode.
func (np *NetworkDriver) RDMASharedMode() bool {
	return np.rdmaSharedMode
}

type Option func(*NetworkDriver)

// New returns a driver that is not started. The caller can use CheckDRA and
// CheckNRI before Start.
func New(driverName string, kubeClient kubernetes.Interface, nodeName string, podConfigStore *PodConfigStore, opts ...Option) *NetworkDriver {
	registerMetrics()

	rdmaNetnsMode, err := nlwrap.RdmaSystemGetNetnsMode()
	if err != nil {
		klog.Infof("failed to determine the RDMA subsystem's network namespace mode, assume shared mode: %v", err)
		rdmaNetnsMode = apis.RdmaNetnsModeShared
	} else {
		klog.Infof("RDMA subsystem in mode: %s", rdmaNetnsMode)
	}

	eventBroadcaster := record.NewBroadcaster()
	eventBroadcaster.StartStructuredLogging(0)
	eventBroadcaster.StartRecordingToSink(&v1core.EventSinkImpl{Interface: kubeClient.CoreV1().Events("")})
	eventRecorder := eventBroadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: driverName, Host: nodeName})

	plugin := &NetworkDriver{
		driverName:     driverName,
		nodeName:       nodeName,
		kubeClient:     kubeClient,
		rdmaSharedMode: rdmaNetnsMode == apis.RdmaNetnsModeShared,
		clock:          clock.RealClock{},
		eventRecorder:  eventRecorder,
		podConfigStore: podConfigStore,
		republishCh:    make(chan struct{}, 1),
	}

	for _, o := range opts {
		o(plugin)
	}

	return plugin
}

// Start starts the NRI plugin, the DRA plugin, the inventory and the
// publication of the resources. It returns an error if the NRI plugin is not
// connected and the DRA plugin is not registered before startTimeout.
func (np *NetworkDriver) Start(ctx context.Context) error {
	// register the NRI plugin
	nriOpts := []stub.Option{
		stub.WithPluginName(np.driverName),
		stub.WithPluginIdx("00"),
		// https://github.com/containerd/nri/pull/329
		// Fail the pod or container request if the plugin times out or
		// loses its connection, and keep the plugin registered on timeout.
		// Otherwise the runtime proceeds without the plugin and the pod
		// starts without the network interfaces it requested.
		stub.WithFailurePolicy(&api.FailurePolicy{
			FailRequest:   true,
			KeepConnected: true,
		}),
		// https://github.com/containerd/nri/pull/173
		// Otherwise it silently exits the program
		stub.WithOnClose(func() {
			nriPluginDisconnectsTotal.Inc()
			klog.Infof("%s NRI plugin closed", np.driverName)
		}),
	}
	if np.nriPlugin == nil {
		stub, err := stub.New(np, nriOpts...)
		if err != nil {
			return fmt.Errorf("failed to create plugin stub: %v", err)
		}
		np.nriPlugin = stub
	}

	go func() {
		if err := np.runNRI(ctx); err != nil {
			klog.Fatalf("%v", err)
		}
	}()

	// The two waits below share one timeout. See startTimeout.
	startCtx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	// Connect the NRI plugin before the DRA plugin starts. When the DRA plugin
	// is registered, the kubelet can create the sandbox of a pod without a new
	// NodePrepareResources call, if the claims of the pod are already
	// prepared. The runtime must have the NRI plugin at that time, or the pod
	// starts without its network interfaces.
	err := wait.PollUntilContextCancel(startCtx, startPollInterval, true, func(context.Context) (bool, error) {
		return np.nriConnected.Load(), nil
	})
	if err != nil {
		return fmt.Errorf("NRI plugin is not connected: %w", err)
	}

	driverPluginPath := filepath.Join(np.kubeletRootDir, "plugins", np.driverName)
	err = os.MkdirAll(driverPluginPath, 0750)
	if err != nil {
		return fmt.Errorf("failed to create plugin path %s: %v", driverPluginPath, err)
	}

	// Derive the registration and plugin data directories from the kubelet root
	// dir so they are correct when the kubelet uses a non-default --root-dir. At
	// the default this matches the kubeletplugin defaults, so existing deployments
	// are unaffected.
	kubeletOpts := []kubeletplugin.Option{
		kubeletplugin.DriverName(np.driverName),
		kubeletplugin.NodeName(np.nodeName),
		kubeletplugin.KubeClient(np.kubeClient),
		kubeletplugin.RegistrarDirectoryPath(filepath.Join(np.kubeletRootDir, "plugins_registry")),
		kubeletplugin.PluginDataDirectoryPath(driverPluginPath),
		kubeletplugin.HealthService(false),
	}
	d, err := kubeletplugin.Start(ctx, np, kubeletOpts...)
	if err != nil {
		return fmt.Errorf("start kubelet plugin: %w", err)
	}
	np.draPlugin = d
	err = wait.PollUntilContextCancel(startCtx, startPollInterval, true, func(context.Context) (bool, error) {
		status := np.draPlugin.RegistrationStatus()
		if status == nil {
			return false, nil
		}
		return status.PluginRegistered, nil
	})
	if err != nil {
		return fmt.Errorf("DRA plugin is not registered with kubelet: %w", err)
	}
	np.draRegistered.Store(true)

	// register the host network interfaces
	if np.netdb == nil {
		np.netdb = inventory.New()
	}
	go func() {
		for i := 0; i < maxAttempts; i++ {
			err = np.netdb.Run(ctx)
			if err != nil {
				klog.Infof("Network Device DB failed with error %v", err)
			}
			select {
			case <-ctx.Done():
				return
			default:
				netdbReconnectAttemptsTotal.Inc()
				klog.Infof("Restarting Network Device DB %d out of %d", i+1, maxAttempts)
			}
		}
		klog.Fatalf("Network Device DB failed for %d times to be restarted", maxAttempts)
	}()

	// publish available resources
	go np.PublishResources(ctx)

	return nil
}

// runNRI keeps the NRI plugin connected to the container runtime until ctx is
// done. It waits before each new connection. It returns an error after
// maxAttempts failures in sequence, and then the caller must exit: the stub of
// containerd/nri v0.12.5 cannot connect again after a failed registration.
func (np *NetworkDriver) runNRI(ctx context.Context) error {
	failures := 0
	backoff := nriInitialBackoff
	for {
		err := np.nriPlugin.Start(ctx)
		if err == nil {
			np.nriConnected.Store(true)
			// Wait returns when the connection closes.
			np.nriPlugin.Wait()
			np.nriConnected.Store(false)
			failures, backoff = 0, nriInitialBackoff
		} else {
			failures++
			klog.Infof("NRI plugin failed with error %v", err)
		}
		if ctx.Err() != nil {
			return nil
		}
		if failures >= maxAttempts {
			return fmt.Errorf("NRI plugin failed for %d times to be restarted: %w", maxAttempts, err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-np.clock.After(backoff):
		}
		backoff = min(backoff*2, nriMaxBackoff)
		nriPluginReconnectAttemptsTotal.Inc()
		klog.Infof("Restarting NRI plugin, %d failures in sequence out of %d", failures, maxAttempts)
	}
}

// CheckDRA returns an error if the DRA plugin is not registered in the kubelet.
func (np *NetworkDriver) CheckDRA() error {
	if !np.draRegistered.Load() {
		return errors.New("DRA plugin is not registered with kubelet")
	}
	return nil
}

// CheckNRI returns an error if the NRI plugin has no connection to the
// container runtime.
func (np *NetworkDriver) CheckNRI() error {
	if !np.nriConnected.Load() {
		return errors.New("NRI plugin is not connected to the container runtime")
	}
	return nil
}

// Stop handles the graceful termination of the Network Driver by coordinating
// the shutdown of its DRA and NRI plugin components.
//
// The shutdown follows a specific sequence to prevent workload pods from starting
// without their required devices during driver restarts or upgrades:
//
//  1. First, it shuts down the DRA plugin. This stops the driver from accepting
//     new resource claims and from preparing new pods.
//  2. Next, it enters a wait-loop to ensure that all pods currently in the
//     process of being prepared have a chance to hit their NRI hooks and finish
//     initialization.
//     - It tracks the most recent NRI activity for each prepared pod.
//     - It waits for a grace period (e.g., 10s) after the last activity for any
//     pod, ensuring subsequent containers in the same pod (like sidecars or
//     main app containers) also have a chance to be processed.
//     - The loop has a fallback timeout (e.g., 5m) to prevent the driver from
//     hanging indefinitely. However, in practice, the Kubernetes
//     terminationGracePeriodSeconds of the driver's own Pod (defaulting to
//     30s) will likely kill the driver before this fallback timeout is
//     reached.
//  3. Finally, it cancels the top-level context and stops the NRI plugin stub.
func (np *NetworkDriver) Stop(ctxCancel context.CancelFunc) {
	klog.Info("Stopping driver...")

	// Step 1: Halt the DRA plugin.
	// This stops the driver from handling new NodePrepareResources requests,
	// stabilizing the set of pods that require NRI processing.
	np.draRegistered.Store(false)
	np.draPlugin.Stop()

	// Step 2: Wait for prepared pods to finish NRI initialization.
	gracePeriod := 10 * time.Second
	pollInterval := 5 * time.Second
	fallbackTimeout := 5 * time.Minute
	ticker := np.clock.NewTicker(pollInterval)
	defer ticker.Stop()

	// defaultPreviousActivity is used as a baseline for pods that have been
	// prepared but haven't recorded any NRI activity yet.
	defaultPreviousActivity := np.clock.Now()

	for {
		done := func() bool {
			// Check if we've exceeded the absolute maximum time we're willing to wait.
			if np.clock.Since(defaultPreviousActivity) >= fallbackTimeout {
				klog.Warningf("Fallback timeout of %v reached. Proceeding with shutdown despite pending pods.", fallbackTimeout)
				return true
			}

			// Get the current set of prepared pods and their latest NRI activity timestamps.
			activities := np.podConfigStore.GetPodNRIActivities()
			pendingCount := len(activities)
			if pendingCount == 0 {
				klog.Info("No pods with allocated devices found on this node. Proceeding with shutdown.")
				return true
			}

			// waitingForGrace tracks pods that are still considered "active" in the NRI phase.
			// A pod is considered active if:
			//  1. It recently triggered an NRI hook (within the gracePeriod).
			//  2. It was prepared but hasn't triggered an NRI hook yet (using
			//     defaultPreviousActivity).
			// We wait for this grace period after each hook to ensure
			// subsequent containers in the same pod (like sidecars or the main
			// app container) also have a chance to be processed before we shut
			// down the NRI plugin.
			waitingForGrace := 0
			for _, previousActivity := range activities {
				if previousActivity.IsZero() {
					previousActivity = defaultPreviousActivity
				}
				if np.clock.Since(previousActivity) < gracePeriod {
					waitingForGrace++
				}
			}

			// If no pods have had recent activity (or are still waiting for their first hook),
			// we assume all in-flight pod initializations are complete.
			if waitingForGrace == 0 {
				klog.Info("All prepared pods have passed the grace period. Proceeding with shutdown.")
				return true
			}

			klog.Infof("Waiting for %d prepared pods to finish NRI initialization: %d still in grace period...", pendingCount, waitingForGrace)
			return false
		}()

		if done {
			break
		}

		<-ticker.C()
	}

	// Step 3: Cancel context and stop NRI Plugin.
	// Canceling the top-level context should be sufficient to stop the nriPlugin
	// background tasks, but we also explicitly close it below.
	ctxCancel()

	np.nriPlugin.Stop()

	klog.Info("Driver stopped.")
}
