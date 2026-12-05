package devicestate

import (
	"context"
	"encoding/json"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"

	nettypes "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mock_host "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

type deviceInfoCleanCall struct {
	resourceName string
	deviceID     string
}

type deviceInfoSaveCall struct {
	resourceName string
	deviceID     string
	devInfo      *nettypes.DeviceInfo
}

type fakeDeviceInfoUtils struct {
	existing   *nettypes.DeviceInfo
	cleanCalls []deviceInfoCleanCall
	saveCalls  []deviceInfoSaveCall
	cleanErrs  []error
	saveErrs   []error
	cleanErr   error
	saveErr    error
}

func (f *fakeDeviceInfoUtils) LoadDeviceInfoFromDP(resourceName, deviceID string) (*nettypes.DeviceInfo, error) {
	return f.existing, nil
}

// CleanDeviceInfoForDP records cleanup calls for assertions.
func (f *fakeDeviceInfoUtils) CleanDeviceInfoForDP(resourceName, deviceID string) error {
	f.cleanCalls = append(f.cleanCalls, deviceInfoCleanCall{resourceName: resourceName, deviceID: deviceID})
	if len(f.cleanErrs) > 0 {
		nextErr := f.cleanErrs[0]
		f.cleanErrs = f.cleanErrs[1:]
		return nextErr
	}
	return f.cleanErr
}

// SaveDeviceInfoForDP records save calls for assertions.
func (f *fakeDeviceInfoUtils) SaveDeviceInfoForDP(resourceName, deviceID string, devInfo *nettypes.DeviceInfo) error {
	f.saveCalls = append(f.saveCalls, deviceInfoSaveCall{resourceName: resourceName, deviceID: deviceID, devInfo: devInfo})
	if len(f.saveErrs) > 0 {
		nextErr := f.saveErrs[0]
		f.saveErrs = f.saveErrs[1:]
		return nextErr
	}
	return f.saveErr
}

var _ = Describe("DeviceInfo compatibility", Serial, func() {
	var (
		mockCtrl    *gomock.Controller
		mockHost    *mock_host.MockInterface
		origHelpers host.Interface
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockHost = mock_host.NewMockInterface(mockCtrl)
		origHelpers = host.GetHelpers()
		host.Helpers = mockHost
	})

	AfterEach(func() {
		host.Helpers = origHelpers
		mockCtrl.Finish()
	})

	It("keeps matching device-info in place and restores the saved RDMA name when missing", func() {
		vf := &drasriovtypes.PreparedDevice{PciAddress: "0000:01:00.1", MultusResourceName: "intel.com/sriov", MultusDeviceID: "vf", ReservedRDMADevice: new("mlx5_0")}
		files := &fakeDeviceInfoUtils{existing: &nettypes.DeviceInfo{Type: nettypes.DeviceInfoTypePCI, Version: nettypes.DeviceInfoVersion, Pci: &nettypes.PciDevice{PciAddress: vf.PciAddress, RdmaDevice: "mlx5_0"}}}
		manager := &Manager{deviceInfoStore: files}
		Expect(manager.saveDeviceInfoForPreparedDevice(vf)).To(Succeed())
		Expect(files.cleanCalls).To(BeEmpty())
		Expect(files.saveCalls).To(BeEmpty())
		files.existing = nil
		Expect(manager.saveDeviceInfoForPreparedDevice(vf)).To(Succeed())
		Expect(files.saveCalls).To(HaveLen(1))
		Expect(files.saveCalls[0].devInfo.Pci.RdmaDevice).To(Equal("mlx5_0"))
	})

	It("saves PCI device-info without RDMA details when no RDMA devices are present", func() {
		fakeUtils := &fakeDeviceInfoUtils{}
		manager := &Manager{deviceInfoStore: fakeUtils}
		preparedDevice := &drasriovtypes.PreparedDevice{
			Device: drapbv1.Device{
				DeviceName: "0000-01-00-1",
			},
			PciAddress:         "0000:01:00.1",
			MultusResourceName: "intel.com/sriov",
			MultusDeviceID:     "0000:01:00.1",
		}

		mockHost.EXPECT().GetRDMADevicesForPCI("0000:01:00.1").Return([]string{})

		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{preparedDevice})
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeUtils.cleanCalls).To(HaveLen(1))
		Expect(fakeUtils.saveCalls).To(HaveLen(1))
		Expect(fakeUtils.saveCalls[0].resourceName).To(Equal("intel.com/sriov"))
		Expect(fakeUtils.saveCalls[0].deviceID).To(Equal("0000:01:00.1"))
		Expect(fakeUtils.saveCalls[0].devInfo.Type).To(Equal(nettypes.DeviceInfoTypePCI))
		Expect(fakeUtils.saveCalls[0].devInfo.Version).To(Equal(nettypes.DeviceInfoVersion))
		Expect(fakeUtils.saveCalls[0].devInfo.Pci).NotTo(BeNil())
		Expect(fakeUtils.saveCalls[0].devInfo.Pci.PciAddress).To(Equal("0000:01:00.1"))
		Expect(fakeUtils.saveCalls[0].devInfo.Pci.RdmaDevice).To(BeEmpty())
	})

	It("saves RDMA device list in sriov-device-plugin-compatible format", func() {
		fakeUtils := &fakeDeviceInfoUtils{}
		manager := &Manager{deviceInfoStore: fakeUtils}
		preparedDevice := &drasriovtypes.PreparedDevice{
			Device: drapbv1.Device{
				DeviceName: "0000-01-00-2",
			},
			PciAddress:         "0000:01:00.2",
			MultusResourceName: "intel.com/sriov",
			MultusDeviceID:     "0000:01:00.2",
		}

		mockHost.EXPECT().GetRDMADevicesForPCI("0000:01:00.2").Return([]string{"mlx5_0", "mlx5_1"})

		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{preparedDevice})
		Expect(err).NotTo(HaveOccurred())

		Expect(fakeUtils.saveCalls).To(HaveLen(1))
		Expect(fakeUtils.saveCalls[0].devInfo.Pci.RdmaDevice).To(Equal("mlx5_0,mlx5_1"))
	})

	It("serializes device-info using the expected network-status schema", func() {
		fakeUtils := &fakeDeviceInfoUtils{}
		manager := &Manager{deviceInfoStore: fakeUtils}
		preparedDevice := &drasriovtypes.PreparedDevice{
			Device: drapbv1.Device{
				DeviceName: "0000-01-00-6",
			},
			PciAddress:         "0000:01:00.6",
			MultusResourceName: "intel.com/sriov",
			MultusDeviceID:     "0000:01:00.6",
		}

		mockHost.EXPECT().GetRDMADevicesForPCI("0000:01:00.6").Return([]string{"mlx5_2"})

		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{preparedDevice})
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeUtils.saveCalls).To(HaveLen(1))

		raw, err := json.Marshal(fakeUtils.saveCalls[0].devInfo)
		Expect(err).NotTo(HaveOccurred())

		var payload map[string]interface{}
		err = json.Unmarshal(raw, &payload)
		Expect(err).NotTo(HaveOccurred())
		Expect(payload["type"]).To(Equal("pci"))
		Expect(payload["version"]).To(Equal("1.1.0"))

		pciPayload, ok := payload["pci"].(map[string]interface{})
		Expect(ok).To(BeTrue())
		Expect(pciPayload["pci-address"]).To(Equal("0000:01:00.6"))
		Expect(pciPayload["rdma-device"]).To(Equal("mlx5_2"))
	})

	It("skips writing device-info when Multus resourceName is missing", func() {
		fakeUtils := &fakeDeviceInfoUtils{}
		manager := &Manager{deviceInfoStore: fakeUtils}
		preparedDevice := &drasriovtypes.PreparedDevice{
			Device: drapbv1.Device{
				DeviceName: "0000-01-00-3",
			},
			PciAddress:     "0000:01:00.3",
			MultusDeviceID: "0000:01:00.3",
		}

		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{preparedDevice})
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeUtils.cleanCalls).To(BeEmpty())
		Expect(fakeUtils.saveCalls).To(BeEmpty())
	})

	It("skips writing device-info when Multus deviceID is missing", func() {
		fakeUtils := &fakeDeviceInfoUtils{}
		manager := &Manager{deviceInfoStore: fakeUtils}
		preparedDevice := &drasriovtypes.PreparedDevice{
			Device: drapbv1.Device{
				DeviceName: "0000-01-00-3",
			},
			PciAddress:         "0000:01:00.3",
			MultusResourceName: "intel.com/sriov",
		}

		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{preparedDevice})
		Expect(err).NotTo(HaveOccurred())
		Expect(fakeUtils.cleanCalls).To(BeEmpty())
		Expect(fakeUtils.saveCalls).To(BeEmpty())
	})

	It("returns aggregated errors for invalid prepared device entries", func() {
		fakeUtils := &fakeDeviceInfoUtils{}
		manager := &Manager{deviceInfoStore: fakeUtils}
		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{
			nil,
			&drasriovtypes.PreparedDevice{
				Device: drapbv1.Device{
					DeviceName: "0000-01-00-b",
				},
				PciAddress:         "",
				MultusResourceName: "intel.com/sriov",
				MultusDeviceID:     "0000:01:00.b",
			},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("prepared device is nil"))
		Expect(err.Error()).To(ContainSubstring("PCI address is empty"))
	})

	It("returns error when DP device-info cleanup fails before save", func() {
		fakeUtils := &fakeDeviceInfoUtils{cleanErr: fmt.Errorf("clean failed")}
		manager := &Manager{deviceInfoStore: fakeUtils}
		preparedDevice := &drasriovtypes.PreparedDevice{
			Device: drapbv1.Device{
				DeviceName: "0000-01-00-c",
			},
			PciAddress:         "0000:01:00.c",
			MultusResourceName: "intel.com/sriov",
			MultusDeviceID:     "0000:01:00.c",
		}

		mockHost.EXPECT().GetRDMADevicesForPCI("0000:01:00.c").Return([]string{})

		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{preparedDevice})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("clean stale device-info"))
		Expect(fakeUtils.cleanCalls).To(HaveLen(1))
		Expect(fakeUtils.saveCalls).To(BeEmpty())
	})

	It("returns error when DP device-info save fails", func() {
		fakeUtils := &fakeDeviceInfoUtils{saveErr: fmt.Errorf("save failed")}
		manager := &Manager{deviceInfoStore: fakeUtils}
		preparedDevice := &drasriovtypes.PreparedDevice{
			Device: drapbv1.Device{
				DeviceName: "0000-01-00-d",
			},
			PciAddress:         "0000:01:00.d",
			MultusResourceName: "intel.com/sriov",
			MultusDeviceID:     "0000:01:00.d",
		}

		mockHost.EXPECT().GetRDMADevicesForPCI("0000:01:00.d").Return([]string{})

		err := manager.syncDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{preparedDevice})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("save device-info"))
		Expect(fakeUtils.cleanCalls).To(HaveLen(1))
		Expect(fakeUtils.saveCalls).To(HaveLen(1))
	})

	It("returns aggregated errors when cleanup gets invalid entries and cleanup failures", func() {
		fakeUtils := &fakeDeviceInfoUtils{cleanErr: fmt.Errorf("clean failed")}
		manager := &Manager{
			deviceInfoStore:   fakeUtils,
			configurationMode: string(consts.ConfigurationModeMultus),
		}

		err := manager.cleanDeviceInfoFilesForPreparedDevices(context.Background(), drasriovtypes.PreparedDevices{
			nil,
			&drasriovtypes.PreparedDevice{
				Device: drapbv1.Device{
					DeviceName: "0000-01-00-e",
				},
				MultusResourceName: "intel.com/sriov",
				MultusDeviceID:     "0000:01:00.e",
			},
		})

		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("prepared device is nil"))
		Expect(err.Error()).To(ContainSubstring("failed to clean device-info"))
	})
})
