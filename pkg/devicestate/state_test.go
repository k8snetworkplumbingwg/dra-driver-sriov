package devicestate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	netattdefv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mock_host "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

func newTestManagerWithK8sClient(objects ...crclient.Object) *Manager {
	scheme := runtime.NewScheme()
	_ = netattdefv1.AddToScheme(scheme)

	crClient := crfake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		Build()

	return &Manager{
		k8sClient: flags.ClientSets{
			Interface: k8sfake.NewSimpleClientset(),
			Client:    crClient,
		},
	}
}

type fakePrepareTransactionStore struct {
	pending map[k8stypes.UID]drasriovtypes.PreparedDevices
}

func (f *fakePrepareTransactionStore) BeginPrepare(claimID k8stypes.UID, preparedDevice *drasriovtypes.PreparedDevice) error {
	f.pending[claimID] = append(f.pending[claimID], preparedDevice)
	return nil
}

func (f *fakePrepareTransactionStore) AbortPendingPrepareDevice(claimID k8stypes.UID, pciAddress string) error {
	pending := f.pending[claimID]
	remaining := drasriovtypes.PreparedDevices{}
	for _, preparedDevice := range pending {
		if preparedDevice == nil || preparedDevice.PciAddress != pciAddress {
			remaining = append(remaining, preparedDevice)
		}
	}
	if len(remaining) == 0 {
		delete(f.pending, claimID)
	} else {
		f.pending[claimID] = remaining
	}
	return nil
}

func (f *fakePrepareTransactionStore) AbortPendingPrepare(claimID k8stypes.UID) error {
	delete(f.pending, claimID)
	return nil
}

func (f *fakePrepareTransactionStore) PendingPrepares() map[k8stypes.UID]drasriovtypes.PreparedDevices {
	return f.pending
}

