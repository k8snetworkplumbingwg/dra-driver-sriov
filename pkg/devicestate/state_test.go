package devicestate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/mock/gomock"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	netattdefv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	vfapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mock_host "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// mustResolveClaim completes a state-test fixture and resolves its trusted configuration.
func mustResolveClaim(claim *resourceapi.ResourceClaim, mode string) *ResolvedClaimConfiguration {
	addTestRequests(claim)
	resolved, err := ResolveClaimConfiguration(claim, mode)
	Expect(err).NotTo(HaveOccurred())
	return resolved
}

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

// applyTestDeviceConfig runs the plan and apply steps for tests of one VF.
func applyTestDeviceConfig(ctx context.Context, manager *Manager, ifNameIndex *int, claim *resourceapi.ResourceClaim, config *vfapi.VfConfig, result *resourceapi.DeviceRequestAllocationResult) (*drasriovtypes.PreparedDevice, error) {
	return manager.applyTestConfig(ctx, ifNameIndex, claim, config, result)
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
			mode, err := NormalizeConfigurationMode("")
			Expect(err).NotTo(HaveOccurred())
			Expect(mode).To(Equal(string(consts.ConfigurationModeStandalone)))
		})

		It("rejects unsupported modes", func() {
			_, err := NormalizeConfigurationMode("UNKNOWN")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("unsupported configuration mode"))
		})

		It("accepts explicit STANDALONE mode", func() {
			mode, err := NormalizeConfigurationMode(string(consts.ConfigurationModeStandalone))
			Expect(err).NotTo(HaveOccurred())
			Expect(mode).To(Equal(string(consts.ConfigurationModeStandalone)))
		})

		It("accepts explicit MULTUS mode", func() {
			mode, err := NormalizeConfigurationMode(string(consts.ConfigurationModeMultus))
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
					Config: &vfapi.VfConfig{
						Driver: "vfio-pci",
					},
				},
			}

			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(nil)

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).NotTo(HaveOccurred())
		})

		It("restores the remaining drivers and returns the error when a restore fails", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress:     "0000:01:00.1",
					OriginalDriver: "ixgbevf",
					Config: &vfapi.VfConfig{
						Driver: "vfio-pci",
					},
				},
			}

			preparedDevices = append(preparedDevices, &drasriovtypes.PreparedDevice{PciAddress: "0000:01:00.2", OriginalDriver: "ixgbevf", Config: &vfapi.VfConfig{Driver: "vfio-pci"}})
			restoreErr := fmt.Errorf("restore failed")
			gomock.InOrder(
				mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "ixgbevf").Return(restoreErr),
				mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.2", "ixgbevf").Return(nil),
			)

			m := &Manager{}
			err := m.unprepareDevices(preparedDevices)
			Expect(err).To(MatchError(restoreErr))
			Expect(err.Error()).To(ContainSubstring("failed to restore original driver"))
		})

		It("should skip driver restoration when no driver was set", func() {
			preparedDevices := drasriovtypes.PreparedDevices{
				&drasriovtypes.PreparedDevice{
					PciAddress:     "0000:01:00.1",
					OriginalDriver: "ixgbevf",
					Config:         &vfapi.VfConfig{},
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
					Config:         &vfapi.VfConfig{},
				},
			}

			m := &Manager{}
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
					Config:         &vfapi.VfConfig{},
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
			_, err = ResolveClaimConfiguration(claim, string(consts.ConfigurationModeStandalone))
			Expect(err).To(HaveOccurred())
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("resolved claim configuration is required"))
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
												Raw: []byte(`{"apiVersion":"sriovnetwork.k8snetworkplumbingwg.io/v1alpha1","kind":"VfConfig","netAttachDefName":"missing-net","netAttachDefNamespace":"test-ns"}`),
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
			resolved := mustResolveClaim(claim, string(consts.ConfigurationModeStandalone))
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim, resolved)
			Expect(err).To(HaveOccurred())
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
			resolved := mustResolveClaim(claim, string(consts.ConfigurationModeMultus))
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim, resolved)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no prepared devices found for claim"))
		})

		DescribeTable("resolves the entire claim's NADs before binding any VF", func(ctx SpecContext, mode consts.ConfigurationMode) {
			const namespace, network, resource = "test-ns", "rail", "example.com/rail"
			m := newTestManagerWithK8sClient(&netattdefv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: network, Annotations: map[string]string{consts.MultusResourceNameAnnotation: resource}},
				Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: `{"name":"rail","type":"sriov"}`},
			})
			m.configurationMode = string(mode)
			var err error
			m.cdi, err = cdi.NewHandler(GinkgoT().TempDir())
			Expect(err).NotTo(HaveOccurred())
			m.allocatable = drasriovtypes.AllocatableDevices{}
			claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "claim", UID: "claim-uid"},
				Status: resourceapi.ResourceClaimStatus{
					Allocation:  &resourceapi.AllocationResult{},
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod-uid"}},
				},
			}
			for i, nadName := range []string{network, "missing-rail"} {
				name, pci := fmt.Sprintf("device%d", i), fmt.Sprintf("0000:01:00.%d", i+1)
				m.allocatable[name] = resourceapi.Device{Name: name, Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					consts.AttributePciAddress:         {StringValue: new(pci)},
					consts.AttributeMultusDeviceID:     {StringValue: new(pci)},
					consts.AttributeMultusResourceName: {StringValue: new(resource)},
					consts.AttributeNetAttachDefName:   {StringValue: new(nadName)},
				}}
				claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results,
					resourceapi.DeviceRequestAllocationResult{Driver: consts.DriverName, Pool: "pool", Device: name, Request: name})
			}
			config := vfapi.DefaultVfConfig()
			config.Driver = "vfio-pci"
			raw, err := json.Marshal(config)
			Expect(err).NotTo(HaveOccurred())
			claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{{
				Source:   resourceapi.AllocationConfigSourceClass,
				Requests: []string{claim.Status.Allocation.Devices.Results[0].Request},
				DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{
					Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: raw},
				}},
			}}

			if consts.IsStandaloneMode(string(mode)) {
				claim.Status.Allocation.Devices.Config = nil
				for i, result := range claim.Status.Allocation.Devices.Results {
					cfg := config.DeepCopy()
					cfg.NetAttachDefName, cfg.NetAttachDefNamespace = network, namespace
					if i == 1 {
						cfg.NetAttachDefName = "missing-rail"
					}
					raw, err := json.Marshal(cfg)
					Expect(err).NotTo(HaveOccurred())
					claim.Status.Allocation.Devices.Config = append(claim.Status.Allocation.Devices.Config, resourceapi.DeviceAllocationConfiguration{Source: resourceapi.AllocationConfigSourceClass, Requests: []string{result.Request}, DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: raw}}}})
				}
			}
			var binds []string
			mockHost.EXPECT().BindDeviceDriver(gomock.Any(), gomock.Any()).DoAndReturn(func(pci string, _ *vfapi.VfConfig) (string, error) {
				binds = append(binds, pci)
				return "iavf", nil
			}).AnyTimes()
			_, err = m.PrepareDevicesForClaim(ctx, new(int), claim, mustResolveClaim(claim, m.configurationMode))
			Expect(err).To(MatchError(ContainSubstring("missing-rail")))
			Expect(binds).To(BeEmpty(), "a later NAD failure must occur before the first bind")
		},
			Entry("in STANDALONE", consts.ConfigurationModeStandalone),
			Entry("in MULTUS", consts.ConfigurationModeMultus),
		)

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
			resolved := mustResolveClaim(claim, string(consts.ConfigurationModeMultus))
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim, resolved)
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
			resolved := mustResolveClaim(claim, string(consts.ConfigurationModeMultus))
			_, err = m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim, resolved)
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
			resolved := mustResolveClaim(claim, string(consts.ConfigurationModeMultus))
			prepared, err := m.PrepareDevicesForClaim(context.Background(), &ifNameIndex, claim, resolved)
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

			vfConfig := &vfapi.VfConfig{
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

			resolved := testResolvedFromRequestConfigs(claim, map[string]*vfapi.VfConfig{
				"req1": vfConfig,
			}, string(consts.ConfigurationModeMultus))

			ifNameIndex := 0
			devices, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resolved, nil)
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

			resolved := testResolvedFromRequestConfigs(claim, map[string]*vfapi.VfConfig{}, string(consts.ConfigurationModeMultus))

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", gomock.Any()).Return("", nil)

			ifNameIndex := 0
			prepared, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resolved, nil)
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

			vfConfig := &vfapi.VfConfig{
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

			resolved := testResolvedFromRequestConfigs(claim, map[string]*vfapi.VfConfig{
				"req1": vfConfig,
			}, string(consts.ConfigurationModeMultus))

			ifNameIndex := 0
			_, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resolved, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("device device1 not found"))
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

			vfConfig := &vfapi.VfConfig{
				NetAttachDefName:      "test-net",
				NetAttachDefNamespace: "test-ns",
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

			resolved := testResolvedFromRequestConfigs(claim, map[string]*vfapi.VfConfig{
				"req1": vfConfig,
			}, string(consts.ConfigurationModeStandalone))

			mockHost.EXPECT().BindDeviceDriver("0000:01:00.1", vfConfig).Return("", nil)

			ifNameIndex := 0
			devices, err := m.prepareDevices(context.Background(), &ifNameIndex, claim, resolved, nil)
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

			config := &vfapi.VfConfig{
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
			_, err := m.applyTestConfig(context.Background(), &ifNameIndex, claim, config, result)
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

			config := &vfapi.VfConfig{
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
			preparedDevice, err := m.applyTestConfig(context.Background(), &ifNameIndex, claim, config, result)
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
				config := &vfapi.VfConfig{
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
				preparedDevice, err := m.applyTestConfig(context.Background(), &ifNameIndex, claim, config, result)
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
			config := &vfapi.VfConfig{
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
			_, err := m.applyTestConfig(context.Background(), &ifNameIndex, claim, config, result)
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
			config := &vfapi.VfConfig{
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
			_, err := m.applyTestConfig(context.Background(), &ifNameIndex, claim, config, result)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("error getting VFIO device file"))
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

	It("plans automatic names around saved and future fixed names without changing trusted configs", func() {
		nad := &netattdefv1.NetworkAttachmentDefinition{
			ObjectMeta: metav1.ObjectMeta{Namespace: "admin", Name: "blue-net"},
			Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"1.0.0","type":"sriov","name":"blue-net"}`},
		}
		m := newTestManagerWithK8sClient(nad)
		m.configurationMode = string(consts.ConfigurationModeStandalone)
		m.defaultInterfacePrefix = "vfnet"
		m.allocatable = drasriovtypes.AllocatableDevices{}
		claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "new-claim"}, Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{
				{Request: "vf", Driver: consts.DriverName, Pool: "node-a", Device: "dev1"},
				{Request: "vf", Driver: consts.DriverName, Pool: "node-a", Device: "dev2"},
			}}},
		}}
		for i, result := range claim.Status.Allocation.Devices.Results {
			m.allocatable[result.Device] = resourceapi.Device{Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				consts.AttributePciAddress: {StringValue: ptr.To(fmt.Sprintf("0000:01:00.%d", i+1))},
			}}
		}
		cfg := &vfapi.VfConfig{NetAttachDefName: "blue-net", NetAttachDefNamespace: "admin"}
		resolved := testResolvedFromRequestConfigs(claim, map[string]*vfapi.VfConfig{"vf": cfg}, m.configurationMode)
		resolved.ExistingIfNames = map[string]k8stypes.UID{"vfnet0": "future-fixed", "vfnet2": "saved-claim"}
		index := 0
		inputs, err := m.preflightDevices(context.Background(), &index, claim, resolved)
		Expect(err).NotTo(HaveOccurred())
		Expect(inputs[0].IfName).To(Equal("vfnet1"))
		Expect(inputs[1].IfName).To(Equal("vfnet3"))
		Expect(index).To(Equal(4))
		Expect(cfg.IfName).To(BeEmpty())
		for _, entry := range resolved.ByKey {
			Expect(entry.Config.IfName).To(BeEmpty())
		}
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
			cfg := &vfapi.VfConfig{NetAttachDefName: "nad1"} // should be ignored in MULTUS
			ifIndex := 0
			res := &resourceapi.DeviceRequestAllocationResult{Device: "devA", Pool: "pool1", Request: "req1"}
			mockHost.EXPECT().BindDeviceDriver("0000:00:00.1", cfg).Return("", nil)

			pd, err := s.applyTestConfig(context.Background(), &ifIndex, claim, cfg, res)
			Expect(err).ToNot(HaveOccurred())
			Expect(pd).ToNot(BeNil())
			// ifName should remain empty and index unchanged
			Expect(pd.IfName).To(Equal(""))
			Expect(ifIndex).To(Equal(0))
			// NetAttachDefConfig should be empty
			Expect(pd.NetAttachDefConfig).To(BeEmpty())
		})

		DescribeTable("uses explicit administrator NAD references and rejects attribute-only fallback in STANDALONE", func(configuredName, deviceNamespace, want, wantNamespace string) {
			tmp, err := os.MkdirTemp("", "cdi-root")
			Expect(err).ToNot(HaveOccurred())
			defer os.RemoveAll(tmp)
			cdiHandler, err := cdi.NewHandler(tmp)
			Expect(err).ToNot(HaveOccurred())

			nad := func(namespace string) *netattdefv1.NetworkAttachmentDefinition {
				return &netattdefv1.NetworkAttachmentDefinition{
					ObjectMeta: metav1.ObjectMeta{Name: want, Namespace: namespace},
					Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: fmt.Sprintf(`{"cniVersion":"1.0.0","name":%q,"type":"sriov"}`, namespace+"-"+want)},
				}
			}
			s := newTestManagerWithK8sClient(nad("fabric"), nad("ns1"))
			s.cdi = cdiHandler
			s.defaultInterfacePrefix = "vfnet"
			s.configurationMode = string(consts.ConfigurationModeStandalone)
			s.allocatable = drasriovtypes.AllocatableDevices{
				"devA": {
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						consts.AttributePciAddress:            {StringValue: strPtr("0000:00:00.1")},
						consts.AttributeNetAttachDefName:      {StringValue: strPtr("rail")},
						consts.AttributeNetAttachDefNamespace: {StringValue: strPtr(deviceNamespace)},
					},
				},
			}

			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{Name: "claim1", Namespace: "ns1"},
				Status: resourceapi.ResourceClaimStatus{
					ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: k8stypes.UID("poduid-1")}},
				},
			}
			cfg := &vfapi.VfConfig{NetAttachDefName: configuredName, NetAttachDefNamespace: "fabric"}
			if configuredName == "" {
				_, err := applyTestDeviceConfig(context.Background(), s, new(int), claim, cfg, &resourceapi.DeviceRequestAllocationResult{Device: "devA", Pool: "pool1", Request: "req1"})
				Expect(err).To(MatchError(ContainSubstring("requires netAttachDefName")))
				return
			}
			ifIndex := 0
			res := &resourceapi.DeviceRequestAllocationResult{Device: "devA", Pool: "pool1", Request: "req1"}
			mockHost.EXPECT().BindDeviceDriver("0000:00:00.1", cfg).Return("", nil)

			pd, err := applyTestDeviceConfig(context.Background(), s, &ifIndex, claim, cfg, res)
			Expect(err).ToNot(HaveOccurred())
			Expect(pd).ToNot(BeNil())
			Expect(pd.IfName).To(Equal("vfnet0"))
			Expect(pd.NetAttachDefConfig).To(ContainSubstring(fmt.Sprintf(`"name":%q`, wantNamespace+"-"+want)))
			Expect(pd.NetAttachDefConfig).To(ContainSubstring("0000:00:00.1"))
			Expect(pd.ContainerEdits.Env).To(ContainElement("SRIOVNETWORK_NET_ATTACH_DEF_NAME=" + want))
		},
			Entry("from name-only device attributes", "", "", "rail", "ns1"),
			Entry("from a namespaced device mapping", "", "fabric", "rail", "fabric"),
			Entry("from explicit configuration", "explicit", "ns1", "explicit", "fabric"),
		)
	})
})

var _ = Describe("Multus network mappings", func() {
	const resource = "example.com/rail"
	const pci = "0000:01:02.1"
	var m *Manager
	var vf resourceapi.Device
	var cfg *vfapi.VfConfig
	BeforeEach(func() {
		scheme := runtime.NewScheme()
		Expect(netattdefv1.AddToScheme(scheme)).To(Succeed())
		net := &netattdefv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "rail", Namespace: "fabric", UID: "nad-uid", Annotations: map[string]string{consts.MultusResourceNameAnnotation: resource}}}
		m = &Manager{configurationMode: string(consts.ConfigurationModeMultus), k8sClient: flags.ClientSets{Client: crfake.NewClientBuilder().WithScheme(scheme).WithObjects(net).Build()}}
		vf = resourceapi.Device{Name: "vf", Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributeNetAttachDefName:      {StringValue: ptr.To("rail")},
			consts.AttributeNetAttachDefNamespace: {StringValue: ptr.To("fabric")},
		}}
		cfg = vfapi.DefaultVfConfig()
		cfg.Driver = "default"
	})
	It("resolves the NAD from the class configuration or the device attributes", func(ctx SpecContext) {
		network, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		Expect(network).To(Equal(&drasriovtypes.MultusNetwork{Name: "rail", Namespace: "fabric"}))
		cfg.NetAttachDefName = "other"
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(MatchError(ContainSubstring("conflicts")))
		cfg.NetAttachDefName = "rail"
		cfg.NetAttachDefNamespace = "fabric"
		vf.Attributes = nil
		network, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		Expect(network).To(Equal(&drasriovtypes.MultusNetwork{Name: "rail", Namespace: "fabric"}))
		// With no NAD from either source the VF keeps its ordinary behavior.
		cfg.NetAttachDefName, cfg.NetAttachDefNamespace = "", ""
		net, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		Expect(net).To(BeNil())
	})
	It("handles partial and mismatched mappings", func(ctx SpecContext) {
		_, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, "different", pci)
		Expect(err).To(MatchError(ContainSubstring("advertise")))
		// A name-only attribute defaults the namespace to the claim's.
		delete(vf.Attributes, consts.AttributeNetAttachDefNamespace)
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(MatchError(ContainSubstring("get NAD tenant/rail")), "the namespace must default to the claim's")
		// A namespace without a name is not a mapping.
		vf.Attributes[consts.AttributeNetAttachDefNamespace] = resourceapi.DeviceAttribute{StringValue: ptr.To("fabric")}
		delete(vf.Attributes, consts.AttributeNetAttachDefName)
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(MatchError(ContainSubstring("non-empty NAD name")))
		vf.Attributes = nil
		net, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		Expect(net).To(BeNil())
	})
	It("skips VFs and networks without the Multus resource-name identity", func(ctx SpecContext) {
		// A VfConfig NAD without Multus device attributes stays usable for the
		// standalone flow: in MULTUS mode the VF is simply not attached
		// automatically, like the networks that do not use a resource name.
		vf.Attributes = nil
		cfg.NetAttachDefName = "standalone-network"
		for _, driver := range []string{"default", "vfio-pci"} {
			cfg.Driver = driver
			network, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(network).To(BeNil())
		}
		// Standalone mode leaves attachment to NRI even with a valid NAD reference.
		cfg.NetAttachDefName = "rail"
		cfg.NetAttachDefNamespace = "fabric"
		cfg.Driver = "default"
		m.configurationMode = string(consts.ConfigurationModeStandalone)
		network, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		Expect(network).To(BeNil())
	})
	It("attaches userspace-bound VFs like the sriov-network-operator flow", func(ctx SpecContext) {
		// sriov-cni serves vfio-pci VFs in DPDK mode: no netdev moves into the
		// Pod netns, but the CNI result and network-status still report the
		// attachment, so the driver must not reject these mappings.
		for _, driver := range []string{"vfio-pci", "igb_uio", "uio_pci_generic"} {
			cfg.Driver = driver
			network, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
			Expect(err).NotTo(HaveOccurred(), "driver %s", driver)
			Expect(network).To(Equal(&drasriovtypes.MultusNetwork{Name: "rail", Namespace: "fabric"}))
		}
	})
	DescribeTable("prepares a VFIO VF and reports its effective Multus NAD in CDI", func(ctx SpecContext, attributeMapping bool, configuredNAD, wantNAD string) {
		original := host.GetHelpers()
		mock := mock_host.NewMockInterface(gomock.NewController(GinkgoT()))
		host.Helpers = mock
		DeferCleanup(func() { host.Helpers = original })

		cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		m.cdi = cdiHandler
		m.configurationMode = string(consts.ConfigurationModeMultus)
		m.allocatable = drasriovtypes.AllocatableDevices{"vf": vf}
		vf.Attributes[consts.AttributePciAddress] = resourceapi.DeviceAttribute{StringValue: ptr.To(pci)}
		vf.Attributes[consts.AttributeMultusResourceName] = resourceapi.DeviceAttribute{StringValue: ptr.To(resource)}
		vf.Attributes[consts.AttributeMultusDeviceID] = resourceapi.DeviceAttribute{StringValue: ptr.To(pci)}
		if !attributeMapping {
			delete(vf.Attributes, consts.AttributeNetAttachDefName)
			delete(vf.Attributes, consts.AttributeNetAttachDefNamespace)
		}
		cfg = &vfapi.VfConfig{Driver: "vfio-pci"}
		if configuredNAD != "" {
			cfg.NetAttachDefName = configuredNAD
			cfg.NetAttachDefNamespace = "fabric"
		}

		mock.EXPECT().BindDeviceDriver(pci, cfg).Return("iavf", nil)
		mock.EXPECT().GetVFIODeviceFile(pci).Return("/dev/vfio/1", "/dev/vfio/1", nil)

		claim := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "tenant", UID: "claim"},
			Status:     resourceapi.ResourceClaimStatus{ReservedFor: []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", UID: "pod"}}},
		}
		ifNameIndex := 0
		prepared, err := applyTestDeviceConfig(ctx, m, &ifNameIndex, claim, cfg, &resourceapi.DeviceRequestAllocationResult{Device: "vf", Request: "req1", Pool: "pool1"})
		Expect(err).NotTo(HaveOccurred())
		// The automatic network is resolved despite the userspace driver, and the
		// claim's CDI spec still carries the VFIO device nodes for the container.
		if wantNAD == "" {
			Expect(prepared.MultusNetwork).To(BeNil())
		} else {
			Expect(prepared.MultusNetwork).To(Equal(&drasriovtypes.MultusNetwork{Name: wantNAD, Namespace: "fabric"}))
		}
		Expect(prepared.ContainerEdits.Env).To(ContainElement("SRIOVNETWORK_NET_ATTACH_DEF_NAME=" + wantNAD))
		var paths []string
		for _, node := range prepared.ContainerEdits.ContainerEdits.DeviceNodes {
			paths = append(paths, node.Path)
		}
		Expect(paths).To(ContainElement("/dev/vfio/1"))
		Expect(paths).To(ContainElement("/dev/vfio/vfio"))
	},
		Entry("from device attributes", true, "", "rail"),
		Entry("from explicit configuration", false, "rail", "rail"),
		Entry("without a NAD mapping", false, "", ""),
	)
	It("rejects matching claim NAD configuration as well as redirects", func() {
		for _, namespace := range []string{"fabric", "untrusted"} {
			raw := []byte(fmt.Sprintf(`{"apiVersion":"%s/v1alpha1","kind":"VfConfig","netAttachDefName":"rail","netAttachDefNamespace":%q}`, consts.DriverName, namespace))
			configs := []resourceapi.DeviceAllocationConfiguration{{Source: resourceapi.AllocationConfigSourceClaim,
				DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: raw}}}}}
			_, err := collectAllocatedClassVFConfigs(configs, nil, string(consts.ConfigurationModeMultus))
			Expect(err).To(MatchError(ContainSubstring("FromClaim is not allowed")))
		}
	})

	It("reads consistent mapping snapshots while policies reconcile", func(ctx SpecContext) {
		m.allocatable = drasriovtypes.AllocatableDevices{"vf": vf}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer GinkgoRecover()
			defer wg.Done()
			for i := range 100 {
				v := fmt.Sprint(i)
				attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{consts.AttributeNetAttachDefName: {StringValue: &v}, consts.AttributeNetAttachDefNamespace: {StringValue: &v}}
				Expect(m.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"vf": attrs})).To(Succeed())
			}
		}()
		for range 100 {
			d, _ := m.GetAllocatableDeviceByName("vf")
			name := *d.Attributes[consts.AttributeNetAttachDefName].StringValue
			if name != "rail" {
				Expect(*d.Attributes[consts.AttributeNetAttachDefNamespace].StringValue).To(Equal(name))
			}
			_ = m.GetAdvertisedDevices()
			_ = m.GetAllocatableDevices()
		}
		wg.Wait()
	})
})

func strPtr(s string) *string { return &s }

// applyTestConfig adapts device-operation fixtures to the preflight/apply split.
func (s *Manager) applyTestConfig(ctx context.Context, index *int, claim *resourceapi.ResourceClaim, cfg *vfapi.VfConfig, result *resourceapi.DeviceRequestAllocationResult) (*drasriovtypes.PreparedDevice, error) {
	if _, exists := s.GetAllocatableDeviceByName(result.Device); !exists {
		return nil, fmt.Errorf("device %s not found in allocatable devices", result.Device)
	}
	mode, err := NormalizeConfigurationMode(s.configurationMode)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(mode); err != nil {
		return nil, err
	}
	plan, err := s.planDevicePreparation(ctx, claim.Namespace, cfg, *result, s.GetAllocatableDevices())
	if err != nil {
		return nil, err
	}
	plan.IfName = cfg.IfName
	if consts.IsStandaloneMode(mode) && plan.IfName == "" && plan.NetAttachDefRawConfig != "" {
		plan.IfName = fmt.Sprintf("%s%d", s.defaultInterfacePrefix, *index)
		*index++
	}
	return s.applyConfigOnDevice(ctx, claim, plan, true)
}

// addTestRequests fills missing request definitions in allocation-only fixtures.
func addTestRequests(claim *resourceapi.ResourceClaim) {
	if len(claim.Spec.Devices.Requests) != 0 || claim.Status.Allocation == nil {
		return
	}
	seen := map[string]bool{}
	for _, result := range claim.Status.Allocation.Devices.Results {
		if seen[result.Request] {
			continue
		}
		seen[result.Request] = true
		parent, sub, _ := strings.Cut(result.Request, "/")
		request := resourceapi.DeviceRequest{Name: parent}
		if sub == "" {
			request.Exactly = &resourceapi.ExactDeviceRequest{DeviceClassName: "test-class"}
		} else {
			request.FirstAvailable = []resourceapi.DeviceSubRequest{{Name: sub, DeviceClassName: "test-class"}}
		}
		claim.Spec.Devices.Requests = append(claim.Spec.Devices.Requests, request)
	}
}
