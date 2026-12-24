package devicestate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	bolt "go.etcd.io/bbolt"
	"go.uber.org/mock/gomock"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/ptr"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	netattdefv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mock_host "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	drasriovtypes "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var testReservationIdentity = preparedstate.ReservationIdentity{NodeName: "node", AttachmentOwner: preparedstate.OwnerNRI, Fingerprint: "test-allocation"}

func newTestPreparedStore(path string) *preparedstate.Store {
	db, err := bolt.Open(path, 0600, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucket([]byte("claims"))
		return err
	})).To(Succeed())
	Expect(db.Close()).To(Succeed())
	store, err := preparedstate.Open(path)
	Expect(err).NotTo(HaveOccurred())
	return store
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

// resolveTestVF exercises network selection and CDI generation for a single allocation.
func resolveTestVF(ctx context.Context, m *Manager, claim *resourceapi.ResourceClaim, cfg *configapi.VfConfig, result resourceapi.DeviceRequestAllocationResult) *drasriovtypes.PreparedDevice {
	GinkgoHelper()
	result.Driver = consts.DriverName
	cfg.TypeMeta = configapi.DefaultVfConfig().TypeMeta
	raw, err := json.Marshal(cfg)
	Expect(err).NotTo(HaveOccurred())
	claim.UID = "claim"
	claim.Status.Allocation = &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
		Results: []resourceapi.DeviceRequestAllocationResult{result},
		Config: []resourceapi.DeviceAllocationConfiguration{{
			Source: resourceapi.AllocationConfigSourceClass,
			DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: raw},
			}},
		}},
	}}
	devices, err := m.resolveReservation(ctx, claim)
	Expect(err).NotTo(HaveOccurred())
	Expect(devices).To(HaveLen(1))
	Expect(m.writeClaimSpec(ctx, &preparedstate.ClaimRecord{ClaimUID: claim.UID, Devices: devices})).To(Succeed())
	return devices[0]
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

	It("imports a Multus checkpoint with its saved RDMA device and verifies the live claim", func(ctx SpecContext) {
		const pci = "0000:01:00.1"
		dir := GinkgoT().TempDir()
		claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "net", Namespace: "default", UID: "claim"}, Status: resourceapi.ResourceClaimStatus{
			ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod"}},
			Allocation:  &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{{Driver: consts.DriverName, Device: "vf", Request: "net", Pool: "node"}}}},
		}}
		info := &fakeDeviceInfoUtils{existing: &netattdefv1.DeviceInfo{Pci: &netattdefv1.PciDevice{PciAddress: pci, RdmaDevice: "mlx5_0"}}}
		m := &Manager{nodeName: "node", configurationMode: string(consts.ConfigurationModeMultus), k8sClient: flags.ClientSets{Interface: k8sfake.NewSimpleClientset(claim)}, deviceInfoStore: info, allocatable: drasriovtypes.AllocatableDevices{"vf": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{consts.AttributePciAddress: {StringValue: new(pci)}}}}}
		var err error
		m.cdi, err = cdi.NewHandler(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		owner := kubeletplugin.NamespacedObject{UID: claim.UID, NamespacedName: crclient.ObjectKeyFromObject(claim)}
		vf := &drasriovtypes.PreparedDevice{PodUID: "pod", ClaimNamespacedName: owner, PciAddress: pci, Device: m.kubeletDevice(claim.Status.Allocation.Devices.Results[0], claim.UID, "pod"), Config: configapi.DefaultVfConfig(), ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{Env: []string{"VF=1"}}}, MultusDeviceID: "vf-one", MultusResourceName: "example.com/net"}
		cp := drasriovtypes.NewCheckpointForTest()
		cp.V1.PreparedClaimsByPodUID["pod"] = drasriovtypes.PreparedDevicesByClaimID{claim.UID: {vf}}
		migration := preparedstate.Migration{Adopt: func(s *preparedstate.Store, owner kubeletplugin.NamespacedObject, pod k8stypes.UID, devices drasriovtypes.PreparedDevices) error {
			return m.AdoptCheckpointClaim(ctx, s, owner, pod, devices)
		}}
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		write := func() {
			data, err := drasriovtypes.MarshalCheckpointForTest(cp)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(path, data, 0600)).To(Succeed())
		}
		mockHost.EXPECT().GetDriverByBusAndDevice(pci).Return("iavf", nil).Times(3)
		vf.Device.PoolName = "other"
		write()
		source, err := os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(preparedstate.OpenNodeState(dir, migration)).Error().To(MatchError(ContainSubstring("differs")))
		Expect(os.ReadFile(path)).To(Equal(source))
		vf.Device.PoolName = "node"
		vf.OriginalDriver = "mlx5_core"
		write()
		source, err = os.ReadFile(path)
		Expect(err).NotTo(HaveOccurred())
		_, err = preparedstate.OpenNodeState(dir, migration)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(And(ContainSubstring("default/net"), ContainSubstring(pci),
			ContainSubstring(`observed driver "iavf"`), ContainSubstring(`original "mlx5_core"`)))
		Expect(os.ReadFile(path)).To(Equal(source))
		Expect(os.Stat(filepath.Join(dir, "prepared-state.db"))).Error().To(MatchError(os.ErrNotExist))
		vf.OriginalDriver = ""
		write()
		node, err := preparedstate.OpenNodeState(dir, migration)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(node.Close)
		rec, err := node.Store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.Identity.AttachmentOwner).To(Equal(preparedstate.OwnerMultus))
		Expect(rec.Devices[0].ReservedRDMADevice).To(Equal(new("mlx5_0")))
		Expect(rec.Devices[0].OriginalDriver).To(Equal("iavf"))
		Expect(info.saveCalls).To(BeEmpty())
	})
	It("adopts a legacy VF that was unbound before a driver request and unbinds it on teardown", func() {
		m := &Manager{nodeName: "node"}
		newVF := func() *drasriovtypes.PreparedDevice {
			vf := &drasriovtypes.PreparedDevice{
				PciAddress:     "0000:01:00.1",
				Config:         &configapi.VfConfig{Driver: "vfio-pci"},
				ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{}},
			}
			vf.Device.PoolName = m.nodeName
			vf.Device.CdiDeviceIds = []string{"vf-one"}
			return vf
		}
		vf, observed := newVF(), newVF()
		observed.OriginalDriver = "iavf"
		Expect(m.verifyCheckpointDevice(newVF(), observed)).To(MatchError(ContainSubstring("cannot verify binding")))

		observed.OriginalDriver = "vfio-pci"
		Expect(m.verifyCheckpointDevice(vf, observed)).To(Succeed())
		Expect(vf.OriginalDriverInspected).To(BeTrue())
		Expect(vf.OriginalDriver).To(BeEmpty())
		mockHost.EXPECT().RestoreDeviceDriver(vf.PciAddress, "")
		Expect(restoreBindings(&preparedstate.ClaimRecord{Devices: drasriovtypes.PreparedDevices{vf}}, nil)).To(Succeed())
	})

	It("reserves the whole claim only after all original bindings are inspected", func() {
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		store := newTestPreparedStore(path)
		DeferCleanup(store.Close)

		claim := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-a"},
			Status: resourceapi.ResourceClaimStatus{
				ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod"}},
				Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{Driver: consts.DriverName, Device: "vf1", Request: "net", Pool: "node"},
						{Driver: consts.DriverName, Device: "vf2", Request: "net", Pool: "node"},
					},
				}},
			},
		}
		m := &Manager{nodeName: "node", configurationMode: string(consts.ConfigurationModeMultus), allocatable: drasriovtypes.AllocatableDevices{
			"vf1": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				consts.AttributePciAddress:         {StringValue: new("0000:01:00.1")},
				consts.AttributeMultusResourceName: {StringValue: new("example.com/net")},
				consts.AttributeMultusDeviceID:     {StringValue: new("vf-one")},
				consts.AttributeRDMACapable:        {BoolValue: new(true)},
			}},
			"vf2": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				consts.AttributePciAddress:         {StringValue: new("0000:01:00.2")},
				consts.AttributeMultusResourceName: {StringValue: new("example.com/net")},
			}},
		}}
		mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.1").Return("iavf", nil).Times(2)
		mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.2").Return("", os.ErrNotExist)
		Expect(m.InspectAndReserveClaim(context.Background(), store, claim)).To(MatchError(os.ErrNotExist))
		_, err := store.Get(claim.UID)
		Expect(err).To(MatchError(preparedstate.ErrClaimNotFound))

		mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.2").Return("", nil)
		Expect(m.InspectAndReserveClaim(context.Background(), store, claim)).To(Succeed())
		saved, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		reordered := claim.DeepCopy()
		results := reordered.Status.Allocation.Devices.Results
		results[0], results[1] = results[1], results[0]
		mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.1").Return("iavf", nil)
		mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.2").Return("", nil)
		planned, err := m.resolveReservation(context.Background(), reordered)
		Expect(err).NotTo(HaveOccurred())
		Expect(m.reservationIdentity(reordered, planned)).To(Equal(saved.Identity))
		reordered.Spec.Devices.Requests = []resourceapi.DeviceRequest{{Name: "net", Exactly: &resourceapi.ExactDeviceRequest{DeviceClassName: "different-class"}}}
		Expect(m.reservationIdentity(reordered, planned)).NotTo(Equal(saved.Identity))

		Expect(store.Close()).To(Succeed())
		reopened, err := preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(reopened.Close)
		record, err := reopened.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Phase).To(Equal(preparedstate.Preparing))
		Expect(record.Devices).To(HaveLen(2))
		for _, device := range record.Devices {
			Expect(device.Device.CdiDeviceIds).To(Equal([]string{
				consts.DriverName + "/vf=claim-a-" + device.Device.DeviceName,
				consts.DriverName + "/vf=pod",
			}))
		}
		Expect(record.Devices[0].DeviceAttributes[consts.AttributeRDMACapable].BoolValue).To(Equal(new(true)))
		Expect(record.Devices[1].DeviceAttributes).NotTo(HaveKey(consts.AttributeRDMACapable))
		Expect(record.Devices[0].MultusResourceName).To(Equal("example.com/net"))
		Expect(record.Devices[0].MultusDeviceID).To(Equal("vf-one"))
		Expect(record.Devices[1].MultusResourceName).To(BeEmpty())
		Expect(record.Devices[1].MultusDeviceID).To(BeEmpty())
		for i, want := range []string{"iavf", ""} {
			driver, known := record.Devices[i].OriginalBinding()
			Expect(known).To(BeTrue())
			Expect(driver).To(Equal(want))
		}
	})

	const vfioAddr = "0000:01:00.1"
	reserveVFIO := func(ctx context.Context, store *preparedstate.Store) (*Manager, *resourceapi.ResourceClaim, *preparedstate.ClaimRecord) {
		const addr = vfioAddr
		handler, err := cdi.NewHandler(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		m := &Manager{nodeName: "node", configurationMode: string(consts.ConfigurationModeMultus),
			cdi: handler,
			allocatable: drasriovtypes.AllocatableDevices{"vf": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				consts.AttributePciAddress: {StringValue: new(addr)},
			}}},
		}
		claim := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-a"},
			Status: resourceapi.ResourceClaimStatus{
				ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod"}},
				Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{Driver: consts.DriverName, Device: "vf", Request: "net"}},
					Config: []resourceapi.DeviceAllocationConfiguration{{Source: resourceapi.AllocationConfigSourceClass,
						DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{
							Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: []byte(`{"apiVersion":"sriovnetwork.k8snetworkplumbingwg.io/v1alpha1","kind":"VfConfig","driver":"vfio-pci"}`)},
						}},
					}},
				}},
			},
		}
		mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("iavf", nil)
		Expect(m.InspectAndReserveClaim(ctx, store, claim)).To(Succeed())
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		return m, claim, record
	}

	// Simulate a previous boot or a missing boot marker.
	openPreparedVFIO := func(ctx context.Context, boot string) (*Manager, *preparedstate.Store, *resourceapi.ResourceClaim, *preparedstate.ClaimRecord) {
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		store := newTestPreparedStore(path)
		m, claim, record := reserveVFIO(ctx, store)
		mockHost.EXPECT().BindDeviceDriver(vfioAddr, record.Devices[0].Config).Return("iavf", nil)
		mockHost.EXPECT().GetVFIODeviceFile(vfioAddr).Return("/dev/vfio/7", "/dev/vfio/7", nil)
		Expect(m.PrepareReservedClaim(ctx, store, record.Snapshot())).To(Succeed())
		prepared, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(prepared.PreparedBootID).To(Equal(store.BootID()))
		Expect(store.Close()).To(Succeed())
		prepared.PreparedBootID = boot
		data, err := json.Marshal(prepared)
		Expect(err).NotTo(HaveOccurred())
		db, err := bolt.Open(path, 0600, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Update(func(tx *bolt.Tx) error {
			return tx.Bucket([]byte("claims")).Put([]byte(claim.UID), data)
		})).To(Succeed())
		Expect(db.Close()).To(Succeed())
		store, err = preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(store.Close)
		prepared, err = store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		return m, store, claim, prepared
	}

	It("reapplies VFIO after reboot and retries artifact creation without rebinding", func(ctx SpecContext) {
		m, store, claim, record := openPreparedVFIO(ctx, "previous-boot")
		cfg := record.Devices[0].Config
		mockHost.EXPECT().GetDriverByBusAndDevice(vfioAddr).Return("iavf", nil)
		bindErr := errors.New("interrupted bind")
		mockHost.EXPECT().BindDeviceDriver(vfioAddr, cfg).Return("iavf", bindErr)
		Expect(m.ResumeReservation(ctx, store, claim, record)).To(MatchError(bindErr))
		Expect(store.Get(claim.UID)).To(Equal(record))

		mockHost.EXPECT().GetDriverByBusAndDevice(vfioAddr).Return("", nil)
		mockHost.EXPECT().BindDeviceDriver(vfioAddr, cfg).Return("", nil)
		mockHost.EXPECT().GetDriverByBusAndDevice(vfioAddr).Return("vfio-pci", nil)
		fileErr := errors.New("VFIO node not ready")
		mockHost.EXPECT().GetVFIODeviceFile(vfioAddr).Return("", "", fileErr)
		Expect(m.ResumeReservation(ctx, store, claim, record)).To(MatchError(fileErr))
		Expect(store.Get(claim.UID)).To(Equal(record))

		mockHost.EXPECT().GetDriverByBusAndDevice(vfioAddr).Return("vfio-pci", nil)
		mockHost.EXPECT().GetVFIODeviceFile(vfioAddr).Return("/dev/vfio/9", "/dev/vfio/9", nil)
		Expect(m.ResumeReservation(ctx, store, claim, record)).To(Succeed())
		current, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.PreparedBootID).To(Equal(store.BootID()))
		Expect(current.Phase).To(Equal(preparedstate.Prepared))
		Expect(current.Devices[0].OriginalDriver).To(Equal("iavf"))
		Expect(current.Devices[0].ContainerEdits.DeviceNodes[0].Path).To(Equal("/dev/vfio/9"))
		Expect(current.PendingPublications).To(Equal(record.PendingPublications))
		Expect(store.RefreshPrepared(record)).To(MatchError(preparedstate.ErrStalePreparation))

		mockHost.EXPECT().GetDriverByBusAndDevice(vfioAddr).Return("iavf", nil)
		Expect(m.ResumeReservation(ctx, store, claim, current)).To(MatchError(ContainSubstring("no longer matches the binding")))
	})

	It("does not replace an unrelated driver after reboot", func(ctx SpecContext) {
		m, store, claim, record := openPreparedVFIO(ctx, "previous-boot")
		mockHost.EXPECT().GetDriverByBusAndDevice(vfioAddr).Return("igb_uio", nil)
		Expect(m.ResumeReservation(ctx, store, claim, record)).To(MatchError(ContainSubstring("no longer matches the binding")))
		Expect(store.Get(claim.UID)).To(Equal(record))
	})

	It("rejects a prepared claim without a boot ID", func(ctx SpecContext) {
		m, store, claim, record := openPreparedVFIO(ctx, "")
		Expect(m.ResumeReservation(ctx, store, claim, record)).To(MatchError(ContainSubstring("missing its boot ID")))
		Expect(store.Get(claim.UID)).To(Equal(record))
	})

	DescribeTable("recovers an unbound VF after a failed bind", func(ctx SpecContext, retryPrepare bool) {
		const addr = vfioAddr
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		m, claim, record := reserveVFIO(ctx, store)
		cfg := record.Devices[0].Config
		Expect(cfg.Driver).To(Equal("vfio-pci"))
		bindErr := errors.New("bind failed after unbind")
		mockHost.EXPECT().BindDeviceDriver(addr, cfg).Return("iavf", bindErr)
		Expect(m.PrepareReservedClaim(ctx, store, record.Snapshot())).To(MatchError(bindErr))

		mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("", nil)
		if retryPrepare {
			mockHost.EXPECT().BindDeviceDriver(addr, cfg).Return("", nil)
			mockHost.EXPECT().GetVFIODeviceFile(addr).Return("/dev/vfio/7", "/dev/vfio/7", nil)
			Expect(m.ResumeReservation(ctx, store, claim, record)).To(Succeed())
			prepared, err := store.Get(claim.UID)
			Expect(err).NotTo(HaveOccurred())
			Expect(prepared.Phase).To(Equal(preparedstate.Prepared))
			mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("", nil)
			Expect(m.ResumeReservation(ctx, store, claim, prepared)).To(MatchError(ContainSubstring("no longer matches the binding")))

			return
		}
		Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
		teardown, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		mockHost.EXPECT().RestoreDeviceDriver(addr, "iavf").Return(nil)
		Expect(m.ResumeTeardown(ctx, store, teardown)).To(Succeed())
	}, Entry("retries prepare and enforces the prepared binding", true),
		Entry("restores the original driver during teardown", false))

	It("reserves the standalone CNI configuration resolved for the allocated VF", func() {
		ctx := context.Background()
		const addr = "0000:01:00.1"
		nad := &netattdefv1.NetworkAttachmentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "net", Namespace: "default"},
			Spec:       netattdefv1.NetworkAttachmentDefinitionSpec{Config: "null"},
		}
		m := newTestManagerWithK8sClient(nad)
		m.nodeName = "node"
		m.defaultInterfacePrefix = "net"
		m.allocatable = drasriovtypes.AllocatableDevices{"vf1": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributePciAddress: {StringValue: new(addr)},
		}}}
		claim := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "claim-a"},
			Status: resourceapi.ResourceClaimStatus{
				ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod"}},
				Allocation: &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{Driver: consts.DriverName, Device: "vf1", Request: "net"}},
					Config: []resourceapi.DeviceAllocationConfiguration{{Source: resourceapi.AllocationConfigSourceClass,
						DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{
							Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: []byte(`{"apiVersion":"sriovnetwork.k8snetworkplumbingwg.io/v1alpha1","kind":"VfConfig","netAttachDefName":"net"}`)},
						}},
					}},
				}},
			},
		}
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		store := newTestPreparedStore(path)
		DeferCleanup(store.Close)
		sibling := kubeletplugin.NamespacedObject{UID: "claim-b", NamespacedName: k8stypes.NamespacedName{Name: "sibling", Namespace: "default"}}
		Expect(store.Reserve(testReservationIdentity, sibling, "pod", drasriovtypes.PreparedDevices{{PciAddress: "0000:01:00.2", IfName: "net0"}})).To(Succeed())
		mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("iavf", nil).Times(2)
		Expect(m.InspectAndReserveClaim(ctx, store, claim)).To(MatchError(ContainSubstring("got null")))
		_, err := store.Get(claim.UID)
		Expect(err).To(MatchError(preparedstate.ErrClaimNotFound))
		Expect(m.k8sClient.Get(ctx, crclient.ObjectKeyFromObject(nad), nad)).To(Succeed())
		nad.Spec.Config = `{"type":"sriov","vlan":101}`
		Expect(m.k8sClient.Update(ctx, nad)).To(Succeed())
		Expect(m.InspectAndReserveClaim(ctx, store, claim)).To(Succeed())
		reserved, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		otherNode := *reserved
		otherNode.Identity.NodeName = "other-node"
		mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("iavf", nil)
		Expect(m.ResumeReservation(ctx, store, claim, &otherNode)).To(MatchError(ContainSubstring("different node or network owner")))

		nad.Spec.Config = `{"vlan": 102,"type":"sriov"}`
		Expect(m.k8sClient.Update(ctx, nad)).To(Succeed())
		mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("iavf", nil)
		err = m.ResumeReservation(ctx, store, claim, reserved)
		Expect(err).To(MatchError(ContainSubstring("cannot resume prepare")))
		Expect(err.Error()).To(ContainSubstring("NAD or policy"))
		Expect(err.Error()).To(ContainSubstring("restore the original configuration"))
		Expect(err.Error()).To(ContainSubstring("recreate the pod"))
		Expect(store.Get(claim.UID)).To(Equal(reserved))

		nad.Spec.Config = `{"type":"sriov","vlan":101}`
		Expect(m.k8sClient.Update(ctx, nad)).To(Succeed())
		m.cdi, err = cdi.NewHandler(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("iavf", nil)
		Expect(m.ResumeReservation(ctx, store, claim, reserved)).To(Succeed())
		Expect(store.Close()).To(Succeed())
		Expect(m.k8sClient.Delete(ctx, nad)).To(Succeed())

		reopened, err := preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(reopened.Close)
		record, err := reopened.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Devices).To(HaveLen(1))
		mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("iavf", nil)
		Expect(m.ResumeReservation(ctx, reopened, claim, record)).To(Succeed())
		Expect(record.Devices[0].IfName).To(Equal("net1"))
		Expect(record.Devices[0].DeviceAttributes[consts.AttributeInterfaceName].StringValue).To(Equal(new("net1")))
		Expect(record.Devices[0].NetAttachDefConfig).To(MatchJSON(`{"type":"sriov","vlan":101,"deviceID":"0000:01:00.1"}`))
	})

	It("keeps an explicit standalone interface name available for its VF", func() {
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		m := &Manager{defaultInterfacePrefix: "net"}
		claim := kubeletplugin.NamespacedObject{UID: "claim-a", NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "first"}}
		devices := drasriovtypes.PreparedDevices{
			{PciAddress: "0000:01:00.1", DeviceAttributes: map[string]resourceapi.DeviceAttribute{}},
			{PciAddress: "0000:01:00.2", IfName: "net0"},
		}
		Expect(m.reserveStandaloneDevices(store, testReservationIdentity, claim, "pod", devices)).To(Succeed())
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Devices[0].IfName).To(Equal("net1"))
		Expect(record.Devices[1].IfName).To(Equal("net0"))

		sibling := kubeletplugin.NamespacedObject{UID: "claim-b", NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "second"}}
		conflict := drasriovtypes.PreparedDevices{{PciAddress: "0000:01:00.3", IfName: "net0"}}
		Expect(m.reserveStandaloneDevices(store, testReservationIdentity, sibling, "pod", conflict)).To(MatchError(ContainSubstring(`interface name "net0" is already reserved`)))
		_, err = store.Get(sibling.UID)
		Expect(err).To(MatchError(preparedstate.ErrClaimNotFound))
	})

	It("reserves distinct interface names for successive claims in the same pod", func() {
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		manager := &Manager{defaultInterfacePrefix: "net"}
		for i, name := range []string{"first", "second"} {
			claim := kubeletplugin.NamespacedObject{
				NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: name},
				UID:            k8stypes.UID(name),
			}
			devices := drasriovtypes.PreparedDevices{{
				PciAddress:       fmt.Sprintf("0000:01:00.%d", i),
				DeviceAttributes: map[string]resourceapi.DeviceAttribute{},
			}}
			Expect(manager.reserveStandaloneDevices(store, testReservationIdentity, claim, "pod", devices)).To(Succeed())
		}

		claims, err := store.ClaimsForPod("pod")
		Expect(err).NotTo(HaveOccurred())
		var names []string
		for _, claim := range claims {
			Expect(claim.Devices).To(HaveLen(1))
			names = append(names, claim.Devices[0].IfName)
		}
		Expect(names).To(ConsistOf("net0", "net1"))
	})

	newReservationManager := func(dir string, files *fakeDeviceInfoUtils) *Manager {
		handler, err := cdi.NewHandler(dir)
		Expect(err).NotTo(HaveOccurred())
		return &Manager{cdi: handler, deviceInfoStore: files}
	}

	DescribeTable("checks host bindings during teardown only for requested driver changes", func(ctx SpecContext, present bool, requested string, removed bool) {
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		manager := newReservationManager(GinkgoT().TempDir(), &fakeDeviceInfoUtils{})
		claim := kubeletplugin.NamespacedObject{NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "net"}, UID: "claim-a"}
		const addr = "0000:01:00.1"
		vf := &drasriovtypes.PreparedDevice{PciAddress: addr, OriginalDriver: "iavf", Config: &configapi.VfConfig{Driver: requested}}
		vf.Device.DeviceName = "vf"
		Expect(store.Reserve(testReservationIdentity, claim, "pod", drasriovtypes.PreparedDevices{vf})).To(Succeed())
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
		record, err = store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())

		if present {
			manager.allocatable = drasriovtypes.AllocatableDevices{"vf": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				consts.AttributePciAddress: {StringValue: new(addr)},
			}}}
		}
		if removed {
			gone := fmt.Errorf("inspect PCI device %s: %w", addr, os.ErrNotExist)
			mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("", gone)
		} else {
			mockHost.EXPECT().GetDriverByBusAndDevice(addr).Return("igb_uio", nil).AnyTimes()
		}
		err = manager.ResumeTeardown(ctx, store, record)
		if requested == "" || removed {
			Expect(err).NotTo(HaveOccurred())
			Expect(store.Get(claim.UID)).Error().To(MatchError(preparedstate.ErrClaimNotFound))
			return
		}
		if present {
			Expect(err).To(MatchError(ContainSubstring("unexpected binding")))
		} else {
			Expect(err).To(MatchError(ContainSubstring("cannot confirm PCI identity")))
		}
		Expect(store.Get(claim.UID)).To(Equal(record))
	},
		Entry("releases a missing VF without a driver request", false, "", false),
		Entry("releases a rebound VF without a driver request", true, "", false),
		Entry("retains an unlisted VF requiring restoration", false, "vfio-pci", false),
		Entry("retains an unexpectedly rebound VF requiring restoration", true, "vfio-pci", false),
		Entry("releases a VF removed from the host despite a driver request", false, "vfio-pci", true),
	)

	It("retries a failed device-info write from the saved reservation after reopen", func() {
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		store := newTestPreparedStore(path)
		DeferCleanup(store.Close)
		claim := kubeletplugin.NamespacedObject{NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "net"}, UID: "claim-a"}
		const addr = "0000:01:00.1"
		devices := drasriovtypes.PreparedDevices{
			{PciAddress: addr, MultusResourceName: "example.com/net", MultusDeviceID: "vf-one"},
			{PciAddress: "0000:01:00.2"},
		}
		for i, vf := range devices {
			vf.Config = &configapi.VfConfig{}
			vf.Device.DeviceName = fmt.Sprintf("vf-%d", i)
			vf.DeviceAttributes = map[string]resourceapi.DeviceAttribute{consts.AttributePciAddress: {StringValue: &vf.PciAddress}}
		}
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", devices)).To(Succeed())
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		saveErr := errors.New("device-info write failed")
		files := &fakeDeviceInfoUtils{saveErrs: []error{saveErr}}
		manager := newReservationManager(GinkgoT().TempDir(), files)
		write := func(snapshot preparedstate.ClaimSnapshot) error {
			return manager.FinishReservedPrepare(context.Background(), store, snapshot)
		}
		mockHost.EXPECT().GetRDMADevicesForPCI(addr).Return(nil).Times(2)
		Expect(write(record.Snapshot())).To(MatchError(saveErr))
		Expect(store.Close()).To(Succeed())
		store, err = preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(store.Close)
		Expect(store.Get(claim.UID)).To(Equal(record))
		Expect(write(record.Snapshot())).To(Succeed())
		prepared, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(prepared.Phase).To(Equal(preparedstate.Prepared))

		Expect(store.BeginUnprepare(prepared.Snapshot())).To(Succeed())
		Expect(write(record.Snapshot())).To(MatchError(preparedstate.ErrStalePreparation))
		current, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(write(current.Snapshot())).To(HaveOccurred())
		Expect(files.cleanCalls).To(HaveLen(2))
		Expect(files.saveCalls).To(HaveLen(2))
		for _, call := range files.saveCalls {
			Expect(call.resourceName).To(Equal("example.com/net"))
			Expect(call.deviceID).To(Equal("vf-one"))
			Expect(call.devInfo.Pci.PciAddress).To(Equal(addr))
		}
	})

	It("retains the reservation and retries partial device-info cleanup after reopen", func() {
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		store := newTestPreparedStore(path)
		DeferCleanup(store.Close)
		claim := kubeletplugin.NamespacedObject{NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "net"}, UID: "claim-a"}
		const resource = "example.com/net"
		devices := drasriovtypes.PreparedDevices{
			{Config: &configapi.VfConfig{}, PciAddress: "0000:01:00.1", MultusResourceName: resource, MultusDeviceID: "vf-one"},
			{Config: &configapi.VfConfig{}, PciAddress: "0000:01:00.2", MultusResourceName: resource, MultusDeviceID: "vf-two"},
			{Config: &configapi.VfConfig{}, PciAddress: "0000:01:00.3"},
		}
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", devices)).To(Succeed())
		cleanErr := errors.New("remove failed")
		files := &fakeDeviceInfoUtils{cleanErrs: []error{nil, cleanErr}}
		manager := newReservationManager(GinkgoT().TempDir(), files)
		clean := func(record *preparedstate.ClaimRecord) error {
			return manager.FinishReservedUnprepare(context.Background(), store, record.Snapshot())
		}
		preparing, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(clean(preparing)).To(HaveOccurred())
		Expect(store.BeginUnprepare(preparing.Snapshot())).To(Succeed())
		Expect(clean(preparing)).To(MatchError(preparedstate.ErrStalePreparation))
		Expect(files.cleanCalls).To(BeEmpty())

		teardown, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(clean(teardown)).To(MatchError(cleanErr))
		Expect(store.Close()).To(Succeed())
		store, err = preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(store.Close)
		other := kubeletplugin.NamespacedObject{NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "other"}, UID: "claim-b"}
		Expect(store.Reserve(testReservationIdentity, other, "pod-b", devices)).To(MatchError(preparedstate.ErrDeviceInUse))
		Expect(store.Get(claim.UID)).To(Equal(teardown))
		Expect(clean(teardown)).To(Succeed())
		Expect(store.Reserve(testReservationIdentity, other, "pod-b", devices)).To(Succeed())
		first := deviceInfoCleanCall{resourceName: resource, deviceID: "vf-one"}
		second := deviceInfoCleanCall{resourceName: resource, deviceID: "vf-two"}
		Expect(files.cleanCalls).To(Equal([]deviceInfoCleanCall{first, second, first, second}))
	})

	It("writes preparation artifacts only after the requested binding succeeds", func() {
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		dir := GinkgoT().TempDir()
		files := &fakeDeviceInfoUtils{}
		manager := newReservationManager(dir, files)
		claim := kubeletplugin.NamespacedObject{UID: "claim-a", NamespacedName: k8stypes.NamespacedName{Name: "net", Namespace: "default"}}
		const addr = "0000:01:00.1"
		vf := &drasriovtypes.PreparedDevice{
			PciAddress: addr, Config: &configapi.VfConfig{Driver: "vfio-pci"}, OriginalDriver: "iavf",
			MultusResourceName: "example.com/net", MultusDeviceID: "vf-one",
			DeviceAttributes: map[string]resourceapi.DeviceAttribute{consts.AttributePciAddress: {StringValue: new(addr)}},
		}
		vf.Device.DeviceName = "vf-one"
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", drasriovtypes.PreparedDevices{vf})).To(Succeed())
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		prepare := func() error {
			return manager.PrepareReservedClaim(context.Background(), store, record.Snapshot())
		}
		bindErr := errors.New("VF binding failed")
		mockHost.EXPECT().BindDeviceDriver(addr, vf.Config).Return("", bindErr)
		Expect(prepare()).To(MatchError(bindErr))
		Expect(store.Get(claim.UID)).To(Equal(record))
		Expect(files.saveCalls).To(BeEmpty())
		Expect(files.cleanCalls).To(BeEmpty())
		Expect(os.ReadDir(dir)).To(BeEmpty())

		gomock.InOrder(
			mockHost.EXPECT().BindDeviceDriver(addr, vf.Config).Return("iavf", nil),
			mockHost.EXPECT().GetRDMADevicesForPCI(addr).Return(nil),
			mockHost.EXPECT().GetVFIODeviceFile(addr).Return("/dev/vfio/7", "/dev/vfio/7", nil),
		)
		Expect(prepare()).To(Succeed())
		Expect(files.saveCalls).To(HaveLen(1))
		Expect(os.ReadDir(dir)).To(HaveLen(2))
		prepared, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(prepared.Phase).To(Equal(preparedstate.Prepared))
		Expect(prepared.Revision).To(Equal(record.Revision + 1))
	})

	It("retries claim CDI creation from the reservation after a VFIO lookup fails", func() {
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		dir := GinkgoT().TempDir()
		manager := newReservationManager(dir, &fakeDeviceInfoUtils{})
		claim := kubeletplugin.NamespacedObject{UID: "claim-a", NamespacedName: k8stypes.NamespacedName{Name: "net", Namespace: "default"}}
		const addr = "0000:01:00.1"
		vf := &drasriovtypes.PreparedDevice{
			PciAddress:       addr,
			Config:           &configapi.VfConfig{Driver: "vfio-pci"},
			DeviceAttributes: map[string]resourceapi.DeviceAttribute{consts.AttributePciAddress: {StringValue: new(addr)}},
		}
		vf.Device.DeviceName = "vf-one"
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", drasriovtypes.PreparedDevices{vf})).To(Succeed())
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		write := func() error {
			return manager.FinishReservedPrepare(context.Background(), store, record.Snapshot())
		}

		mockHost.EXPECT().GetVFIODeviceFile(addr).Return("", "", os.ErrNotExist)
		Expect(write()).To(MatchError(os.ErrNotExist))
		Expect(store.Get(claim.UID)).To(Equal(record))
		Expect(filepath.Glob(filepath.Join(dir, "*"))).To(BeEmpty())
		mockHost.EXPECT().GetVFIODeviceFile(addr).Return("/dev/vfio/7", "/dev/vfio/7", nil)
		Expect(write()).To(Succeed())
		paths, err := filepath.Glob(filepath.Join(dir, "*claim-a*"))
		Expect(err).NotTo(HaveOccurred())
		Expect(paths).To(HaveLen(1))
		spec, err := cdiapi.ReadSpec(paths[0], 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(spec.Spec.Devices).To(HaveLen(1))
		entry := spec.Spec.Devices[0]
		Expect(entry.Name).To(Equal("claim-a-vf-one"))
		Expect(entry.ContainerEdits.Env).To(ContainElement("SRIOVNETWORK_VF_DEVICE_vf_one=" + addr))
		Expect(entry.ContainerEdits.DeviceNodes).To(ContainElement(&cdispec.DeviceNode{Path: "/dev/vfio/7", HostPath: "/dev/vfio/7", Type: "c"}))
		prepared, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(prepared.Phase).To(Equal(preparedstate.Prepared))
		Expect(write()).To(MatchError(preparedstate.ErrStalePreparation))
	})

	It("removes only the target claim CDI spec", func() {
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		dir := GinkgoT().TempDir()
		manager := newReservationManager(dir, &fakeDeviceInfoUtils{})
		const podUID = "pod-a"
		createClaimSpec := func(uid k8stypes.UID, addr string) {
			claim := kubeletplugin.NamespacedObject{NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: string(uid)}, UID: uid}
			device := &drasriovtypes.PreparedDevice{ClaimNamespacedName: claim, PodUID: podUID, PciAddress: addr, Config: &configapi.VfConfig{}}
			device.Device.DeviceName = "net"
			device.ContainerEdits = &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{Env: []string{"TEST_NET=1"}}}
			devices := drasriovtypes.PreparedDevices{device}
			Expect(store.Reserve(testReservationIdentity, claim, podUID, devices)).To(Succeed())
			Expect(manager.cdi.CreateClaimSpecFile(uid, devices)).To(Succeed())
		}
		createClaimSpec("claim-b", "0000:01:00.2")
		Expect(manager.cdi.CreateGlobalPodSpecFile(podUID, []string{"0000:01:00.1", "0000:01:00.2"})).To(Succeed())
		survivors, err := filepath.Glob(filepath.Join(dir, "*"))
		Expect(err).NotTo(HaveOccurred())
		Expect(survivors).To(HaveLen(2))

		createClaimSpec("claim-a", "0000:01:00.1")
		record, err := store.Get("claim-a")
		Expect(err).NotTo(HaveOccurred())
		finish := func() error {
			return manager.FinishReservedUnprepare(context.Background(), store, record.Snapshot())
		}
		Expect(finish()).To(HaveOccurred())
		Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
		Expect(finish()).To(MatchError(preparedstate.ErrStalePreparation))
		Expect(filepath.Glob(filepath.Join(dir, "*"))).To(HaveLen(3))

		record, err = store.Get(record.ClaimUID)
		Expect(err).NotTo(HaveOccurred())
		Expect(finish()).To(Succeed())
		Expect(filepath.Glob(filepath.Join(dir, "*"))).To(Equal(survivors))
		_, err = store.Get(record.ClaimUID)
		Expect(err).To(MatchError(preparedstate.ErrClaimNotFound))
	})

	It("rebuilds shared pod CDI from surviving reservations", func() {
		store := newTestPreparedStore(filepath.Join(GinkgoT().TempDir(), "prepared-state.db"))
		DeferCleanup(store.Close)
		dir := GinkgoT().TempDir()
		handler, err := cdi.NewHandler(dir)
		Expect(err).NotTo(HaveOccurred())
		manager := &Manager{cdi: handler}
		const podUID = "pod-a"
		reserve := func(uid k8stypes.UID, address string) *preparedstate.ClaimRecord {
			claim := kubeletplugin.NamespacedObject{NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: string(uid)}, UID: uid}
			Expect(store.Reserve(testReservationIdentity, claim, podUID, drasriovtypes.PreparedDevices{{PciAddress: address}})).To(Succeed())
			record, err := store.Get(uid)
			Expect(err).NotTo(HaveOccurred())
			return record
		}
		expectPodAddresses := func(addresses string) {
			paths, err := filepath.Glob(filepath.Join(dir, "*"))
			Expect(err).NotTo(HaveOccurred())
			Expect(paths).To(HaveLen(1))
			spec, err := cdiapi.ReadSpec(paths[0], 0)
			Expect(err).NotTo(HaveOccurred())
			Expect(spec.Spec.Devices).To(HaveLen(1))
			Expect(spec.Spec.Devices[0].Name).To(Equal(podUID))
			Expect(spec.Spec.Devices[0].ContainerEdits.Env).To(Equal([]string{"SRIOVNETWORK_PCI_ADDRESSES=" + addresses}))
		}
		a := reserve("claim-a", "0000:01:00.1")
		b := reserve("claim-b", "0000:01:00.2")
		Expect(store.MarkPrepared(b.Snapshot(), b.Devices)).To(Succeed())
		Expect(manager.RebuildReservedPodSpec(store, podUID)).To(Succeed())
		expectPodAddresses("0000:01:00.1,0000:01:00.2")

		Expect(store.BeginUnprepare(a.Snapshot())).To(Succeed())
		Expect(manager.RebuildReservedPodSpec(store, podUID)).To(Succeed())
		expectPodAddresses("0000:01:00.2")

		b, err = store.Get(b.ClaimUID)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.BeginUnprepare(b.Snapshot())).To(Succeed())
		for range 2 {
			Expect(manager.RebuildReservedPodSpec(store, podUID)).To(Succeed())
			Expect(filepath.Glob(filepath.Join(dir, "*"))).To(BeEmpty())
		}
	})

	It("holds VFs across restart when shared pod CDI cleanup fails", func() {
		dbPath := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		store := newTestPreparedStore(dbPath)
		DeferCleanup(store.Close)
		dir := GinkgoT().TempDir()
		handler, err := cdi.NewHandler(dir)
		Expect(err).NotTo(HaveOccurred())
		files := &fakeDeviceInfoUtils{}
		manager := &Manager{cdi: handler, deviceInfoStore: files}
		claim := kubeletplugin.NamespacedObject{UID: "claim-a", NamespacedName: k8stypes.NamespacedName{Name: "net", Namespace: "default"}}
		const addr = "0000:01:00.1"
		vf := &drasriovtypes.PreparedDevice{
			PciAddress: addr, Config: &configapi.VfConfig{Driver: "vfio-pci"}, OriginalDriver: "iavf",
			MultusResourceName: "example.com/net", MultusDeviceID: "vf-one",
			ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{Env: []string{"TEST_NET=1"}}},
		}
		vf.Device.DeviceName = "vf-one"
		devices := drasriovtypes.PreparedDevices{vf}
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", devices)).To(Succeed())
		Expect(handler.CreateGlobalPodSpecFile("pod-a", []string{addr})).To(Succeed())
		entries, err := os.ReadDir(dir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		podSpec := filepath.Join(dir, entries[0].Name())
		Expect(handler.CreateClaimSpecFile(claim.UID, devices)).To(Succeed())

		// A nonempty directory at the pod spec path makes removal fail even as root.
		Expect(os.Remove(podSpec)).To(Succeed())
		Expect(os.Mkdir(podSpec, 0700)).To(Succeed())
		blocker := filepath.Join(podSpec, "blocker")
		Expect(os.WriteFile(blocker, nil, 0600)).To(Succeed())
		record, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
		teardown, err := store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		finish := func() error {
			return manager.FinishReservedUnprepare(context.Background(), store, teardown.Snapshot())
		}
		mockHost.EXPECT().RestoreDeviceDriver(addr, "iavf").Return(nil).Times(2)
		Expect(finish()).To(MatchError(ContainSubstring("rebuild CDI spec for pod")))
		Expect(os.ReadDir(dir)).To(HaveLen(1))
		Expect(files.cleanCalls).To(HaveLen(1))
		Expect(store.Close()).To(Succeed())
		store, err = preparedstate.Open(dbPath)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(store.Close)
		Expect(store.Get(claim.UID)).To(Equal(teardown))
		other := claim
		other.UID = "claim-b"
		Expect(store.Reserve(testReservationIdentity, other, "pod-b", devices)).To(MatchError(preparedstate.ErrDeviceInUse))

		Expect(os.Remove(blocker)).To(Succeed())
		Expect(os.Remove(podSpec)).To(Succeed())
		Expect(handler.CreateGlobalPodSpecFile("pod-a", []string{addr})).To(Succeed())
		Expect(finish()).To(Succeed())
		Expect(os.ReadDir(dir)).To(BeEmpty())
		_, err = store.Get(claim.UID)
		Expect(err).To(MatchError(preparedstate.ErrClaimNotFound))
		Expect(store.Reserve(testReservationIdentity, other, "pod-b", devices)).To(Succeed())
	})

	Context("restoring bindings during unprepare", func() {
		var manager *Manager
		var record preparedstate.ClaimRecord
		var store *preparedstate.Store

		BeforeEach(func() {
			manager = newReservationManager(GinkgoT().TempDir(), &fakeDeviceInfoUtils{})
			cfg := &configapi.VfConfig{Driver: "vfio-pci"}
			record = preparedstate.ClaimRecord{
				Version: preparedstate.RecordVersion, ClaimUID: "claim-a", PodUID: "pod-a",
				Phase: preparedstate.Unpreparing, Incarnation: "prep-a", Revision: 2,
				Devices: drasriovtypes.PreparedDevices{
					{PciAddress: "0000:01:00.1", Config: cfg, OriginalDriver: "iavf"},
					{PciAddress: "0000:01:00.2", Config: cfg, OriginalDriverInspected: true},
					{PciAddress: "0000:01:00.3", Config: &configapi.VfConfig{}},
				},
			}
		})

		// Each case installs the record it expects recovery to find on disk.
		openStore := func() {
			path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
			db, err := bolt.Open(path, 0600, nil)
			Expect(err).NotTo(HaveOccurred())
			data, err := json.Marshal(record)
			Expect(err).NotTo(HaveOccurred())
			Expect(db.Update(func(tx *bolt.Tx) error {
				bucket, err := tx.CreateBucket([]byte("claims"))
				if err != nil {
					return err
				}
				return bucket.Put([]byte(record.ClaimUID), data)
			})).To(Succeed())
			Expect(db.Close()).To(Succeed())
			store, err = preparedstate.Open(path)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				Expect(store.Close()).To(Succeed())
			})
		}
		restore := func() error {
			return manager.FinishReservedUnprepare(context.Background(), store, record.Snapshot())
		}

		It("restores only the verified VF when another VF is absent", func(ctx SpecContext) {
			record.Devices[0].Device.DeviceName = "vf"
			record.Devices[1].Device.DeviceName = "gone"
			openStore()
			manager.allocatable = drasriovtypes.AllocatableDevices{"vf": {Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				consts.AttributePciAddress: {StringValue: &record.Devices[0].PciAddress},
			}}}
			mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.1").Return("vfio-pci", nil)
			mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.2").Return("", os.ErrNotExist)
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "iavf").Return(nil)
			Expect(manager.ResumeTeardown(ctx, store, &record)).To(Succeed())
			Expect(store.Get(record.ClaimUID)).Error().To(MatchError(preparedstate.ErrClaimNotFound))
		})

		DescribeTable("checks VF presence after a failed restore", func(inspectErr error, released bool) {
			openStore()
			restoreErr := errors.New("bind failed")
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "iavf").Return(restoreErr)
			mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.1").Return("", inspectErr)
			if released {
				mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.2", "").Return(nil)
				Expect(restore()).To(Succeed())
				Expect(store.Get(record.ClaimUID)).Error().To(MatchError(preparedstate.ErrClaimNotFound))
				return
			}
			Expect(restore()).To(MatchError(restoreErr))
			Expect(store.Get(record.ClaimUID)).To(Equal(&record))
		},
			Entry("continues when the VF disappeared", os.ErrNotExist, true),
			Entry("retains the claim when inspection fails", os.ErrPermission, false),
		)

		It("retains ownership on partial restoration and can retry", func() {
			openStore()
			restoreErr := errors.New("unbind failed")
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.1", "iavf").Return(nil).Times(2)
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.2", "").Return(restoreErr)
			// The VF is still on the host, so the failed restore must be retried.
			mockHost.EXPECT().GetDriverByBusAndDevice("0000:01:00.2").Return("vfio-pci", nil)
			Expect(restore()).To(MatchError(restoreErr))
			other := kubeletplugin.NamespacedObject{
				NamespacedName: k8stypes.NamespacedName{Name: "other", Namespace: "default"}, UID: "other",
			}
			Expect(store.Reserve(testReservationIdentity, other, "pod-b", record.Devices)).To(MatchError(preparedstate.ErrDeviceInUse))
			mockHost.EXPECT().RestoreDeviceDriver("0000:01:00.2", "").Return(nil)
			Expect(store.Get(record.ClaimUID)).To(Equal(&record))
			Expect(restore()).To(Succeed())
			Expect(store.Reserve(testReservationIdentity, other, "pod-b", record.Devices)).To(Succeed())
		})

		It("rejects an unknown original binding before changing any VF", func() {
			record.Devices[1].OriginalDriverInspected = false
			openStore()
			Expect(restore()).To(MatchError(ContainSubstring("original driver binding is unknown")))
		})

		It("waits for detach before restoring a binding", func() {
			record.Attachments = []preparedstate.Attachment{{Phase: preparedstate.DeletePending}}
			openStore()
			Expect(restore()).To(MatchError(ContainSubstring("still has 1 attachments")))
		})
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
		config := configapi.DefaultVfConfig()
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

		mockHost.EXPECT().GetDriverByBusAndDevice(gomock.Any()).Return("iavf", nil).Times(2)
		var binds []string
		mockHost.EXPECT().BindDeviceDriver(gomock.Any(), gomock.Any()).DoAndReturn(func(pci string, _ *configapi.VfConfig) (string, error) {
			binds = append(binds, pci)
			return "iavf", nil
		}).AnyTimes()
		_, err = m.resolveReservation(ctx, claim)
		Expect(err).To(MatchError(ContainSubstring("missing-rail")))
		Expect(binds).To(BeEmpty(), "a later NAD failure must occur before the first bind")
	},
		Entry("in STANDALONE", consts.ConfigurationModeStandalone),
		Entry("in MULTUS", consts.ConfigurationModeMultus),
	)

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

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), nonRdmaDevice.Attributes[consts.AttributeRDMACapable].BoolValue, "0000:08:00.1", "device-1")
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

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo.Attributes[consts.AttributeRDMACapable].BoolValue, pciAddress, deviceName)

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

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo.Attributes[consts.AttributeRDMACapable].BoolValue, pciAddress, deviceName)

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

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo.Attributes[consts.AttributeRDMACapable].BoolValue, pciAddress, deviceName)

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

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo.Attributes[consts.AttributeRDMACapable].BoolValue, pciAddress, deviceName)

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

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo.Attributes[consts.AttributeRDMACapable].BoolValue, pciAddress, deviceName)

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

			deviceNodes, envs, err := manager.handleRDMADevice(context.Background(), deviceInfo.Attributes[consts.AttributeRDMACapable].BoolValue, pciAddress, deviceName)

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
			res := &resourceapi.DeviceRequestAllocationResult{Device: "devA", Pool: "pool1", Request: "req1"}
			mockHost.EXPECT().GetDriverByBusAndDevice("0000:00:00.1").Return("iavf", nil)

			pd := resolveTestVF(context.Background(), s, claim, cfg, *res)
			Expect(pd).ToNot(BeNil())
			Expect(pd.IfName).To(Equal(""))
			// NetAttachDefConfig should be empty
			Expect(pd.NetAttachDefConfig).To(BeEmpty())
		})

		DescribeTable("sets the effective NAD in the STANDALONE configuration and CDI environment", func(configuredName, deviceNamespace, want, wantNamespace string) {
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
			cfg := &configapi.VfConfig{NetAttachDefName: configuredName}
			if configuredName != "" {
				cfg.NetAttachDefNamespace = "fabric"
			}
			res := &resourceapi.DeviceRequestAllocationResult{Device: "devA", Pool: "pool1", Request: "req1"}
			mockHost.EXPECT().GetDriverByBusAndDevice("0000:00:00.1").Return("iavf", nil)

			pd := resolveTestVF(context.Background(), s, claim, cfg, *res)
			Expect(pd).ToNot(BeNil())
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
	var cfg *configapi.VfConfig
	BeforeEach(func() {
		scheme := runtime.NewScheme()
		Expect(netattdefv1.AddToScheme(scheme)).To(Succeed())
		net := &netattdefv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "rail", Namespace: "fabric", UID: "nad-uid", Annotations: map[string]string{consts.MultusResourceNameAnnotation: resource}}}
		m = &Manager{configurationMode: string(consts.ConfigurationModeMultus), k8sClient: flags.ClientSets{Client: crfake.NewClientBuilder().WithScheme(scheme).WithObjects(net).Build()}}
		vf = resourceapi.Device{Name: "vf", Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributeNetAttachDefName:      {StringValue: ptr.To("rail")},
			consts.AttributeNetAttachDefNamespace: {StringValue: ptr.To("fabric")},
		}}
		cfg = configapi.DefaultVfConfig()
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
		cfg = &configapi.VfConfig{Driver: "vfio-pci"}
		if configuredNAD != "" {
			cfg.NetAttachDefName = configuredNAD
			cfg.NetAttachDefNamespace = "fabric"
		}

		mock.EXPECT().GetDriverByBusAndDevice(pci).Return("iavf", nil)
		mock.EXPECT().GetVFIODeviceFile(pci).Return("/dev/vfio/1", "/dev/vfio/1", nil)

		claim := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "tenant", UID: "claim"},
			Status:     resourceapi.ResourceClaimStatus{ReservedFor: []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", UID: "pod"}}},
		}
		prepared := resolveTestVF(ctx, m, claim, cfg, resourceapi.DeviceRequestAllocationResult{Device: "vf", Request: "req1", Pool: "pool1"})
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
	It("merges class and claim network configuration and blocks claim redirects", func() {
		params := func(source resourceapi.AllocationConfigSource, requests []string, cfg *configapi.VfConfig) resourceapi.DeviceAllocationConfiguration {
			raw, err := json.Marshal(cfg)
			Expect(err).NotTo(HaveOccurred())
			return resourceapi.DeviceAllocationConfiguration{Source: source, Requests: requests, DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: raw}}}}
		}
		class := configapi.DefaultVfConfig()
		class.NetAttachDefName = "rail"
		class.AddVhostMount = true
		claim := configapi.DefaultVfConfig()
		claim.IfName = "net2"
		results := []resourceapi.DeviceRequestAllocationResult{{Driver: consts.DriverName, Request: "nic/first"}}
		eligible := sets.New("nic/first")
		for _, requests := range [][]string{nil, {"nic"}} {
			alloc := []resourceapi.DeviceAllocationConfiguration{params(resourceapi.AllocationConfigSourceClass, requests, class), params(resourceapi.AllocationConfigSourceClaim, []string{"nic/first"}, claim)}
			configs, err := getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "tenant")
			Expect(err).NotTo(HaveOccurred())
			got := configs["nic/first"]
			Expect(got.NetAttachDefName).To(Equal("rail"))
			Expect(got.IfName).To(Equal("net2"))
			Expect(got.AddVhostMount).To(BeTrue())
		}
		// A claim may repeat the NAD named by its class, and may name one when
		// the class names none.
		claim.NetAttachDefName, claim.Driver = "rail", "vfio-pci"
		alloc := []resourceapi.DeviceAllocationConfiguration{
			params(resourceapi.AllocationConfigSourceClass, []string{"nic"}, class),
			params(resourceapi.AllocationConfigSourceClaim, nil, claim),
		}
		configs, err := getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "tenant")
		Expect(err).NotTo(HaveOccurred())
		Expect(configs["nic/first"].NetAttachDefName).To(Equal("rail"))
		Expect(configs["nic/first"].Driver).To(Equal("vfio-pci"))
		configs, err = getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, []resourceapi.DeviceAllocationConfiguration{params(resourceapi.AllocationConfigSourceClaim, nil, claim)}, eligible, results, "tenant")
		Expect(err).NotTo(HaveOccurred())
		Expect(configs["nic/first"].NetAttachDefName).To(Equal("rail"))
		// A claim must not redirect the NAD selected by its class.
		claim.NetAttachDefNamespace = "untrusted"
		alloc[1] = params(resourceapi.AllocationConfigSourceClaim, nil, claim)
		_, err = getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "tenant")
		Expect(err).To(MatchError(ContainSubstring(`claim network conflicts with the DeviceClass network for request "nic/first"`)))
		Expect(err.Error()).NotTo(ContainSubstring("untrusted"))
		claim.NetAttachDefName, claim.NetAttachDefNamespace = "other", ""
		alloc[1] = params(resourceapi.AllocationConfigSourceClaim, nil, claim)
		_, err = getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "tenant")
		Expect(err).To(MatchError(ContainSubstring("conflicts with the DeviceClass network")))
		// A claim that names the class NAD with the claim's own namespace
		// resolves to the same reference the class selects implicitly.
		claim.NetAttachDefName, claim.NetAttachDefNamespace = "rail", "tenant"
		alloc[1] = params(resourceapi.AllocationConfigSourceClaim, nil, claim)
		configs, err = getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "tenant")
		Expect(err).NotTo(HaveOccurred())
		Expect(configs["nic/first"].NetAttachDefName).To(Equal("rail"))
		Expect(configs["nic/first"].NetAttachDefNamespace).To(Equal("tenant"))
		// A claim that repeats the class NAD name without a namespace must not
		// redirect a class-selected namespace to the claim's own.
		namespaced := configapi.DefaultVfConfig()
		namespaced.NetAttachDefName, namespaced.NetAttachDefNamespace = "rail", "fabric"
		claim.NetAttachDefName, claim.NetAttachDefNamespace = "rail", ""
		alloc = []resourceapi.DeviceAllocationConfiguration{
			params(resourceapi.AllocationConfigSourceClass, []string{"nic"}, namespaced),
			params(resourceapi.AllocationConfigSourceClaim, nil, claim),
		}
		_, err = getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "tenant")
		Expect(err).To(MatchError(ContainSubstring("conflicts with the DeviceClass network")))
		configs, err = getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "fabric")
		Expect(err).NotTo(HaveOccurred(), "the same reference resolves in the claim's own namespace")
		Expect(configs["nic/first"].NetAttachDefName).To(Equal("rail"))

		// Without a class mapping, a later request-specific claim config wins.
		claim.NetAttachDefName = "later-rail"
		claim.AddVhostMount = true
		class.AddVhostMount = false
		alloc = []resourceapi.DeviceAllocationConfiguration{
			params(resourceapi.AllocationConfigSourceClaim, nil, class),
			params(resourceapi.AllocationConfigSourceClaim, []string{"nic/first"}, claim),
		}
		configs, err = getMapOfOpaqueDeviceConfigForDevice(context.Background(), configapi.Decoder, alloc, eligible, results, "tenant")
		Expect(err).NotTo(HaveOccurred())
		Expect(configs["nic/first"].NetAttachDefName).To(Equal("later-rail"))
		Expect(configs["nic/first"].AddVhostMount).To(BeTrue())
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

