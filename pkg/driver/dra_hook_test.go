package driver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jaypipes/ghw/pkg/pci"
	"github.com/jaypipes/pcidb"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/health/grpc_health_v1"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/devicestate"
	mockstate "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/devicestate/mock"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mock_host "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// The prepare path end to end, with the host mocked: discovery finds one PF
// with two VFs, and each claim allocates one of them.
var _ = Describe("ResourceClaim reservations", func() {
	const (
		namespace = "vf-test"
		pfAddress = "0000:01:00.0"
		podUID    = k8stypes.UID("pod-uid")
	)
	vfs := []host.VFInfo{
		{PciAddress: "0000:01:00.1", VFID: 0, DeviceID: "154c"},
		{PciAddress: "0000:01:00.2", VFID: 1, DeviceID: "154c"},
	}
	deviceNames := []string{"0000-01-00-1", "0000-01-00-2"}

	var (
		mockCtrl    *gomock.Controller
		mockHost    *mock_host.MockInterface
		info        *mockstate.MockDeviceInfoStore
		origHelpers host.Interface
		cdiDir      string
		fake        *k8sfake.Clientset
		d           *Driver
	)

	newClaim := func(name, device string) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: k8stypes.UID(name + "-uid")},
			Status: resourceapi.ResourceClaimStatus{
				Allocation: &resourceapi.AllocationResult{
					Devices: resourceapi.DeviceAllocationResult{
						Results: []resourceapi.DeviceRequestAllocationResult{
							{Request: "vf", Driver: consts.DriverName, Pool: "pool-a", Device: device},
						},
					},
				},
				ReservedFor: []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: "pod", UID: podUID}},
			},
		}
	}
	getClaim := func(name string) *resourceapi.ResourceClaim {
		got, err := fake.ResourceV1().ResourceClaims(namespace).Get(context.Background(), name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return got
	}

	BeforeEach(func() {
		mockCtrl = gomock.NewController(GinkgoT())
		mockHost = mock_host.NewMockInterface(mockCtrl)
		_ = host.GetHelpers()
		origHelpers = host.Helpers
		host.Helpers = mockHost

		// Discovery, run once by NewManager.
		mockHost.EXPECT().PCI().Return(&pci.Info{Devices: []*pci.Device{{
			Address: pfAddress,
			Class:   &pcidb.Class{ID: "02"},
			Vendor:  &pcidb.Vendor{ID: "8086"},
			Product: &pcidb.Product{ID: "1572"},
		}}}, nil)
		mockHost.EXPECT().IsSriovVF(pfAddress).Return(false)
		mockHost.EXPECT().TryGetPFInterfaceName(pfAddress).Return("eth0")
		mockHost.EXPECT().GetNicSriovMode(pfAddress).Return(consts.EswitchModeLegacy)
		mockHost.EXPECT().GetNumaNode(pfAddress).Return("0", nil)
		mockHost.EXPECT().GetPCIeRoot(pfAddress).Return("pci0000:00", nil)
		mockHost.EXPECT().GetLinkType(pfAddress).Return(consts.LinkTypeEthernet, nil)
		mockHost.EXPECT().GetVFList(pfAddress).Return(vfs, nil)
		for _, vf := range vfs {
			mockHost.EXPECT().VerifyRDMACapability(vf.PciAddress).Return(false)
		}
		mockHost.EXPECT().IsIommufdAvailable().Return(false)
		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		nad := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{
			Name: "rail", Namespace: "fabric", UID: "rail-uid", Annotations: map[string]string{consts.MultusResourceNameAnnotation: "example.com/rail"},
		}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "pod", UID: podUID}, Spec: corev1.PodSpec{NodeName: "node"}}
		fake = k8sfake.NewSimpleClientset(pod, newClaim("claim-a", deviceNames[0]), newClaim("claim-b", deviceNames[1]))
		cfg := &types.Config{Flags: &types.Flags{
			ConfigurationMode: string(consts.ConfigurationModeMultus), NodeName: "node",
			KubeletPluginsDirectoryPath: GinkgoT().TempDir(),
			DefaultInterfacePrefix:      "net",
		}, K8sClient: flags.ClientSets{Interface: fake, Client: crfake.NewClientBuilder().WithScheme(scheme).WithObjects(nad).Build()}}
		cdiDir = GinkgoT().TempDir()
		cdiHandler, err := cdi.NewHandler(cdiDir)
		Expect(err).NotTo(HaveOccurred())
		info = mockstate.NewMockDeviceInfoStore(mockCtrl)
		manager, err := devicestate.NewManager(cfg, cdiHandler, info)
		Expect(err).NotTo(HaveOccurred())
		d = &Driver{client: fake, deviceStateManager: manager, config: cfg}
	})

	AfterEach(func() {
		host.Helpers = origHelpers
		mockCtrl.Finish()
	})

	It("releases a VF with unpublished status during an API outage", func(ctx SpecContext) {
		state, err := preparedstate.OpenNodeState(GinkgoT().TempDir(), preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		defer state.Close()
		d.store = state.Store
		claim := getClaim("claim-a")
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[0].PciAddress).Return("iavf", nil)
		results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(results[claim.UID].Err).NotTo(HaveOccurred())
		record, err := d.store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.PendingPublications).To(HaveLen(1))
		fake.PrependReactor("get", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("API unavailable")
		})
		released, err := d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{record.Devices[0].ClaimNamespacedName})
		Expect(err).NotTo(HaveOccurred())
		Expect(released[claim.UID]).To(Succeed())
		Expect(d.store.Get(claim.UID)).Error().To(MatchError(preparedstate.ErrClaimNotFound))
	})

	It("uses bbolt across prepare, a kubelet retry, and teardown", func() {
		ctx := context.Background()
		state, err := preparedstate.OpenNodeState(GinkgoT().TempDir(), preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		defer state.Close()
		d.store = state.Store

		claim := newClaim("claim-a", deviceNames[0])
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[0].PciAddress).Return("iavf", nil).Times(2)
		for range 2 {
			results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
			Expect(err).NotTo(HaveOccurred())
			Expect(results[claim.UID].Err).NotTo(HaveOccurred())
			Expect(results[claim.UID].Devices).To(HaveLen(1))
			Expect(results[claim.UID].Devices[0].DeviceName).To(Equal(deviceNames[0]))
		}
		record, err := d.store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Phase).To(Equal(preparedstate.Prepared))
		Expect(record.PendingPublications).To(HaveLen(1))
		Expect(d.store.CompletePublication(claim.UID, record.Incarnation, record.PendingPublications[0].Generation)).To(Succeed())
		// The allocation can outlive the pod reservation. Only the exact
		// device published by this preparation should disappear.
		released := record.PendingPublications[0].Devices[0]
		foreign, otherPool, otherShare := released, released, released
		foreign.Driver = "other.example.com"
		otherPool.Pool = "pool-b"
		otherShare.ShareID = new("other-share")
		claim.Status.ReservedFor = nil
		claim.Status.Devices = []resourceapi.AllocatedDeviceStatus{foreign, released, otherPool, otherShare}
		_, err = fake.ResourceV1().ResourceClaims(namespace).UpdateStatus(ctx, claim, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		owner := record.Devices[0].ClaimNamespacedName
		for range 2 {
			results, err := d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{owner})
			Expect(err).NotTo(HaveOccurred())
			Expect(results[owner.UID]).NotTo(HaveOccurred())
		}
		latest := getClaim(claim.Name)
		Expect(latest.Status.Allocation).To(Equal(claim.Status.Allocation))
		Expect(latest.Status.Devices).To(Equal([]resourceapi.AllocatedDeviceStatus{foreign, otherPool, otherShare}))
		_, err = d.store.Get(claim.UID)
		Expect(errors.Is(err, preparedstate.ErrClaimNotFound)).To(BeTrue())
	})

	It("recovers interrupted prepare and teardown before admitting new claims", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		state, err := preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		mockHost.EXPECT().GetDriverByBusAndDevice(gomock.Any()).Return("iavf", nil).Times(3)
		a, b := getClaim("claim-a"), getClaim("claim-b")
		for _, claim := range []*resourceapi.ResourceClaim{a, b} {
			Expect(d.deviceStateManager.InspectAndReserveClaim(ctx, state.Store, claim)).To(Succeed())
		}
		record, err := state.Store.Get(b.UID)
		Expect(err).NotTo(HaveOccurred())
		b.Status.Devices = []resourceapi.AllocatedDeviceStatus{{Driver: consts.DriverName, Pool: "pool-a", Device: deviceNames[1]}}
		_, err = fake.ResourceV1().ResourceClaims(namespace).UpdateStatus(ctx, b, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(state.Store.BeginUnprepare(record.Snapshot())).To(Succeed())
		Expect(state.Close()).To(Succeed())

		state, err = preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(state.Close)
		d.store = state.Store
		Expect(d.store.BeginRecovery("node", preparedstate.OwnerMultus)).To(Succeed())
		Expect(d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{a})).Error().To(MatchError(ContainSubstring("recovery")))
		Expect(d.PrepareResourceClaims(ctx, nil)).Error().NotTo(HaveOccurred())
		health := &Healthcheck{store: d.store}
		response, err := health.Check(ctx, &grpc_health_v1.HealthCheckRequest{Service: "readiness"})
		Expect(err).NotTo(HaveOccurred())
		Expect(response.Status).To(Equal(grpc_health_v1.HealthCheckResponse_NOT_SERVING))

		var reads int
		fake.PrependReactor("get", "resourceclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.(k8stesting.GetAction).GetName() != a.Name {
				return false, nil, nil
			}
			reads++
			if reads == 1 {
				return true, nil, apierrors.NewServiceUnavailable("recovering API server")
			}
			return false, nil, nil
		})

		Expect(d.RecoverPreparedClaims(ctx)).To(Succeed())
		Expect(reads).To(Equal(2))
		Expect(getClaim(b.Name).Status.Devices).To(BeEmpty())
		Expect(d.store.Ready()).To(Succeed())
		Expect(d.store.Get(b.UID)).Error().To(MatchError(preparedstate.ErrClaimNotFound))
		record, err = d.store.Get(a.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Phase).To(Equal(preparedstate.Prepared))
		Expect(record.Identity.NodeName).To(Equal("node"))
		Expect(record.Identity.AttachmentOwner).To(Equal(preparedstate.OwnerMultus))
		Expect(os.ReadDir(cdiDir)).To(HaveLen(2))
	}, SpecTimeout(10*time.Second))

	DescribeTable("finishes recovery but reserves the VF until kubelet unprepares", func(ctx SpecContext, replaced bool) {
		dir := GinkgoT().TempDir()
		state, err := preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		d.store = state.Store
		claim := getClaim("claim-a")
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[0].PciAddress).Return("iavf", nil).Times(2)
		results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(results[claim.UID].Err).NotTo(HaveOccurred())
		record, err := d.store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.PendingPublications).To(HaveLen(1))
		Expect(d.store.CompletePublication(claim.UID, record.Incarnation, record.PendingPublications[0].Generation)).To(Succeed())
		Expect(state.Close()).To(Succeed())
		Expect(fake.ResourceV1().ResourceClaims(namespace).Delete(ctx, claim.Name, metav1.DeleteOptions{})).To(Succeed())

		if replaced {
			replacement := claim.DeepCopy()
			replacement.UID = "replacement-uid"
			replacement.Status.Devices = []resourceapi.AllocatedDeviceStatus{{Driver: consts.DriverName, Pool: "pool-a", Device: deviceNames[0]}}
			_, err = fake.ResourceV1().ResourceClaims(namespace).Create(ctx, replacement, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}

		state, err = preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(state.Close)
		d.store = state.Store
		Expect(d.store.BeginRecovery("node", preparedstate.OwnerMultus)).To(Succeed())

		recoveryCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		Expect(d.RecoverPreparedClaims(recoveryCtx)).To(Succeed())
		Expect(d.store.Ready()).To(Succeed())
		current, err := d.store.Get(claim.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Phase).To(Equal(preparedstate.Prepared))
		Expect(d.store.ClaimReady(current)).To(MatchError(ContainSubstring("awaiting unprepare")))
		results, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(results[claim.UID].Err).To(MatchError(ContainSubstring("awaiting unprepare")))

		other := newClaim("other", deviceNames[1])
		other.Status.ReservedFor[0].UID = "other-pod"
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[1].PciAddress).Return("iavf", nil)
		results, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{other})
		Expect(err).NotTo(HaveOccurred())
		Expect(results[other.UID].Err).NotTo(HaveOccurred())
		next := newClaim("claim-b", deviceNames[0])
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[0].PciAddress).Return("iavf", nil)
		results, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{next})
		Expect(err).NotTo(HaveOccurred())
		Expect(errors.Is(results[next.UID].Err, preparedstate.ErrDeviceInUse)).To(BeTrue())

		// Kubelet still knows the claim identity after the API object is gone.
		owner := record.Devices[0].ClaimNamespacedName
		released, err := d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{owner})
		Expect(err).NotTo(HaveOccurred())
		Expect(released).To(HaveKeyWithValue(owner.UID, BeNil()))
		Expect(d.store.Get(owner.UID)).Error().To(MatchError(preparedstate.ErrClaimNotFound))
		Expect(os.ReadDir(cdiDir)).To(HaveLen(2))
		if replaced {
			replacement := getClaim(claim.Name)
			Expect(replacement.UID).To(Equal(k8stypes.UID("replacement-uid")))
			Expect(replacement.Status.Devices).To(HaveLen(1))
		}
		Expect(d.store.Ready()).To(Succeed())
		results, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{next})
		Expect(err).NotTo(HaveOccurred())
		Expect(results[next.UID].Err).NotTo(HaveOccurred())
		Expect(results[next.UID].Devices).To(HaveLen(1))
	}, Entry("after claim deletion", false), Entry("after same-name claim replacement", true))

	It("repairs missing CDI files on reuse and rejects changed allocation or binding", func(ctx SpecContext) {
		state, err := preparedstate.OpenNodeState(GinkgoT().TempDir(), preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(state.Close)
		d.store = state.Store
		a := getClaim("claim-a")
		binding := "iavf"
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[0].PciAddress).DoAndReturn(func(string) (string, error) { return binding, nil }).Times(4)
		prepare := func(claim *resourceapi.ResourceClaim) error {
			results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
			Expect(err).NotTo(HaveOccurred())
			return results[claim.UID].Err
		}
		Expect(prepare(a)).To(Succeed())
		files, err := os.ReadDir(cdiDir)
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(HaveLen(2))
		want := map[string][]byte{}
		for _, f := range files {
			path := filepath.Join(cdiDir, f.Name())
			want[path], err = os.ReadFile(path)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.Remove(path)).To(Succeed())
		}
		Expect(prepare(a)).To(Succeed())
		for path, content := range want {
			Expect(os.ReadFile(path)).To(Equal(content))
		}
		changed := a.DeepCopy()
		changed.Status.Allocation.Devices.Results[0].Pool = "different"
		Expect(prepare(changed)).To(MatchError(ContainSubstring("resolved allocation")))
		binding = "vfio-pci"
		Expect(prepare(a)).To(MatchError(ContainSubstring("binding")))
	})

	It("includes both VFs in the shared CDI spec after concurrent prepares for one pod", func(ctx SpecContext) {
		state, err := preparedstate.OpenNodeState(GinkgoT().TempDir(), preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(state.Close)
		d.store = state.Store
		mockHost.EXPECT().GetDriverByBusAndDevice(gomock.Any()).Return("iavf", nil).Times(2)

		start := make(chan struct{})
		done := make(chan error, 2)
		for _, claim := range []*resourceapi.ResourceClaim{getClaim("claim-a"), getClaim("claim-b")} {
			go func() {
				defer GinkgoRecover()
				<-start
				results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
				done <- errors.Join(err, results[claim.UID].Err)
			}()
		}
		close(start)
		for range 2 {
			Eventually(done).WithContext(ctx).Should(Receive(BeNil()))
		}
		path := filepath.Join(cdiDir, cdiapi.GenerateTransientSpecName(consts.DriverName, "vf", string(podUID))+".yaml")
		spec, err := cdiapi.ReadSpec(path, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(spec.Devices[0].ContainerEdits.Env).To(ConsistOf("SRIOVNETWORK_PCI_ADDRESSES=" + vfs[0].PciAddress + "," + vfs[1].PciAddress))
	}, SpecTimeout(10*time.Second))

	It("preserves the first reservation and retries a failed shared Pod CDI write", func(ctx SpecContext) {
		state, err := preparedstate.OpenNodeState(GinkgoT().TempDir(), preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(state.Close)
		d.store = state.Store
		a, b := getClaim("claim-a"), getClaim("claim-b")
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[0].PciAddress).Return("iavf", nil)
		mockHost.EXPECT().GetDriverByBusAndDevice(vfs[1].PciAddress).Return("iavf", nil).Times(2)
		prepare := func(claim *resourceapi.ResourceClaim) error {
			results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
			Expect(err).NotTo(HaveOccurred())
			return results[claim.UID].Err
		}
		Expect(prepare(a)).To(Succeed())
		first, err := d.store.Get(a.UID)
		Expect(err).NotTo(HaveOccurred())
		// Block only the final rename, leaving both claim specs writable.
		path := filepath.Join(cdiDir, cdiapi.GenerateTransientSpecName(consts.DriverName, "vf", string(podUID))+".yaml")
		Expect(os.Rename(path, path+".saved")).To(Succeed())
		Expect(os.Mkdir(path, 0700)).To(Succeed())
		Expect(prepare(b)).To(MatchError(ContainSubstring("rebuild CDI spec for pod")))
		Expect(d.store.Get(a.UID)).To(Equal(first))
		second, err := d.store.Get(b.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(second.Phase).To(Equal(preparedstate.Preparing))
		Expect(os.Remove(path)).To(Succeed())
		Expect(prepare(b)).To(Succeed())
		spec, err := cdiapi.ReadSpec(path, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(spec.Devices[0].ContainerEdits.Env).To(ConsistOf("SRIOVNETWORK_PCI_ADDRESSES=" + vfs[0].PciAddress + "," + vfs[1].PciAddress))
	})

	It("publishes device status only after Multus reconciliation succeeds", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		state, err := preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = state.Close() })
		d.store = state.Store
		const resource = "example.com/rail"
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: {
				consts.AttributeMultusResourceName:    {StringValue: new(resource)},
				consts.AttributeNetAttachDefName:      {StringValue: new("rail")},
				consts.AttributeNetAttachDefNamespace: {StringValue: new("fabric")},
			},
		})).To(Succeed())
		pci := vfs[0].PciAddress
		mockHost.EXPECT().GetDriverByBusAndDevice(pci).Return("iavf", nil).Times(4)
		mockHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil)
		info.EXPECT().LoadDeviceInfoFromDP(resource, pci).Return(nil, os.ErrNotExist).Times(4)
		info.EXPECT().CleanDeviceInfoForDP(resource, pci).Times(4)
		info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any()).Times(4)
		claim := getClaim("claim-a")
		other := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{
			Name: "other", Namespace: "fabric", Annotations: map[string]string{consts.MultusResourceNameAnnotation: "example.com/other"},
		}}
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		pods := fake.CoreV1().Pods(namespace)
		pod, err := pods.Get(ctx, "pod", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		pod.Annotations = map[string]string{consts.MultusNetworksAnnotation: "fabric/other@manual0"}
		pod, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).To(MatchError(ContainSubstring("mixes the manual Multus selection")))
		Expect(d.store.ClaimsWithPendingPublications()).To(BeEmpty(), "failed prepare must not publish applied device status")

		// A restart must not turn host preparation into a successful Pod patch.
		Expect(state.Close()).To(Succeed())
		state, err = preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		d.store = state.Store
		Expect(d.store.BeginRecovery("node", preparedstate.OwnerMultus)).To(Succeed())
		Expect(d.RecoverPreparedClaims(ctx)).To(Succeed())
		Expect(d.store.ClaimsWithPendingPublications()).To(BeEmpty())

		delete(pod.Annotations, consts.MultusNetworksAnnotation)
		_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		for attempt := range 2 {
			results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
			Expect(err).NotTo(HaveOccurred())
			Expect(results[claim.UID].Err).NotTo(HaveOccurred())
			pod, err := fake.CoreV1().Pods(namespace).Get(ctx, "pod", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			selections, err := parseMultusNetworks(pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(selections).To(HaveLen(1))
			Expect(selections[0].Name).To(Equal("rail"))
			Expect(selections[0].Namespace).To(Equal("fabric"))
			record, err := d.store.Get(claim.UID)
			Expect(err).NotTo(HaveOccurred())
			if attempt == 0 {
				Expect(record.PendingPublications).To(HaveLen(1))
				Expect(d.store.CompletePublication(claim.UID, record.Incarnation, record.PendingPublications[0].Generation)).To(Succeed())
			} else {
				Expect(record.PendingPublications).To(BeEmpty())
			}
		}
	})

})

var _ = Describe("kubelet callback admission", func() {
	It("rejects prepare and unprepare after the store closes", func(ctx SpecContext) {
		node, err := preparedstate.OpenNodeState(GinkgoT().TempDir(), preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		d := &Driver{store: node.Store}
		Expect(node.Close()).To(Succeed())

		claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{UID: "claim"}}
		Expect(d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})).Error().To(MatchError(ContainSubstring("store is shutting down")))
		Expect(d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{{UID: claim.UID}})).Error().To(MatchError(ContainSubstring("store is shutting down")))
	})
})
