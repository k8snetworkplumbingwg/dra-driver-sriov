package nri

import (
	"context"
	"errors"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/containerd/nri/pkg/stub"
	resourceapi "k8s.io/api/resource/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

type fakeMetadataUpdater struct {
	callCount   int
	requestName string
	devices     []kubeletplugin.Device
	err         error
}

func (f *fakeMetadataUpdater) UpdateRequestMetadata(
	_ context.Context,
	_, _ string,
	_ k8stypes.UID,
	requestName string,
	devices []kubeletplugin.Device,
) error {
	f.callCount++
	f.requestName = requestName
	f.devices = devices
	return f.err
}

// fakeStub stands in for the NRI stub; only Start and Stop are called. Like
// the real stub, Stop may be called more than once.
type fakeStub struct {
	stub.Stub
	startErr error
	stopped  chan struct{}
	stopOnce sync.Once
}

func (f *fakeStub) Start(context.Context) error { return f.startErr }
func (f *fakeStub) Stop()                       { f.stopOnce.Do(func() { close(f.stopped) }) }

var _ = Describe("NRI Plugin Start and Stop", func() {
	newPlugin := func(startErr error) (*Plugin, *fakeStub) {
		s := &fakeStub{startErr: startErr, stopped: make(chan struct{})}
		_, store := newHookStore()
		DeferCleanup(store.Close)
		return &Plugin{
			stub:      s,
			k8sClient: flags.ClientSets{Interface: k8sfake.NewSimpleClientset()},
			reserved:  &reservedHooks{store: store, podOperationLocks: store.PodOperationLocks()},
		}, s
	}
	publisherRunning := func(plugin *Plugin) bool {
		plugin.workerMu.Lock()
		defer plugin.workerMu.Unlock()
		return plugin.workersDone != nil
	}

	It("starts the publisher after the stub and stops the stub before the publisher", func() {
		plugin, s := newPlugin(nil)
		Expect(plugin.Start(context.Background())).To(Succeed())
		Expect(publisherRunning(plugin)).To(BeTrue())

		plugin.Stop()
		Expect(s.stopped).To(BeClosed())
		Expect(publisherRunning(plugin)).To(BeFalse())
	})

	It("does not start the publisher when the stub fails to start", func() {
		plugin, _ := newPlugin(errors.New("no runtime"))
		Expect(plugin.Start(context.Background())).To(HaveOccurred())
		Expect(publisherRunning(plugin)).To(BeFalse())
	})

})
var _ = Describe("NRI metadata updates", func() {
	It("updates request metadata when enabled", func() {
		pciAddress := "0000:08:00.1"
		ifName := "vfnet0"
		updater := &fakeMetadataUpdater{}
		plugin := &Plugin{
			enableDeviceMetadata: true,
			metadataUpdater:      updater,
		}

		prepared := &types.PreparedDevice{
			Device: drapbv1.Device{
				RequestNames: []string{"request-a"},
				PoolName:     "pool-a",
				DeviceName:   "dev-a",
				CdiDeviceIds: []string{"cdi-a"},
			},
			IfName: ifName,
			DeviceAttributes: map[string]resourceapi.DeviceAttribute{
				consts.AttributePciAddress: {
					StringValue: &pciAddress,
				},
				consts.AttributeInterfaceName: {
					StringValue: &ifName,
				},
			},
		}
		prepared.NetworkDeviceData = &resourceapi.NetworkDeviceData{
			InterfaceName: "net1",
			IPs:           []string{"10.10.0.10/24"},
		}
		networkDataList := types.PreparedDevices{prepared}
		err := plugin.updateRequestMetadataBeforeSandboxStart(context.Background(), networkDataList)
		Expect(err).NotTo(HaveOccurred())
		Expect(updater.callCount).To(Equal(1))
		Expect(updater.requestName).To(Equal("request-a"))
		Expect(updater.devices).To(HaveLen(1))
		Expect(updater.devices[0].Metadata).NotTo(BeNil())
		Expect(updater.devices[0].Metadata.NetworkData).To(Equal(prepared.NetworkDeviceData))
		Expect(updater.devices[0].Metadata.Attributes).To(HaveKey(consts.AttributePciAddress))
		Expect(updater.devices[0].Metadata.Attributes).To(HaveKey(consts.AttributeInterfaceName))
	})

	It("updates each request once with all devices", func() {
		pciAddressA := "0000:08:00.1"
		pciAddressB := "0000:08:00.2"
		ifNameA := "vfnet0"
		ifNameB := "vfnet1"
		updater := &fakeMetadataUpdater{}
		plugin := &Plugin{
			enableDeviceMetadata: true,
			metadataUpdater:      updater,
		}
		deviceA := &types.PreparedDevice{
			ClaimNamespacedName: kubeletplugin.NamespacedObject{
				NamespacedName: k8stypes.NamespacedName{
					Namespace: "default",
					Name:      "claim-a",
				},
				UID: k8stypes.UID("claim-a-uid"),
			},
			Device: drapbv1.Device{
				RequestNames: []string{"request-a"},
				PoolName:     "pool-a",
				DeviceName:   "dev-a",
				CdiDeviceIds: []string{"cdi-a"},
			},
			IfName: ifNameA,
			DeviceAttributes: map[string]resourceapi.DeviceAttribute{
				consts.AttributePciAddress:    {StringValue: &pciAddressA},
				consts.AttributeInterfaceName: {StringValue: &ifNameA},
			},
			NetworkDeviceData: &resourceapi.NetworkDeviceData{InterfaceName: "net1"},
		}
		deviceB := &types.PreparedDevice{
			ClaimNamespacedName: kubeletplugin.NamespacedObject{
				NamespacedName: k8stypes.NamespacedName{
					Namespace: "default",
					Name:      "claim-a",
				},
				UID: k8stypes.UID("claim-a-uid"),
			},
			Device: drapbv1.Device{
				RequestNames: []string{"request-a"},
				PoolName:     "pool-a",
				DeviceName:   "dev-b",
				CdiDeviceIds: []string{"cdi-b"},
			},
			IfName: ifNameB,
			DeviceAttributes: map[string]resourceapi.DeviceAttribute{
				consts.AttributePciAddress:    {StringValue: &pciAddressB},
				consts.AttributeInterfaceName: {StringValue: &ifNameB},
			},
			NetworkDeviceData: &resourceapi.NetworkDeviceData{InterfaceName: "net2"},
		}
		dataList := types.PreparedDevices{deviceA, deviceB}

		err := plugin.updateRequestMetadataBeforeSandboxStart(context.Background(), dataList)
		Expect(err).NotTo(HaveOccurred())

		Expect(updater.callCount).To(Equal(1))
		Expect(updater.devices).To(HaveLen(2))
	})
})
