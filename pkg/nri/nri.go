package nri

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// Plugin represents a NRI plugin catching RunPodSandbox and StopPodSandbox events to
// call CNI ADD/DEL based on ResourceClaim attached to pods.
type Plugin struct {
	reserved             *reservedHooks
	stub                 stub.Stub
	k8sClient            flags.ClientSets
	enableDeviceMetadata bool
	metadataUpdater      types.MetadataUpdater
	workerMu             sync.Mutex
	cancelWorkers        context.CancelFunc
	workersDone          chan struct{}
}

func registerPlugin(config *types.Config, p *Plugin) (*Plugin, error) {
	p.k8sClient = config.K8sClient
	p.enableDeviceMetadata = config.Flags.EnableDeviceMetadata
	var err error
	// register the NRI plugin
	nriOpts := []stub.Option{
		// https://github.com/containerd/nri/pull/173
		// Otherwise it silently exits the program
		stub.WithOnClose(func() {
			klog.Infof("%s NRI plugin closed canceling context", consts.DriverName)
			config.CancelMainCtx(fmt.Errorf("NRI plugin closed"))
		}),
	}

	p.stub, err = stub.New(p, nriOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create plugin stub: %w", err)
	}

	return p, nil
}

// Start starts the NRI plugin.
func (p *Plugin) Start(ctx context.Context) error {
	logger := klog.FromContext(ctx).WithName("NRI Start")
	logger.Info("Starting NRI plugin")
	// The worker reads saved CNI results at startup and uses the client to
	// publish their network status to Kubernetes ResourceClaims.
	if p.k8sClient.Interface == nil {
		return errors.New("publishing saved ResourceClaim network status requires a Kubernetes client")
	}
	err := p.stub.Start(ctx)
	if err != nil {
		logger.Error(err, "Failed to start NRI plugin")
		return fmt.Errorf("failed to start NRI plugin: %w", err)
	}

	p.startWorkers(ctx)
	return nil
}

// Stop stops the stub and waits for both background workers.
func (p *Plugin) Stop() {
	p.stub.Stop()
	p.stopWorkers()
}

// startWorkers runs status publication and orphan cleanup until shutdown.
func (p *Plugin) startWorkers(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	p.workerMu.Lock()
	p.cancelWorkers, p.workersDone = cancel, done
	p.workerMu.Unlock()

	go func() {
		defer close(done)
		var workers sync.WaitGroup
		workers.Go(func() { p.reserved.runOrphanRetries(ctx) })
		p.reserved.store.RunStatusPublisher(ctx, p.k8sClient.ResourceV1())
		workers.Wait()
	}()
}

// stopWorkers waits for both workers to exit, including on concurrent calls.
func (p *Plugin) stopWorkers() {
	p.workerMu.Lock()
	defer p.workerMu.Unlock()
	if p.cancelWorkers == nil {
		return
	}
	p.cancelWorkers()
	<-p.workersDone
	p.cancelWorkers, p.workersDone = nil, nil
	klog.V(2).Info("NRI background workers stopped")
}

// RunPodSandbox runs the CNI ADD operation for each device in the devices list.
func (p *Plugin) RunPodSandbox(ctx context.Context, pod *api.PodSandbox) error {
	logger := klog.FromContext(ctx).WithName("NRI RunPodSandbox")
	logger.Info("RunPodSandbox", "pod.UID", pod.Uid, "pod.Name", pod.Name, "pod.Namespace", pod.Namespace)
	return p.runReservedSandbox(ctx, pod)
}

// StopPodSandbox runs the CNI DEL operation for each device in the devices list.
func (p *Plugin) StopPodSandbox(ctx context.Context, pod *api.PodSandbox) error {
	logger := klog.FromContext(ctx).WithName("NRI StopPodSandbox")
	logger.Info("StopPodSandbox", "pod.UID", pod.Uid, "pod.Name", pod.Name, "pod.Namespace", pod.Namespace)
	return p.reserved.stopSandbox(ctx, pod)
}