var _ = Describe("Manager", Serial, func() {
	var (
		mockCtrl    *gomock.Controller
		mockHost    *mock_host.MockInterface
		origHelpers host.Interface
	)

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockHost = mock_host.NewMockInterface(mockCtrl)
		// Save original helpers and replace with mock
		_ = host.GetHelpers()
		origHelpers = host.Helpers
		host.Helpers = mockHost
	})

	AfterEach(func() {
		// Restore original helpers
		host.Helpers = origHelpers
		mockCtrl.Finish()
	})

	Context("GetAllocatableDevices", func() {
		It("should return allocatable devices", func() {
			devices := drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{Name: "device1"},
				"device2": resourceapi.Device{Name: "device2"},
			}

			m := &Manager{
				allocatable: devices,
			}

			result := m.GetAllocatableDevices()
			Expect(result).To(HaveLen(2))
			Expect(result).To(HaveKey("device1"))
			Expect(result).To(HaveKey("device2"))
		})
	})

	Context("GetAllocatableDeviceByName", func() {
		It("should return device when it exists", func() {
			devices := drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{Name: "device1"},
			}

			m := &Manager{
				allocatable: devices,
			}

			device, exists := m.GetAllocatableDeviceByName("device1")
			Expect(exists).To(BeTrue())
			Expect(device.Name).To(Equal("device1"))
		})

		It("should return false when device does not exist", func() {
			m := &Manager{
				allocatable: drasriovtypes.AllocatableDevices{},
			}

			_, exists := m.GetAllocatableDeviceByName("nonexistent")
			Expect(exists).To(BeFalse())
		})
	})

	Context("normalizeConfigurationMode", func() {
		It("defaults empty mode to STANDALONE", func() {
			mode, err := normalizeConfigurationMode("")
			Expect(err).NotTo(HaveOccurred())
			Expect(mode).To(Equal(string(consts.ConfigurationModeStandalone)))
		})

		It("rejects unsupported modes", func() {
			_, err := normalizeConfigurationMode("UNKNOWN")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unsupported configuration mode"))
		})

		It("accepts explicit STANDALONE mode", func() {
			mode, err := normalizeConfigurationMode(string(consts.ConfigurationModeStandalone))
			Expect(err).NotTo(HaveOccurred())
			Expect(mode).To(Equal(string(consts.ConfigurationModeStandalone)))
		})

		It("accepts explicit MULTUS mode", func() {
			mode, err := normalizeConfigurationMode(string(consts.ConfigurationModeMultus))
			Expect(err).NotTo(HaveOccurred())
			Expect(mode).To(Equal(string(consts.ConfigurationModeMultus)))
		})
	})

	Context("getNetAttachDefRawConfig", func() {
		It("should return network attachment definition config", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-net",
					Namespace: "test-ns",
				},
				Spec: netattdefv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.1","type":"sriov"}`,
				},
			}

			m := newTestManagerWithK8sClient(netAttachDef)

			config, err := m.getNetAttachDefRawConfig(context.Background(), "test-ns", "test-net")
			Expect(err).NotTo(HaveOccurred())
			Expect(config).To(Equal(`{"cniVersion":"0.3.1","type":"sriov"}`))
		})

		It("should return error when network attachment definition does not exist", func() {
			m := newTestManagerWithK8sClient()

			_, err := m.getNetAttachDefRawConfig(context.Background(), "test-ns", "nonexistent")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("not found"))
		})
	})

	Context("unprepareDevices", func() {
		It("should restore original driver when driver was changed", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress:     "0000:01:00.1",
					OriginalDriver: "ixgbevf",
					Config: &configapi.VfConfig{
						Driver: "vfio-pci",
					},
				},
			}

			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		Context("ReconcilePendingPrepares", func() {
			It("cleans pending VF and driver changes and removes durable metadata", func() {
				store := &fakePrepareTransactionStore{
					pending: map[k8stypes.UID]drasriovtypes.PreparedDevices{
						"claim-uid": {
							{
								PciAddress: "0000:01:00.1",
								DeviceAttributes: map[string]resourceapi.DeviceAttribute{
									consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
									consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
								},
								Config: &configapi.VfConfig{
									Driver:           "vfio-pci",
									NetAttachDefName: "test-net",
									VF:               &configapi.VFLinkConfig{Trust: ptr.To(true)},
								},
								NativeVFAttributesOwned: true,
								OriginalVFConfig:        &configapi.VFLinkConfig{Trust: ptr.To(false)},
								OriginalDriver:          "ixgbevf",
								OriginalDriverKnown:     true,
							},
						},
					},
				}
				mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
				mockHost.EXPECT().ResetVF("eth0", ptr.To(3), gomock.Any()).Return(nil)
				mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

				m := &Manager{
					configurationMode: string(consts.ConfigurationModeStandalone),
					prepareStore:      store,
				}
				Expect(m.ReconcilePendingPrepares()).To(Succeed())
				Expect(store.pending).NotTo(HaveKey(k8stypes.UID("claim-uid")))
			})

			It("retains pending metadata when cleanup information is incomplete", func() {
				store := &fakePrepareTransactionStore{
					pending: map[k8stypes.UID]drasriovtypes.PreparedDevices{
						"claim-uid": {
							{
								PciAddress: "0000:01:00.1",
								Config:     &configapi.VfConfig{Driver: "vfio-pci"},
							},
						},
					},
				}
				m := &Manager{prepareStore: store}

				err := m.ReconcilePendingPrepares()
				Expect(err).To(HaveOccurred())
				Expect(store.pending).To(HaveKey(k8stypes.UID("claim-uid")))
			})
		})

		It("should return error when restore fails", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress:     "0000:01:00.1",
					OriginalDriver: "ixgbevf",
					Config: &configapi.VfConfig{
						Driver: "vfio-pci",
					},
				},
			}

			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").
				Return(fmt.Errorf("restore failed"))

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to restore original driver"))
		})

		It("should skip driver restoration when no driver was set", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress:     "0000:01:00.1",
					OriginalDriver: "ixgbevf",
					Config:         &configapi.VfConfig{},
				},
			}

			// No mock expectation - RestoreDeviceDriver should not be called

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip nil and nil-config prepared device entries", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				nil,
				&drasriovtypes.PreparedDevice{
					PciAddress: "0000:01:00.2",
				},
				&drasriovtypes.PreparedDevice{
					PciAddress:     "0000:01:00.3",
					OriginalDriver: "ixgbevf",
					Config:         &configapi.VfConfig{},
				},
			}

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should reset native VF attributes when a VF block was applied", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress: "0000:01:00.1",
					Config: &configapi.VfConfig{
						VF: &configapi.VFLinkConfig{Trust: ptr.To(true)},
					},
					NativeVFAttributesOwned: true,
					OriginalVFConfig:        &configapi.VFLinkConfig{Trust: ptr.To(false)},
					DeviceAttributes: map[string]resourceapi.DeviceAttribute{
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}

			mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
			mockHost.EXPECT().ResetVF("eth0", ptr.To(3), &configapi.VFLinkConfig{Trust: ptr.To(false)}).Return(nil)

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should return an error when VF reset fails and still restore the driver", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress: "0000:01:00.1",
					Config: &configapi.VfConfig{
						Driver: "vfio-pci",
						VF:     &configapi.VFLinkConfig{Trust: ptr.To(true)},
					},
					OriginalDriver:          "ixgbevf",
					NativeVFAttributesOwned: true,
					OriginalVFConfig:        &configapi.VFLinkConfig{Trust: ptr.To(false)},
					DeviceAttributes: map[string]resourceapi.DeviceAttribute{
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}

			mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
			mockHost.EXPECT().ResetVF("eth0", ptr.To(3), &configapi.VFLinkConfig{Trust: ptr.To(false)}).Return(fmt.Errorf("netlink failed"))
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to reset native VF attributes"))
		})

		It("should skip VF reset in MULTUS mode", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress: "0000:01:00.1",
					Config: &configapi.VfConfig{
						VF: &configapi.VFLinkConfig{VLAN: ptr.To(100)},
					},
					DeviceAttributes: map[string]resourceapi.DeviceAttribute{
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}

			m := &Manager{configurationMode: string(consts.ConfigurationModeMultus)}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should not infer VF ownership from the current STANDALONE mode", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress: "0000:01:00.1",
					Config: &configapi.VfConfig{
						VF: &configapi.VFLinkConfig{Trust: ptr.To(true)},
					},
				},
			}

			m := &Manager{configurationMode: string(consts.ConfigurationModeStandalone)}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("Unprepare", func() {
		It("should call unprepareDevices and attempt to delete CDI spec files", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress:     "0000:01:00.1",
					OriginalDriver: "",
					PodUID:         "pod-uid-123",
					Config:         &configapi.VfConfig{},
				},
			}

			m := &Manager{
				cdi: cdiHandler,
			}

			err = m.Unprepare("claim-uid-123", preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should not panic when preparedDevices is empty", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			m := &Manager{
				cdi: cdiHandler,
			}

			Expect(func() {
				_ = m.Unprepare("claim-uid-123", drasriovtypes.PreparedDevices{})
			}).NotTo(Panic())
		})

		It("should not panic when preparedDevices is nil", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			m := &Manager{
				cdi: cdiHandler,
			}

			Expect(func() {
				_ = m.Unprepare("claim-uid-123", nil)
			}).NotTo(Panic())
		})

		It("should not panic when first prepared device entry is nil", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			m := &Manager{
				cdi: cdiHandler,
			}

			Expect(func() {
				_ = m.Unprepare("claim-uid-123", drasriovtypes.PreparedDevices{nil})
			}).NotTo(Panic())
		})
	})

	Context("SetRepublishCallback", func() {
		It("should set the republish callback", func() {
			m := &Manager{}
			Expect(m.republishCallback).To(BeNil())

			callback := func(ctx context.Context) error {
				return nil
			}

			m.SetRepublishCallback(callback)
			Expect(m.republishCallback).NotTo(BeNil())
		})
	})

	Context("PrepareDevicesForClaim", func() {
		It("should return error when config decoding fails", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			m := &Manager{
				cdi:         cdiHandler,
				allocatable: drasriovtypes.AllocatableDevices{},
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Config: []resourceapi.DeviceAllocationConfiguration{
								{
									Source:   resourceapi.AllocationConfigSourceClass,
									Requests: []string{"req1"},
									DeviceConfiguration: resourceapi.DeviceConfiguration{
										Opaque: &resourceapi.OpaqueDeviceConfiguration{
											Driver: consts.DriverName,
											Parameters: runtime.RawExtension{
												Raw: []byte("invalid json"),
											},
										},
									},
								},
							},
						},
					},
				},
			}

			ifNameIndex := 0
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error creating map of opaque device config"))
		})

		It("should return standalone net-attach-def lookup errors from PrepareDevicesForClaim", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())
			k8sClientManager := newTestManagerWithK8sClient()

			m := &Manager{
				k8sClient:              k8sClientManager.k8sClient,
				cdi:                    cdiHandler,
				configurationMode:      string(consts.ConfigurationModeStandalone),
				allocatable:            drasriovtypes.AllocatableDevices{},
				deviceInfoStore:        NewDeviceInfoStore(),
				defaultInterfacePrefix: "vfnet",
			}
			m.allocatable["device1"] = resourceapi.Device{
				Name: "device1",
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributePciAddress: {StringValue: new("0000:01:00.1")},
				},
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{
									Driver:  consts.DriverName,
									Device:  "device1",
									Request: "req1",
									Pool:    "pool1",
								},
							},
							Config: []resourceapi.DeviceAllocationConfiguration{
								{
									Source:   resourceapi.AllocationConfigSourceClass,
									Requests: []string{"req1"},
									DeviceConfiguration: resourceapi.DeviceConfiguration{
										Opaque: &resourceapi.OpaqueDeviceConfiguration{
											Driver: consts.DriverName,
											Parameters: runtime.RawExtension{
												Raw: []byte(`{"apiVersion":"sriovnetwork.k8snetworkplumbingwg.io/v1alpha1","kind":"VfConfig","netAttachDefName":"missing-net"}`),
											},
										},
									},
								},
							},
						},
					},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			ifNameIndex := 0
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error applying config on device"))
			Expect(err.Error()).To(ContainSubstring("error getting net attach def raw config"))
		})

		It("should return error when no devices are prepared for the claim", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())
			m := &Manager{
				cdi:         cdiHandler,
				allocatable: drasriovtypes.AllocatableDevices{},
			}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Driver: "other.driver", Device: "device1", Request: "req1", Pool: "pool1"},
							},
						},
					},
				},
			}

			ifNameIndex := 0
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no prepared devices found for claim"))
		})

		It("should include rollback failure when sync fails after binding changes", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())
			fakeStore := &fakeDeviceInfoUtils{saveErr: fmt.Errorf("save failed")}
			m := &Manager{
				cdi:               cdiHandler,
				deviceInfoStore:   fakeStore,
				configurationMode: string(consts.ConfigurationModeMultus),
				allocatable: drasriovtypes.AllocatableDevices{
					"device1": {
						Name: "device1",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress:         {StringValue: new("0000:01:00.1")},
							consts.AttributeMultusResourceName: {StringValue: new("intel.com/sriov")},
							consts.AttributeMultusDeviceID:     {StringValue: new("0000:01:00.1")},
						},
					},
				},
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", gomock.Any()).Return("ixgbevf", nil)
			mockHost.EXPECT().GetVFIODeviceFile("0000:01:00.1").Return("/dev/vfio/1", "/dev/vfio/1", nil)
			// iommuAvailable is false (zero value), so GetVFIOCdevPath is not probed for.
			mockHost.EXPECT().GetRDMADevicesForPCI("0000:01:00.1").Return([]string{})
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(fmt.Errorf("restore failed"))

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Driver: consts.DriverName, Device: "device1", Request: "req1", Pool: "pool1"},
							},
							Config: []resourceapi.DeviceAllocationConfiguration{
								{
									Source:   resourceapi.AllocationConfigSourceClass,
									Requests: []string{"req1"},
									DeviceConfiguration: resourceapi.DeviceConfiguration{
										Opaque: &resourceapi.OpaqueDeviceConfiguration{
											Driver: consts.DriverName,
											Parameters: runtime.RawExtension{
												Raw: []byte(`{"apiVersion":"sriovnetwork.k8snetworkplumbingwg.io/v1alpha1","kind":"VfConfig","driver":"vfio-pci"}`),
											},
										},
									},
								},
							},
						},
					},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			ifNameIndex := 0
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unable to create device-info files for claim"))
			Expect(err.Error()).To(ContainSubstring("rollback failed"))
		})

		It("should include cleanup failure details when post-sync cleanup fails", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())
			fakeStore := &fakeDeviceInfoUtils{
				saveErr:   fmt.Errorf("save failed"),
				cleanErrs: []error{nil, fmt.Errorf("clean failed")},
			}
			m := &Manager{
				cdi:               cdiHandler,
				deviceInfoStore:   fakeStore,
				configurationMode: string(consts.ConfigurationModeMultus),
				allocatable: drasriovtypes.AllocatableDevices{
					"device1": {
						Name: "device1",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress:         {StringValue: new("0000:01:00.1")},
							consts.AttributeMultusResourceName: {StringValue: new("intel.com/sriov")},
							consts.AttributeMultusDeviceID:     {StringValue: new("0000:01:00.1")},
						},
					},
				},
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", gomock.Any()).Return("", nil)
			mockHost.EXPECT().GetRDMADevicesForPCI("0000:01:00.1").Return([]string{})

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Driver: consts.DriverName, Device: "device1", Request: "req1", Pool: "pool1"},
							},
						},
					},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			ifNameIndex := 0
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unable to create device-info files for claim"))
			Expect(err.Error()).To(ContainSubstring("cleanup after device-info sync failure failed"))
		})

		It("should use default config when no config found for driver", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			m := &Manager{
				cdi: cdiHandler,
				allocatable: drasriovtypes.AllocatableDevices{
					"device1": {
						Name: "device1",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress: {
								StringValue: new("0000:01:00.1"),
							},
						},
					},
				},
				configurationMode: string(consts.ConfigurationModeMultus),
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{
									Driver:  consts.DriverName,
									Device:  "device1",
									Request: "req1",
									Pool:    "pool1",
								},
							},
							Config: []resourceapi.DeviceAllocationConfiguration{
								// No config for our driver
								{
									Source:   resourceapi.AllocationConfigSourceClass,
									Requests: []string{"req1"},
									DeviceConfiguration: resourceapi.DeviceConfiguration{
										Opaque: &resourceapi.OpaqueDeviceConfiguration{
											Driver: "other.driver.com",
											Parameters: runtime.RawExtension{
												Raw: []byte(`{}`),
											},
										},
									},
								},
							},
						},
					},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", gomock.Any()).Return("", nil)

			ifNameIndex := 0
			prepared, err := m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim)
			Expect(err).NotTo(HaveOccurred())
			Expect(prepared).To(HaveLen(1))
			Expect(prepared[0].NetAttachDefConfig).To(BeEmpty())
			Expect(claim.Status.Devices).To(BeEmpty(), "prepare must not write onto the kubelet's copy of the claim")
		})
	})

	Context("prepareDevices", func() {
		It("should skip devices for other drivers", func() {
			m := &Manager{
				allocatable: drasriovtypes.AllocatableDevices{},
			}

			vfConfig := &configapi.VfConfig{
				NetAttachDefName: "test-net",
			}

			claim := &resourceapi.ResourceClaim{
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{
									Driver:  "other.driver.com",
									Device:  "device1",
									Request: "req1",
								},
							},
						},
					},
				},
			}

			resultsConfig := map[string]*configapi.VfConfig{
				"req1": vfConfig,
			}

			ifNameIndex := 0
			devices, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resultsConfig)
			Expect(err).NotTo(HaveOccurred())
			Expect(devices).To(HaveLen(0))
		})

		It("should use default config when config not found for request", func() {
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			m := &Manager{
				cdi: cdiHandler,
				allocatable: drasriovtypes.AllocatableDevices{
					"device1": {
						Name: "device1",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress: {
								StringValue: new("0000:01:00.1"),
							},
						},
					},
				},
				configurationMode: string(consts.ConfigurationModeMultus),
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{
									Driver:  consts.DriverName,
									Device:  "device1",
									Request: "req1",
									Pool:    "pool1",
								},
							},
						},
					},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			resultsConfig := map[string]*configapi.VfConfig{
				// Missing req1
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", gomock.Any()).Return("", nil)

			ifNameIndex := 0
			prepared, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resultsConfig)
			Expect(err).NotTo(HaveOccurred())
			Expect(prepared).To(HaveLen(1))
			Expect(prepared[0].IfName).To(Equal(""))
		})

		It("should return error when device not found in allocatable devices", func() {
			m := &Manager{
				allocatable: drasriovtypes.AllocatableDevices{
					// device1 not present
				},
			}

			vfConfig := &configapi.VfConfig{
				NetAttachDefName: "test-net",
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{
									Driver:  consts.DriverName,
									Device:  "device1",
									Request: "req1",
									Pool:    "pool1",
								},
							},
						},
					},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			resultsConfig := map[string]*configapi.VfConfig{
				"req1": vfConfig,
			}

			ifNameIndex := 0
			_, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resultsConfig)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error applying config on device"))
		})

		It("should validate merged VF config before any host mutation", func() {
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "test-ns", UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{Driver: consts.DriverName, Device: "device1", Request: "req1", Pool: "pool1"},
							},
						},
					},
				},
			}

			for _, testCase := range []struct {
				name string
				key  string
				vf   *configapi.VFLinkConfig
			}{
				{
					name: "reversed rates",
					key:  "req1",
					vf:   &configapi.VFLinkConfig{MinTxRate: ptr.To(1000), MaxTxRate: ptr.To(100)},
				},
				{
					name: "negative minimum rate",
					key:  "req1",
					vf:   &configapi.VFLinkConfig{MinTxRate: ptr.To(-1), MaxTxRate: ptr.To(100)},
				},
				{
					name: "invalid default config",
					key:  "",
					vf:   &configapi.VFLinkConfig{MinTxRate: ptr.To(-1), MaxTxRate: ptr.To(100)},
				},
			} {
				By(testCase.name)
				m := &Manager{
					allocatable:       drasriovtypes.AllocatableDevices{},
					configurationMode: string(consts.ConfigurationModeStandalone),
				}
				config := &configapi.VfConfig{
					Driver:           "netdevice",
					NetAttachDefName: "test-net",
					VF:               testCase.vf,
				}

				ifNameIndex := 0
				_, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, map[string]*configapi.VfConfig{testCase.key: config})
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("invalid VfConfig"))
			}
		})

		It("should successfully prepare devices and populate claim status", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-net",
					Namespace: "test-ns",
				},
				Spec: netattdefv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.1","type":"sriov"}`,
				},
			}

			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())

			m := newTestManagerWithK8sClient(netAttachDef)
			m.cdi = cdiHandler
			m.defaultInterfacePrefix = "net"
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{
					Name: "device1",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress: {
							StringValue: new("0000:01:00.1"),
						},
					},
				},
			}

			vfConfig := &configapi.VfConfig{
				NetAttachDefName: "test-net",
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					Allocation: &resourceapi.AllocationResult{
						Devices: resourceapi.DeviceAllocationResult{
							Results: []resourceapi.DeviceRequestAllocationResult{
								{
									Driver:  consts.DriverName,
									Device:  "device1",
									Request: "req1",
									Pool:    "pool1",
								},
							},
						},
					},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			resultsConfig := map[string]*configapi.VfConfig{
				"req1": vfConfig,
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", vfConfig).Return("", nil)

			ifNameIndex := 0
			devices, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resultsConfig)
			Expect(err).NotTo(HaveOccurred())
			Expect(devices).To(HaveLen(1))

			Expect(devices[0].PciAddress).To(Equal("0000:01:00.1"))
			Expect(devices[0].IfName).To(Equal("net0"))
			Expect(devices[0].PodUID).To(Equal("pod-uid"))
			Expect(devices[0].Device.DeviceName).To(Equal("device1"))
			Expect(devices[0].Device.PoolName).To(Equal("pool1"))
			Expect(devices[0].Device.RequestNames).To(Equal([]string{"req1"}))

			// The status entry carries the applied config; the kubelet's copy is untouched.
			status, err := devices[0].AllocatedDeviceStatus()
			Expect(err).NotTo(HaveOccurred())
			Expect(status.Device).To(Equal("device1"))
			Expect(status.Pool).To(Equal("pool1"))
			Expect(status.Driver).To(Equal(consts.DriverName))
			Expect(status.Data).NotTo(BeNil())
			Expect(string(status.Data.Raw)).To(ContainSubstring(`"netAttachDefName":"test-net"`))
			Expect(claim.Status.Devices).To(BeEmpty())
		})
	})

	Context("applyConfigOnDevice", func() {
		It("should return error when device not found", func() {
			m := &Manager{
				allocatable: drasriovtypes.AllocatableDevices{},
			}

			config := &configapi.VfConfig{
				NetAttachDefName: "test-net",
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
				},
			}

			result := &resourceapi.DeviceRequestAllocationResult{
				Device: "nonexistent",
			}

			ifNameIndex := 0
			_, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("device nonexistent not found"))
		})

		It("should use custom namespace from config", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-net",
					Namespace: "custom-ns",
				},
				Spec: netattdefv1.NetworkAttachmentDefinitionSpec{
					Config: `{"cniVersion":"0.3.1","type":"sriov"}`,
				},
			}

			m := newTestManagerWithK8sClient(netAttachDef)
			m.defaultInterfacePrefix = "net"
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{
					Name: "device1",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress: {
							StringValue: new("0000:01:00.1"),
						},
					},
				},
			}

			config := &configapi.VfConfig{
				NetAttachDefName:      "test-net",
				NetAttachDefNamespace: "custom-ns",
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}

			result := &resourceapi.DeviceRequestAllocationResult{
				Device:  "device1",
				Request: "req1",
				Pool:    "pool1",
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("", nil)

			ifNameIndex := 0
			preparedDevice, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).NotTo(HaveOccurred())
			Expect(preparedDevice).NotTo(BeNil())
			Expect(preparedDevice.PciAddress).To(Equal("0000:01:00.1"))
			Expect(preparedDevice.IfName).To(Equal("net0"))
		})

		DescribeTable("iommufd CDI device nodes",
			func(iommuAvailable bool, cdevReturn string, expectCdevCall, expectCdev, expectIommu bool) {
				m := &Manager{
					allocatable: drasriovtypes.AllocatableDevices{
						"device1": {
							Name: "device1",
							Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
								consts.AttributePciAddress: {StringValue: new("0000:01:00.1")},
							},
						},
					},
					configurationMode: string(consts.ConfigurationModeMultus),
					iommuAvailable:    iommuAvailable,
				}
				config := &configapi.VfConfig{
					Driver: "vfio-pci",
				}
				claim := &resourceapi.ResourceClaim{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-claim",
						Namespace: "test-ns",
						UID:       "claim-uid",
					},
					Status: resourceapi.ResourceClaimStatus{
						ReservedFor: []resourceapi.ResourceClaimConsumerReference{
							{UID: "pod-uid"},
						},
					},
				}
				result := &resourceapi.DeviceRequestAllocationResult{
					Device:  "device1",
					Request: "req1",
					Pool:    "pool1",
				}

				mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("ixgbevf", nil)
				mockHost.EXPECT().GetVFIODeviceFile("0000:01:00.1").Return("/dev/vfio/1", "/dev/vfio/1", nil)
				// GetVFIOCdevPath is only consulted when iommuAvailable is true: the cdev
				// is not useful to a workload without /dev/iommu, so it is not even
				// probed for otherwise.
				if expectCdevCall {
					mockHost.EXPECT().GetVFIOCdevPath("0000:01:00.1").Return(cdevReturn, nil)
				}

				ifNameIndex := 0
				preparedDevice, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
				Expect(err).NotTo(HaveOccurred())
				Expect(preparedDevice).NotTo(BeNil())

				edits := preparedDevice.ContainerEdits.ContainerEdits
				devicePaths := []string{}
				for _, dev := range edits.DeviceNodes {
					devicePaths = append(devicePaths, dev.Path)
				}
				// Legacy VFIO group nodes are unconditional: they coexist alongside the
				// iommufd cdev/iommu nodes whenever the latter are present.
				Expect(devicePaths).To(ContainElement("/dev/vfio/1"))
				Expect(devicePaths).To(ContainElement("/dev/vfio/vfio"))
				if expectCdev {
					Expect(devicePaths).To(ContainElement("/dev/vfio/devices/vfio0"))
				} else {
					Expect(devicePaths).NotTo(ContainElement("/dev/vfio/devices/vfio0"))
				}
				if expectIommu {
					Expect(devicePaths).To(ContainElement("/dev/iommu"))
				} else {
					Expect(devicePaths).NotTo(ContainElement("/dev/iommu"))
				}
			},
			Entry("iommu and cdev both available: cdev, /dev/iommu, and legacy vfio all present together", true, "/dev/vfio/devices/vfio0", true, true, true),
			Entry("iommu unavailable: cdev is never probed for, only legacy vfio present", false, "", false, false, false),
			Entry("iommu available but cdev not found (legacy kernel without vfio-dev sysfs entry): only /dev/iommu and legacy vfio present", true, "", true, false, true),
		)

		It("restores the original driver when VFIO cdev lookup fails", func() {
			m := &Manager{
				allocatable: drasriovtypes.AllocatableDevices{
					"device1": {
						Name: "device1",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress: {StringValue: new("0000:01:00.1")},
						},
					},
				},
				configurationMode: string(consts.ConfigurationModeMultus),
				iommuAvailable:    true,
			}
			config := &configapi.VfConfig{
				Driver: "vfio-pci",
			}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}
			result := &resourceapi.DeviceRequestAllocationResult{
				Device:  "device1",
				Request: "req1",
				Pool:    "pool1",
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("ixgbevf", nil)
			mockHost.EXPECT().GetVFIODeviceFile("0000:01:00.1").Return("/dev/vfio/1", "/dev/vfio/1", nil)
			mockHost.EXPECT().GetVFIOCdevPath("0000:01:00.1").Return("", fmt.Errorf("multiple cdev entries"))
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

			ifNameIndex := 0
			_, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error getting VFIO cdev"))
		})

		It("restores the original driver when VFIO file lookup fails", func() {
			m := &Manager{
				allocatable: drasriovtypes.AllocatableDevices{
					"device1": {
						Name: "device1",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress: {StringValue: new("0000:01:00.1")},
						},
					},
				},
				configurationMode: string(consts.ConfigurationModeMultus),
			}
			config := &configapi.VfConfig{
				Driver: "vfio-pci",
			}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-claim",
					Namespace: "test-ns",
					UID:       "claim-uid",
				},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{
						{UID: "pod-uid"},
					},
				},
			}
			result := &resourceapi.DeviceRequestAllocationResult{
				Device:  "device1",
				Request: "req1",
				Pool:    "pool1",
			}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("ixgbevf", nil)
			mockHost.EXPECT().GetVFIODeviceFile("0000:01:00.1").Return("", "", fmt.Errorf("vfio lookup failed"))
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

			ifNameIndex := 0
			_, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error getting VFIO device file"))
		})

		It("configures native VF attributes in STANDALONE mode", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "test-net", Namespace: "test-ns"},
				Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","type":"sriov"}`},
			}
			m := newTestManagerWithK8sClient(netAttachDef)
			m.defaultInterfacePrefix = "net"
			m.configurationMode = string(consts.ConfigurationModeStandalone)
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{
					Name: "device1",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress:   {StringValue: ptr.To("0000:01:00.1")},
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}

			vfLink := &configapi.VFLinkConfig{
				VLAN:      ptr.To(100),
				Qos:       ptr.To(1),
				VlanProto: ptr.To(configapi.VlanProto8021q),
				Trust:     ptr.To(true),
			}
			config := &configapi.VfConfig{Driver: "netdevice", NetAttachDefName: "test-net", VF: vfLink}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "test-ns", UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod-uid"}},
				},
			}
			result := &resourceapi.DeviceRequestAllocationResult{Device: "device1", Request: "req1", Pool: "pool1"}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("", nil)
			mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
			mockHost.EXPECT().ConfigureVF("eth0", ptr.To(3), vfLink).Return(&configapi.VFLinkConfig{Trust: ptr.To(false)}, nil)

			ifNameIndex := 0
			preparedDevice, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).NotTo(HaveOccurred())
			Expect(preparedDevice).NotTo(BeNil())
			Expect(preparedDevice.OriginalVFConfig).To(Equal(&configapi.VFLinkConfig{Trust: ptr.To(false)}))
		})

		It("rejects unsupported InfiniBand options before any host operation", func() {
			m := newTestManagerWithK8sClient()
			m.configurationMode = string(consts.ConfigurationModeStandalone)
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeLinkType: {StringValue: ptr.To(consts.LinkTypeInfiniband)},
				}},
			}
			config := &configapi.VfConfig{Driver: "netdevice", NetAttachDefName: "test-net", VF: &configapi.VFLinkConfig{Trust: ptr.To(false)}}
			result := &resourceapi.DeviceRequestAllocationResult{Device: "device1"}
			index := 0
			prepared, err := m.applyConfigOnDevice(context.Background(), &index, &resourceapi.ResourceClaim{}, config, result)
			Expect(prepared).To(BeNil())
			Expect(err).To(MatchError(ContainSubstring("native InfiniBand VF configuration only supports linkState")))
		})

		It("prevents CNI from overwriting DRA-owned VF attributes", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "test-net", Namespace: "test-ns"},
				Spec: netattdefv1.NetworkAttachmentDefinitionSpec{Config: `{
					"cniVersion":"0.3.1",
					"type":"sriov",
					"vlan":200,
					"vlanQoS":4,
					"vlanProto":"802.1ad",
					"spoofchk":"off",
					"trust":"off",
					"min_tx_rate":10,
					"max_tx_rate":100,
					"link_state":"disable"
				}`},
			}
			m := newTestManagerWithK8sClient(netAttachDef)
			m.defaultInterfacePrefix = "net"
			m.configurationMode = string(consts.ConfigurationModeStandalone)
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{
					Name: "device1",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress:   {StringValue: ptr.To("0000:01:00.1")},
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}

			vfLink := &configapi.VFLinkConfig{
				VLAN:      ptr.To(100),
				Qos:       ptr.To(1),
				VlanProto: ptr.To(configapi.VlanProto8021q),
				SpoofChk:  ptr.To(true),
				Trust:     ptr.To(true),
				MinTxRate: ptr.To(20),
				MaxTxRate: ptr.To(200),
				LinkState: ptr.To(configapi.LinkStateEnable),
			}
			config := &configapi.VfConfig{Driver: "netdevice", NetAttachDefName: "test-net", VF: vfLink}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "test-ns", UID: "claim-uid"},
				Status:     resourceapi.ResourceClaimStatus{ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod-uid"}}},
			}
			result := &resourceapi.DeviceRequestAllocationResult{Device: "device1", Request: "req1", Pool: "pool1"}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("", nil)
			mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
			mockHost.EXPECT().ConfigureVF("eth0", ptr.To(3), vfLink).Return(&configapi.VFLinkConfig{}, nil)

			ifNameIndex := 0
			preparedDevice, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).NotTo(HaveOccurred())

			var cniConfig map[string]interface{}
			Expect(json.Unmarshal([]byte(preparedDevice.NetAttachDefConfig), &cniConfig)).To(Succeed())
			Expect(cniConfig).NotTo(HaveKey("vlan"))
			Expect(cniConfig).NotTo(HaveKey("vlanQoS"))
			Expect(cniConfig).NotTo(HaveKey("vlanProto"))
			Expect(cniConfig).NotTo(HaveKey("spoofchk"))
			Expect(cniConfig).NotTo(HaveKey("trust"))
			Expect(cniConfig).NotTo(HaveKey("min_tx_rate"))
			Expect(cniConfig).NotTo(HaveKey("max_tx_rate"))
			Expect(cniConfig).NotTo(HaveKey("link_state"))
			Expect(cniConfig).To(HaveKeyWithValue("deviceID", "0000:01:00.1"))
		})

		It("persists cleanup metadata before binding or VF configuration", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "test-net", Namespace: "test-ns"},
				Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","type":"sriov"}`},
			}
			cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())
			store := &fakePrepareTransactionStore{pending: make(map[k8stypes.UID]drasriovtypes.PreparedDevices)}
			m := newTestManagerWithK8sClient(netAttachDef)
			m.cdi = cdiHandler
			m.configurationMode = string(consts.ConfigurationModeStandalone)
			m.prepareStore = store
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": {
					Name: "device1",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress:   {StringValue: ptr.To("0000:01:00.1")},
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}
			config := &configapi.VfConfig{
				Driver:           "vfio-pci",
				NetAttachDefName: "test-net",
				VF:               &configapi.VFLinkConfig{Trust: ptr.To(true)},
			}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "test-ns", UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod-uid"}},
				},
			}
			result := &resourceapi.DeviceRequestAllocationResult{Device: "device1", Request: "req1", Pool: "pool1"}

			mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
			mockHost.EXPECT().SnapshotVFAttributes("eth0", ptr.To(3), config.VF).Return(&configapi.VFLinkConfig{Trust: ptr.To(false)}, nil)
			mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.1").Return("ixgbevf", nil)
			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).DoAndReturn(func(string, *configapi.VfConfig) (string, error) {
				Expect(store.PendingPrepares()).To(HaveKey(k8stypes.UID("claim-uid")))
				return "ixgbevf", nil
			})
			mockHost.EXPECT().ConfigureVF("eth0", ptr.To(3), config.VF).Return(&configapi.VFLinkConfig{Trust: ptr.To(false)}, nil)
			mockHost.EXPECT().GetVFIODeviceFile("0000:01:00.1").Return("/dev/vfio/1", "/dev/vfio/1", nil)

			ifNameIndex := 0
			preparedDevice, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).NotTo(HaveOccurred())
			Expect(preparedDevice.NativeVFAttributesOwned).To(BeTrue())
			Expect(preparedDevice.OriginalVFConfig).To(Equal(&configapi.VFLinkConfig{Trust: ptr.To(false)}))
			Expect(store.PendingPrepares()).To(HaveKey(k8stypes.UID("claim-uid")))
		})

		It("resets a configured VF when later preparation fails", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "test-net", Namespace: "test-ns"},
				Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","type":"sriov"}`},
			}
			m := newTestManagerWithK8sClient(netAttachDef)
			m.configurationMode = string(consts.ConfigurationModeStandalone)
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{
					Name: "device1",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress:   {StringValue: ptr.To("0000:01:00.1")},
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}

			vfLink := &configapi.VFLinkConfig{Trust: ptr.To(true)}
			config := &configapi.VfConfig{
				Driver:           "vfio-pci",
				NetAttachDefName: "test-net",
				VF:               vfLink,
			}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "test-ns", UID: "claim-uid"},
				Status:     resourceapi.ResourceClaimStatus{ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod-uid"}}},
			}
			result := &resourceapi.DeviceRequestAllocationResult{Device: "device1", Request: "req1", Pool: "pool1"}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("ixgbevf", nil)
			mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
			originalVF := &configapi.VFLinkConfig{Trust: ptr.To(false)}
			mockHost.EXPECT().ConfigureVF("eth0", ptr.To(3), vfLink).Return(originalVF, nil)
			mockHost.EXPECT().GetVFIODeviceFile("0000:01:00.1").Return("", "", fmt.Errorf("vfio lookup failed"))
			mockHost.EXPECT().ResetVF("eth0", ptr.To(3), originalVF).Return(nil)
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

			ifNameIndex := 0
			_, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error getting VFIO device file"))
		})

		It("does not configure native VF attributes in MULTUS mode", func() {
			m := &Manager{
				allocatable: drasriovtypes.AllocatableDevices{
					"device1": {
						Name: "device1",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress:   {StringValue: ptr.To("0000:01:00.1")},
							consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
							consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
						},
					},
				},
				configurationMode: string(consts.ConfigurationModeMultus),
			}
			config := &configapi.VfConfig{VF: &configapi.VFLinkConfig{VLAN: ptr.To(100)}}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "test-ns", UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod-uid"}},
				},
			}
			result := &resourceapi.DeviceRequestAllocationResult{Device: "device1", Request: "req1", Pool: "pool1"}

			// No ConfigureVF/TryGetPFInterfaceName expectations: MULTUS mode must not touch VF attrs.
			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("", nil)

			ifNameIndex := 0
			preparedDevice, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).NotTo(HaveOccurred())
			Expect(preparedDevice).NotTo(BeNil())
		})

		It("restores the original driver when VF attribute configuration fails", func() {
			netAttachDef := &netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "test-net", Namespace: "test-ns"},
				Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"0.3.1","type":"sriov"}`},
			}
			m := newTestManagerWithK8sClient(netAttachDef)
			m.defaultInterfacePrefix = "net"
			m.configurationMode = string(consts.ConfigurationModeStandalone)
			m.allocatable = drasriovtypes.AllocatableDevices{
				"device1": resourceapi.Device{
					Name: "device1",
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress:   {StringValue: ptr.To("0000:01:00.1")},
						consts.AttributePfPciAddress: {StringValue: ptr.To("0000:01:00.0")},
						consts.AttributeVFID:         {IntValue: ptr.To(int64(3))},
					},
				},
			}

			vfLink := &configapi.VFLinkConfig{Trust: ptr.To(true)}
			config := &configapi.VfConfig{Driver: "vfio-pci", NetAttachDefName: "test-net", VF: vfLink}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "test-claim", Namespace: "test-ns", UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod-uid"}},
				},
			}
			result := &resourceapi.DeviceRequestAllocationResult{Device: "device1", Request: "req1", Pool: "pool1"}

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", config).Return("ixgbevf", nil)
			mockHost.EXPECT().TryGetPFInterfaceName("0000:01:00.0").Return("eth0")
			mockHost.EXPECT().ConfigureVF("eth0", ptr.To(3), vfLink).Return(nil, fmt.Errorf("netlink failed"))
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

			ifNameIndex := 0
			_, err := m.applyConfigOnDevice(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to configure VF attributes"))
		})
	})

	Context("UpdatePolicyDevices", func() {
		It("advertises devices present in the map and applies attributes", func() {
			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{}},
					"devB": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{}},
				},
			}

			resName := "vendor.com/resA"
			policyDevices := map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"devA": {
					consts.AttributeResourceName: {StringValue: &resName},
				},
			}
			err := s.UpdatePolicyDevices(context.Background(), policyDevices)
			Expect(err).ToNot(HaveOccurred())

			Expect(s.policyAttrKeys).To(HaveKey("devA"))
			Expect(s.policyAttrKeys).ToNot(HaveKey("devB"))

			val := s.allocatable["devA"].Attributes[consts.AttributeResourceName].StringValue
			Expect(val).ToNot(BeNil())
			Expect(*val).To(Equal("vendor.com/resA"))
		})

		It("clears policy attributes when device is removed from map", func() {
			resName := "vendor.com/resA"
			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributeResourceName: {StringValue: &resName},
						consts.AttributeVendorID:     {StringValue: new("8086")},
					}},
				},
				policyAttrKeys: map[string]map[resourceapi.QualifiedName]bool{
					"devA": {consts.AttributeResourceName: true},
				},
			}

			// Remove devA from policy
			err := s.UpdatePolicyDevices(context.Background(), map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{})
			Expect(err).ToNot(HaveOccurred())

			Expect(s.policyAttrKeys).To(BeEmpty())
			// Policy attribute (resourceName) should be cleared
			_, exists := s.allocatable["devA"].Attributes[consts.AttributeResourceName]
			Expect(exists).To(BeFalse())
			// Discovery attribute (vendorID) should still exist
			_, exists = s.allocatable["devA"].Attributes[consts.AttributeVendorID]
			Expect(exists).To(BeTrue())
		})

		It("GetAdvertisedDevices returns only advertised devices", func() {
			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {},
					"devB": {},
				},
				policyAttrKeys: map[string]map[resourceapi.QualifiedName]bool{
					"devA": {},
				},
			}

			advertised := s.GetAdvertisedDevices()
			Expect(advertised).To(HaveLen(1))
			Expect(advertised).To(HaveKey("devA"))
		})

		It("should trigger republish callback when changes are made", func() {
			callbackCalled := false
			callback := func(ctx context.Context) error {
				callbackCalled = true
				return nil
			}

			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {},
				},
				republishCallback: callback,
			}

			resName := "vendor.com/resA"
			err := s.UpdatePolicyDevices(context.Background(), map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"devA": {
					consts.AttributeResourceName: {StringValue: &resName},
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(callbackCalled).To(BeTrue())
		})

		It("should not trigger callback when no changes are made", func() {
			callbackCalled := false
			callback := func(ctx context.Context) error {
				callbackCalled = true
				return nil
			}

			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributeResourceName: {
								StringValue: new("vendor.com/resA"),
							},
						},
					},
				},
				policyAttrKeys: map[string]map[resourceapi.QualifiedName]bool{
					"devA": {consts.AttributeResourceName: true},
				},
				republishCallback: callback,
			}

			resName := "vendor.com/resA"
			err := s.UpdatePolicyDevices(context.Background(), map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"devA": {
					consts.AttributeResourceName: {StringValue: &resName},
				},
			})
			Expect(err).ToNot(HaveOccurred())
			Expect(callbackCalled).To(BeFalse())
		})

		It("should return error when republish callback fails", func() {
			callback := func(ctx context.Context) error {
				return fmt.Errorf("republish failed")
			}

			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {},
				},
				republishCallback: callback,
			}

			resName := "vendor.com/resA"
			err := s.UpdatePolicyDevices(context.Background(), map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"devA": {
					consts.AttributeResourceName: {StringValue: &resName},
				},
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to republish resources"))
		})

		It("should skip reserved discovery attributes and still apply non-reserved ones", func() {
			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributeVendorID:   {StringValue: new("8086")},
						consts.AttributePciAddress: {StringValue: new("0000:03:00.0")},
					}},
				},
			}

			policyDevices := map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"devA": {
					// Reserved — should be skipped
					consts.AttributeVendorID:   {StringValue: new("EVIL")},
					consts.AttributePciAddress: {StringValue: new("FAKE")},
					// Non-reserved — should be applied
					consts.AttributeResourceName: {StringValue: new("myResource")},
				},
			}
			err := s.UpdatePolicyDevices(context.Background(), policyDevices)
			Expect(err).ToNot(HaveOccurred())

			// Discovery attributes must remain unchanged
			Expect(*s.allocatable["devA"].Attributes[consts.AttributeVendorID].StringValue).To(Equal("8086"))
			Expect(*s.allocatable["devA"].Attributes[consts.AttributePciAddress].StringValue).To(Equal("0000:03:00.0"))

			// Non-reserved attribute should be applied
			Expect(*s.allocatable["devA"].Attributes[consts.AttributeResourceName].StringValue).To(Equal("myResource"))

			// Only the non-reserved key should be tracked in policyAttrKeys
			Expect(s.policyAttrKeys["devA"]).To(HaveKey(resourceapi.QualifiedName(consts.AttributeResourceName)))
			Expect(s.policyAttrKeys["devA"]).ToNot(HaveKey(resourceapi.QualifiedName(consts.AttributeVendorID)))
			Expect(s.policyAttrKeys["devA"]).ToNot(HaveKey(resourceapi.QualifiedName(consts.AttributePciAddress)))
		})

		It("should skip all policy attributes if every key is reserved", func() {
			s := &Manager{
				allocatable: map[string]resourceapi.Device{
					"devA": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributeVendorID: {StringValue: new("8086")},
						consts.AttributeVFID:     {IntValue: new(int64(3))},
					}},
				},
			}

			policyDevices := map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				"devA": {
					consts.AttributeVendorID: {StringValue: new("EVIL")},
					consts.AttributeVFID:     {IntValue: new(int64(999))},
				},
			}
			err := s.UpdatePolicyDevices(context.Background(), policyDevices)
			Expect(err).ToNot(HaveOccurred())

			// Discovery attributes must remain unchanged
			Expect(*s.allocatable["devA"].Attributes[consts.AttributeVendorID].StringValue).To(Equal("8086"))
			Expect(*s.allocatable["devA"].Attributes[consts.AttributeVFID].IntValue).To(Equal(int64(3)))

			// policyAttrKeys should have an empty set for devA (device is still advertised, but no policy attrs)
			Expect(s.policyAttrKeys["devA"]).To(BeEmpty())
		})
	})

	Context("RDMA Device Preparation", func() {
		It("should skip RDMA preparation when device is not RDMA capable", func() {
			manager := &Manager{}
			nonRdmaDevice := resourceapi.Device{
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeRDMACapable: {BoolValue: new(false)},
				},
			}

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), nonRdmaDevice, "0000:08:00.1", "device-1")
			Expect(err).NotTo(HaveOccurred())
			Expect(deviceNodes).To(BeEmpty())
			Expect(envs).To(BeEmpty())
		})
	})

	Context("handleRDMADevice", func() {
		var (
			mockCtrl    *gomock.Controller
			mockHost    *mock_host.MockInterface
			origHelpers host.Interface
			manager     *Manager
		)

		BeforeEach(func() {
			mockCtrl = gomock.NewController(GinkgoT())
			mockHost = mock_host.NewMockInterface(mockCtrl)
			_ = host.GetHelpers()
			origHelpers = host.Helpers
			host.Helpers = mockHost

			manager = &Manager{}
		})

		AfterEach(func() {
			host.Helpers = origHelpers
			mockCtrl.Finish()
		})

		It("should return device nodes and environment variables for RDMA device", func() {
			pciAddress := "0000:08:00.1"
			deviceName := "device-1"
			rdmaDeviceName := "mlx5_0"

			deviceInfo := resourceapi.Device{
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeRDMACapable: {BoolValue: new(true)},
				},
			}

			mockHost.EXPECT().GetRDMADevicesForPCI(pciAddress).Return([]string{rdmaDeviceName})
			mockHost.EXPECT().GetRDMACharDevices(rdmaDeviceName).Return([]string{
				"/dev/infiniband/uverbs0",
				"/dev/infiniband/umad0",
				"/dev/infiniband/issm0",
				"/dev/infiniband/rdma_cm",
			}, nil)

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo, pciAddress, deviceName)

			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNodes).To(HaveLen(4))
			Expect(deviceNodes[0].Path).To(Equal("/dev/infiniband/uverbs0"))
			Expect(deviceNodes[0].HostPath).To(Equal("/dev/infiniband/uverbs0"))
			Expect(deviceNodes[0].Type).To(Equal("c"))
			Expect(deviceNodes[1].Path).To(Equal("/dev/infiniband/umad0"))
			Expect(deviceNodes[2].Path).To(Equal("/dev/infiniband/issm0"))
			Expect(deviceNodes[3].Path).To(Equal("/dev/infiniband/rdma_cm"))

			Expect(envs).To(HaveLen(5))
			Expect(envs).To(ContainElement("SRIOVNETWORK_device_1_RDMA_UVERB=/dev/infiniband/uverbs0"))
			Expect(envs).To(ContainElement("SRIOVNETWORK_device_1_RDMA_UMAD=/dev/infiniband/umad0"))
			Expect(envs).To(ContainElement("SRIOVNETWORK_device_1_RDMA_ISSM=/dev/infiniband/issm0"))
			Expect(envs).To(ContainElement("SRIOVNETWORK_device_1_RDMA_CM=/dev/infiniband/rdma_cm"))
			Expect(envs).To(ContainElement("SRIOVNETWORK_device_1_RDMA_DEVICE=mlx5_0"))
		})

		It("should return error when multiple RDMA devices found", func() {
			pciAddress := "0000:08:00.1"
			deviceName := "device-1"

			deviceInfo := resourceapi.Device{
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeRDMACapable: {BoolValue: new(true)},
				},
			}

			mockHost.EXPECT().GetRDMADevicesForPCI(pciAddress).Return([]string{"mlx5_0", "mlx5_1"})

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo, pciAddress, deviceName)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("expected exactly one RDMA device"))
			Expect(deviceNodes).To(BeNil())
			Expect(envs).To(BeNil())
		})

		It("should return empty lists when device is not RDMA capable", func() {
			pciAddress := "0000:08:00.1"
			deviceName := "device-1"

			deviceInfo := resourceapi.Device{
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeRDMACapable: {BoolValue: new(false)},
				},
			}

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo, pciAddress, deviceName)

			Expect(err).ToNot(HaveOccurred())
			Expect(deviceNodes).To(BeEmpty())
			Expect(envs).To(BeEmpty())
		})

		It("should return nil when no RDMA devices found", func() {
			pciAddress := "0000:08:00.1"
			deviceName := "device-1"

			deviceInfo := resourceapi.Device{
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeRDMACapable: {BoolValue: new(true)},
				},
			}

			mockHost.EXPECT().GetRDMADevicesForPCI(pciAddress).Return([]string{})

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo, pciAddress, deviceName)

			Expect(err).NotTo(HaveOccurred())
			Expect(deviceNodes).To(BeNil())
			Expect(envs).To(BeNil())
		})

		It("should return error when GetRDMACharDevices fails", func() {
			pciAddress := "0000:08:00.1"
			deviceName := "device-1"
			rdmaDeviceName := "mlx5_0"

			deviceInfo := resourceapi.Device{
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeRDMACapable: {BoolValue: new(true)},
				},
			}

			mockHost.EXPECT().GetRDMADevicesForPCI(pciAddress).Return([]string{rdmaDeviceName})
			mockHost.EXPECT().GetRDMACharDevices(rdmaDeviceName).Return(nil, fmt.Errorf("failed to get char devices"))

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo, pciAddress, deviceName)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("failed to get char devices"))
			Expect(deviceNodes).To(BeNil())
			Expect(envs).To(BeNil())
		})

		It("should return error when no character devices found", func() {
			pciAddress := "0000:08:00.1"
			deviceName := "device-1"
			rdmaDeviceName := "mlx5_0"

			deviceInfo := resourceapi.Device{
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributeRDMACapable: {BoolValue: new(true)},
				},
			}

			mockHost.EXPECT().GetRDMADevicesForPCI(pciAddress).Return([]string{rdmaDeviceName})
			mockHost.EXPECT().GetRDMACharDevices(rdmaDeviceName).Return([]string{}, nil)

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo, pciAddress, deviceName)

			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no RDMA character devices found"))
			Expect(deviceNodes).To(BeNil())
			Expect(envs).To(BeNil())
		})
	})

	Context("MULTUS/STANDALONE behavior", func() {
		It("skips ifName generation and NetAttachDef fetch in MULTUS", func() {
			tmp, err := os.MkdirTemp("", "cdi-root")
			Expect(err).ToNot(HaveOccurred())
			defer os.RemoveAll(tmp)
			cdiHandler, err := cdi.NewHandler(tmp)
			Expect(err).ToNot(HaveOccurred())

			s := &Manager{
				k8sClient:              flags.ClientSets{},
				defaultInterfacePrefix: "vfnet",
				cdi:                    cdiHandler,
				allocatable: drasriovtypes.AllocatableDevices{
					"devA": {
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							consts.AttributePciAddress: {StringValue: strPtr("0000:00:00.1")},
						},
					},
				},
				configurationMode: string(consts.ConfigurationModeMultus),
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim1", Namespace: "ns1"},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: k8stypes.UID("poduid-1")}},
				},
			}
			cfg := &configapi.VfConfig{NetAttachDefName: "nad1"} // should be ignored in MULTUS
			ifIndex := 0
			res := &resourceapi.DeviceRequestAllocationResult{Device: "devA", Pool: "pool1", Request: "req1"}
			mockHost.EXPECT().BindDeviceDriver("0000:00:00.1", cfg).Return("", nil)

			pd, err := s.applyConfigOnDevice(context.Background(), &ifIndex, claim, cfg, res)
			Expect(err).ToNot(HaveOccurred())
			Expect(pd).ToNot(BeNil())
			// ifName should remain empty and index unchanged
			Expect(pd.IfName).To(Equal(""))
			Expect(ifIndex).To(Equal(0))
			// NetAttachDefConfig should be empty
			Expect(pd.NetAttachDefConfig).To(BeEmpty())
		})
	})
})

func strPtr(s string) *string { return &s }