// The child uses a file as the simulated VF's driver and exits without closing
// bbolt after the bind. The parent then recovers the claim from disk.

var _ = Describe("VF bind recovery", func() {
	It("recovers a reservation after abrupt exit following VF bind", func() {
		const childDir = "DRA_TEST_EXIT_AFTER_BIND_DIR"
		const exitAfterBind = 23
		const pci = "0000:01:00.1"
		claim := kubeletplugin.NamespacedObject{
			NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "network"},
			UID:            "claim-a",
		}
		if dir := os.Getenv(childDir); dir != "" {
			store, err := preparedstate.Open(filepath.Join(dir, "prepared-state.db"))
			Expect(err).NotTo(HaveOccurred())
			driverPath := filepath.Join(dir, "vf-driver")
			mockHost := mock_host.NewMockInterface(gomock.NewController(GinkgoT()))
			_ = host.GetHelpers() // Initialize the singleton before replacing it in the child.
			host.Helpers = mockHost
			mockHost.EXPECT().BindDeviceDriver(pci, gomock.Any()).DoAndReturn(func(_ string, cfg *configapi.VfConfig) (string, error) {
				before, err := os.ReadFile(driverPath)
				if err != nil {
					return "", err
				}
				return string(before), os.WriteFile(driverPath, []byte(cfg.Driver), 0600)
			})
			record, err := store.Get(claim.UID)
			Expect(err).NotTo(HaveOccurred())
			Expect((&Manager{}).ApplyReservedBindings(store, record.Snapshot())).To(Succeed())
			os.Exit(exitAfterBind)
		}

		dir := GinkgoT().TempDir()
		path := filepath.Join(dir, "prepared-state.db")
		db, err := bolt.Open(path, 0600, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Update(func(tx *bolt.Tx) error {
			_, err := tx.CreateBucket([]byte("claims"))
			return err
		})).NotTo(HaveOccurred())
		Expect(db.Close()).To(Succeed())
		store, err := preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		devices := drasriovtypes.PreparedDevices{{PciAddress: pci, Config: &configapi.VfConfig{Driver: "vfio-pci"},
			OriginalDriver: "iavf", OriginalDriverInspected: true,
			DeviceAttributes:   map[string]resourceapi.DeviceAttribute{consts.AttributePciAddress: {StringValue: new(pci)}},
			MultusResourceName: "example.com/net", MultusDeviceID: "vf-one"}}
		devices[0].Device.DeviceName = "vf-one"
		Expect(store.Reserve(testReservationIdentity, claim, "pod-a", devices)).To(Succeed())
		Expect(store.Close()).To(Succeed())
		driverPath := filepath.Join(dir, "vf-driver")
		Expect(os.WriteFile(driverPath, []byte("iavf"), 0600)).To(Succeed())
		cmd := exec.Command(os.Args[0], "-test.run=^TestDeviceState$", "-ginkgo.focus=recovers a reservation after abrupt exit following VF bind")
		cmd.Env = append(os.Environ(), childDir+"="+dir)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		Expect(errors.As(err, &exit)).To(BeTrue(), string(out))
		Expect(exit.ExitCode()).To(Equal(exitAfterBind))
		binding, err := os.ReadFile(driverPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(binding)).To(Equal("vfio-pci"))

		reopened, err := preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(reopened.Close)
		record, err := reopened.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Phase).To(Equal(preparedstate.Preparing))
		Expect(record.Devices).To(HaveLen(1))
		original, known := record.Devices[0].OriginalBinding()
		Expect(known).To(BeTrue())
		Expect(original).To(Equal("iavf"))

		other := claim
		other.UID, other.Name = "claim-b", "other"
		Expect(reopened.Reserve(testReservationIdentity, other, "pod-b", devices)).To(MatchError(preparedstate.ErrDeviceInUse))

		recoveryHost := mock_host.NewMockInterface(gomock.NewController(GinkgoT()))
		previousHost := host.GetHelpers()
		host.Helpers = recoveryHost
		DeferCleanup(func() { host.Helpers = previousHost })
		manager := &Manager{}
		stale := *record
		stale.Incarnation = "stale"
		Expect(manager.ApplyReservedBindings(reopened, stale.Snapshot())).To(MatchError(preparedstate.ErrStalePreparation))
		// A repeat bind observes the target driver that the child already applied.
		recoveryHost.EXPECT().BindDeviceDriver(pci, record.Devices[0].Config).Return(string(binding), nil)
		Expect(manager.ApplyReservedBindings(reopened, record.Snapshot())).To(Succeed())
		after, err := reopened.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Devices[0].OriginalDriver).To(Equal("iavf"))
		Expect(after.Phase).To(Equal(preparedstate.Preparing))

		specDir := GinkgoT().TempDir()
		manager.cdi, err = cdi.NewHandler(specDir)
		Expect(err).NotTo(HaveOccurred())
		saveErr := errors.New("device-info write failed")
		files := &fakeDeviceInfoUtils{saveErrs: []error{saveErr}}
		manager.deviceInfoStore = files
		finish := func() error {
			return manager.FinishReservedPrepare(context.Background(), reopened, record.Snapshot())
		}
		recoveryHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil).Times(2)
		Expect(finish()).To(MatchError(saveErr))
		pending, err := reopened.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending.Phase).To(Equal(preparedstate.Preparing))
		Expect(pending.Revision).To(Equal(record.Revision))
		recoveryHost.EXPECT().GetVFIODeviceFile(pci).Return("/dev/vfio/7", "/dev/vfio/7", nil)
		Expect(finish()).To(Succeed())
		entries, err := os.ReadDir(specDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(2))
		completed, err := reopened.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(completed.Phase).To(Equal(preparedstate.Prepared))
		Expect(completed.Revision).To(Equal(record.Revision + 1))
	})
})