// updateRequestMetadataBeforeSandboxStart refreshes kubelet plugin request metadata
// for all prepared devices in the pod before RunPodSandbox returns. It is a
// best-effort no-op when metadata is disabled or no updater is configured, and
// de-duplicates per (claim, request) updates within the same sandbox start.
func (p *Plugin) updateRequestMetadataBeforeSandboxStart(
	ctx context.Context,
	devices types.PreparedDevices,
) error {
	logger := klog.FromContext(ctx).WithName("updateRequestMetadataBeforeSandboxStart")
	if !p.enableDeviceMetadata || p.metadataUpdater == nil {
		logger.V(2).Info("Skipping request metadata update before sandbox start", "metadataEnabled", p.enableDeviceMetadata, "hasMetadataUpdater", p.metadataUpdater != nil)
		return nil
	}

	updates := p.buildRequestMetadataUpdates(ctx, devices)
	logger.Info("Updating request metadata before sandbox start", "requestUpdateCount", len(updates))
	if len(updates) == 0 {
		logger.V(2).Info("No request metadata updates generated before sandbox start")
		return nil
	}
	for key, update := range updates {
		logger.V(2).Info("Applying request metadata update", "claimNamespace", key.claimNamespace, "claimName", key.claimName, "requestName", key.requestName, "deviceCount", len(update.devices))
		if err := p.updateDeviceMetadata(ctx, key, update); err != nil {
			return err
		}
	}

	return nil
}

type requestMetadataKey struct {
	claimNamespace string
	claimName      string
	requestName    string
}

type requestMetadataUpdate struct {
	claimUID k8stypes.UID
	devices  []kubeletplugin.Device
}

// updateDeviceMetadata updates kubelet plugin metadata for all request names
// grouped under one (claim, request) key. It skips work when metadata is
// disabled, no updater is configured, or no devices are associated with the key.
func (p *Plugin) updateDeviceMetadata(
	ctx context.Context,
	key requestMetadataKey,
	update requestMetadataUpdate,
) error {
	logger := klog.FromContext(ctx).WithName("updateDeviceMetadata")
	if !p.enableDeviceMetadata || p.metadataUpdater == nil {
		logger.V(2).Info("Skipping request metadata update", "metadataEnabled", p.enableDeviceMetadata, "hasMetadataUpdater", p.metadataUpdater != nil, "claimNamespace", key.claimNamespace, "claimName", key.claimName, "requestName", key.requestName)
		return nil
	}
	if len(update.devices) == 0 {
		logger.V(2).Info("Skipping request metadata update with no devices", "claimNamespace", key.claimNamespace, "claimName", key.claimName, "requestName", key.requestName)
		return nil
	}
	if err := p.metadataUpdater.UpdateRequestMetadata(
		ctx,
		key.claimNamespace,
		key.claimName,
		update.claimUID,
		key.requestName,
		update.devices,
	); err != nil {
		logger.Error(err, "Failed to update request metadata", "claimNamespace", key.claimNamespace, "claimName", key.claimName, "requestName", key.requestName, "deviceCount", len(update.devices))
		return fmt.Errorf("update request metadata for %s failed: %w", key.requestName, err)
	}
	logger.V(2).Info("Updated request metadata", "claimNamespace", key.claimNamespace, "claimName", key.claimName, "requestName", key.requestName, "deviceCount", len(update.devices))
	return nil
}

func (p *Plugin) buildRequestMetadataUpdates(
	ctx context.Context,
	devices types.PreparedDevices,
) map[requestMetadataKey]requestMetadataUpdate {
	logger := klog.FromContext(ctx).WithName("buildRequestMetadataUpdates")
	updates := make(map[requestMetadataKey]requestMetadataUpdate)
	for _, item := range devices {
		if item == nil {
			logger.V(2).Info("Skipping nil device while building metadata updates")
			continue
		}
		if len(item.Device.GetRequestNames()) == 0 {
			logger.V(2).Info("Skipping metadata update item with no request names", "claimNamespace", item.ClaimNamespacedName.Namespace, "claimName", item.ClaimNamespacedName.Name, "deviceName", item.Device.DeviceName)
			continue
		}

		device := item.ToKubeletPluginDevice()
		claim := item.ClaimNamespacedName
		for _, requestName := range item.Device.GetRequestNames() {
			key := requestMetadataKey{
				claimNamespace: claim.Namespace,
				claimName:      claim.Name,
				requestName:    requestName,
			}
			update := updates[key]
			if update.devices == nil {
				update.devices = make([]kubeletplugin.Device, 0, 1)
			}
			if claim.UID != "" || update.claimUID == "" {
				update.claimUID = claim.UID
			}
			update.devices = append(update.devices, device)
			updates[key] = update
		}
	}
	logger.V(2).Info("Built request metadata updates", "requestUpdateCount", len(updates))
	return updates
}
