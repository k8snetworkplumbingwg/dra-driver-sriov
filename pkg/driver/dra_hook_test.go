package driver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jaypipes/ghw/pkg/pci"
	"github.com/jaypipes/pcidb"
	"go.uber.org/mock/gomock"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/kubernetes/pkg/kubelet/checkpointmanager"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/devicestate"
	mockstate "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/devicestate/mock"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mock_host "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/podmanager"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

type failCheckpointWrite struct {
	checkpointmanager.CheckpointManager
	writesUntilFailure int
}

func (f *failCheckpointWrite) CreateCheckpoint(key string, checkpoint checkpointmanager.Checkpoint) error {
	f.writesUntilFailure--
	if f.writesUntilFailure == 0 {
		return errors.New("checkpoint write failed")
	}
	return f.CheckpointManager.CreateCheckpoint(key, checkpoint)
}

// The prepare path end to end, with the host mocked: discovery finds one PF
// with two VFs, and each claim allocates one of them.
var _ = Describe("PrepareResourceClaims status write", func() {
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
	gr := schema.GroupResource{Group: "resource.k8s.io", Resource: "resourceclaims"}

	var (
		mockCtrl    *gomock.Controller
		mockHost    *mock_host.MockInterface
		info        *mockstate.MockDeviceInfoStore
		origHelpers host.Interface
		bindDelay   time.Duration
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
	vfAllocationConfig := func(source resourceapi.AllocationConfigSource, cfg *configapi.VfConfig) resourceapi.DeviceAllocationConfiguration {
		raw, err := json.Marshal(cfg)
		Expect(err).NotTo(HaveOccurred())
		return resourceapi.DeviceAllocationConfiguration{
			Source: source,
			DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{
				Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: raw},
			}},
		}
	}
	// statusUpdates counts status updates per claim and fails each with fail when set.
	statusUpdates := func(fail error) map[string]*atomic.Int32 {
		calls := map[string]*atomic.Int32{}
		fake.PrependReactor("update", "resourceclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "status" {
				return false, nil, nil
			}
			name := action.(k8stesting.UpdateAction).GetObject().(*resourceapi.ResourceClaim).Name
			if calls[name] == nil {
				calls[name] = &atomic.Int32{}
			}
			calls[name].Add(1)
			if fail != nil {
				return true, nil, fail
			}
			return false, nil, nil
		})
		return calls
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
		// Prepare binds each VF with the default (empty) driver config.
		bindDelay = 0
		mockHost.EXPECT().BindDeviceDriver(gomock.Any(), gomock.Cond(func(cfg *configapi.VfConfig) bool {
			return cfg.Driver == ""
		})).DoAndReturn(func(string, *configapi.VfConfig) (string, error) {
			time.Sleep(bindDelay)
			return "", nil
		}).AnyTimes()

		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		nad := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{
			Name: "rail", Namespace: "fabric", UID: "rail-uid", Annotations: map[string]string{consts.MultusResourceNameAnnotation: "example.com/rail"},
		}}
		cfg := &types.Config{Flags: &types.Flags{
			ConfigurationMode: string(consts.ConfigurationModeMultus), MultusAutoAttach: true, NodeName: "node",
			KubeletPluginsDirectoryPath: GinkgoT().TempDir(),
			DefaultInterfacePrefix:      "net",
		}, K8sClient: flags.ClientSets{Client: crfake.NewClientBuilder().WithScheme(scheme).WithObjects(nad).Build()}}
		cdiHandler, err := cdi.NewHandler(GinkgoT().TempDir())
		Expect(err).NotTo(HaveOccurred())
		info = mockstate.NewMockDeviceInfoStore(mockCtrl)
		manager, err := devicestate.NewManager(cfg, cdiHandler, info)
		Expect(err).NotTo(HaveOccurred())
		pm, err := podmanager.NewPodManager(cfg)
		Expect(err).NotTo(HaveOccurred())

		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "pod", UID: podUID}, Spec: corev1.PodSpec{NodeName: "node"}}
		fake = k8sfake.NewSimpleClientset(pod, newClaim("claim-a", deviceNames[0]), newClaim("claim-b", deviceNames[1]))
		d = &Driver{client: fake, deviceStateManager: manager, podManager: pm, cdi: cdiHandler, config: cfg}
	})

	AfterEach(func() {
		host.Helpers = origHelpers
		mockCtrl.Finish()
	})

	It("recovers the Pod selections from checkpoint and cleans device-info on unprepare", func(ctx SpecContext) {
		const resource, network, fabric = "example.com/rail", "rail", "fabric"
		attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributeMultusResourceName:    {StringValue: new(resource)},
			consts.AttributeNetAttachDefName:      {StringValue: new(network)},
			consts.AttributeNetAttachDefNamespace: {StringValue: new(fabric)},
		}
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: attrs, deviceNames[1]: attrs,
		})).To(Succeed())
		for _, vf := range vfs {
			mockHost.EXPECT().GetRDMADevicesForPCI(vf.PciAddress).Return(nil)
			info.EXPECT().CleanDeviceInfoForDP(resource, vf.PciAddress).Times(2)
			info.EXPECT().SaveDeviceInfoForDP(resource, vf.PciAddress, &nadv1.DeviceInfo{
				Type: nadv1.DeviceInfoTypePCI, Version: nadv1.DeviceInfoVersion, Pci: &nadv1.PciDevice{PciAddress: vf.PciAddress},
			})
		}
		selection := func() string {
			pod, err := fake.CoreV1().Pods(namespace).Get(ctx, "pod", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return pod.Annotations[consts.MultusNetworksAnnotation]
		}
		claims := []*resourceapi.ResourceClaim{getClaim("claim-a"), getClaim("claim-b")}
		results, err := d.PrepareResourceClaims(ctx, claims)
		Expect(err).NotTo(HaveOccurred())
		for _, claim := range claims {
			Expect(results[claim.UID].Err).NotTo(HaveOccurred())
		}
		Expect(selection()).To(ContainSubstring("net1"))
		Expect(selection()).To(ContainSubstring("net2"))
		before := selection()
		pm, err := podmanager.NewPodManager(d.config)
		Expect(err).NotTo(HaveOccurred())
		d.podManager = pm
		_, err = d.PrepareResourceClaims(ctx, claims)
		Expect(err).NotTo(HaveOccurred())
		Expect(selection()).To(Equal(before))
		for _, claim := range claims {
			key := kubeletplugin.NamespacedObject{NamespacedName: client.ObjectKeyFromObject(claim), UID: claim.UID}
			results, err := d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{key})
			Expect(err).NotTo(HaveOccurred())
			Expect(results[claim.UID]).To(Succeed())
		}
		Expect(selection()).To(Equal(before))
		var nad nadv1.NetworkAttachmentDefinition
		Expect(d.config.K8sClient.Get(ctx, client.ObjectKey{Namespace: fabric, Name: network}, &nad)).To(Succeed())
		Expect(string(nad.UID)).To(Equal("rail-uid"))
	})
	It("resolves a replaced NAD by name across retries and restarts", func(ctx SpecContext) {
		const resource = "example.com/rail"
		key := client.ObjectKey{Namespace: "fabric", Name: "rail"}
		attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributeMultusResourceName:    {StringValue: new(resource)},
			consts.AttributeNetAttachDefName:      {StringValue: &key.Name},
			consts.AttributeNetAttachDefNamespace: {StringValue: &key.Namespace},
		}
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{deviceNames[0]: attrs})).To(Succeed())
		pci := vfs[0].PciAddress
		// Every retry prepares fresh (the failed annotation step rolls the claim
		// back), so the per-device mocks run once per prepare attempt.
		mockHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil).AnyTimes()
		info.EXPECT().CleanDeviceInfoForDP(resource, pci).AnyTimes()
		info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any()).AnyTimes()
		claim := getClaim("claim-a")
		prepare := func() error {
			_, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
			return err
		}
		restart := func() {
			pm, err := podmanager.NewPodManager(d.config)
			Expect(err).NotTo(HaveOccurred())
			d.podManager = pm
		}
		replace := func(uid k8stypes.UID, resourceName string) {
			nad := &nadv1.NetworkAttachmentDefinition{}
			Expect(d.config.K8sClient.Get(ctx, key, nad)).To(Succeed())
			Expect(d.config.K8sClient.Delete(ctx, nad)).To(Succeed())
			nad.UID, nad.ResourceVersion = uid, ""
			nad.Annotations[consts.MultusResourceNameAnnotation] = resourceName
			Expect(d.config.K8sClient.Create(ctx, nad)).To(Succeed())
		}
		firstPatch := true
		fake.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if firstPatch {
				firstPatch = false
				return true, nil, errors.New("temporary Pod patch failure")
			}
			return false, nil, nil
		})
		Expect(prepare()).To(MatchError(ContainSubstring("temporary Pod patch failure")))
		// The failed annotation step rolled the claim back, so the retry below
		// prepares fresh devices.
		restart()
		_, found := d.podManager.Get(podUID, claim.UID)
		Expect(found).To(BeFalse(), "the failed annotation step must roll the claim back")
		// A fresh prepare resolves the NAD again, so a replacement advertising
		// another resource is rejected up front.
		replace("replacement", "example.com/other")
		Expect(prepare()).To(MatchError(ContainSubstring("must be active and advertise")))
		replace("restored", resource)
		Expect(prepare()).To(Succeed())
		restart()
		Expect(prepare()).To(Succeed())
		prepared, ok := d.podManager.Get(podUID, claim.UID)
		Expect(ok).To(BeTrue())
		Expect(prepared[0].MultusNetwork).To(Equal(&types.MultusNetwork{Name: "rail", Namespace: "fabric"}))
		// The checkpointed selection is republished by name, so a NAD replaced
		// under the same name and resource stays usable, like Multus resolves it.
		replace("different-after-success", resource)
		Expect(prepare()).To(Succeed())
	})
	It("rolls back every claim of the Pod when one claim fails, including an earlier preparation", func(ctx SpecContext) {
		const resource, network, fabric = "example.com/rail", "rail", "fabric"
		attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributeMultusResourceName:    {StringValue: new(resource)},
			consts.AttributeNetAttachDefName:      {StringValue: new(network)},
			consts.AttributeNetAttachDefNamespace: {StringValue: new(fabric)},
		}
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: attrs,
		})).To(Succeed())
		vf := vfs[0]
		mockHost.EXPECT().GetRDMADevicesForPCI(vf.PciAddress).Return(nil)
		// Once while preparing, once while rolling the preparation back.
		info.EXPECT().CleanDeviceInfoForDP(resource, vf.PciAddress).Times(2)
		info.EXPECT().SaveDeviceInfoForDP(resource, vf.PciAddress, gomock.Any())
		selection := func() string {
			pod, err := fake.CoreV1().Pods(namespace).Get(ctx, "pod", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return pod.Annotations[consts.MultusNetworksAnnotation]
		}

		// A first call prepares claim-a and publishes its Pod selection.
		claimA := getClaim("claim-a")
		_, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claimA})
		Expect(err).NotTo(HaveOccurred())
		published := selection()
		Expect(published).To(ContainSubstring(network))
		_, found := d.podManager.Get(podUID, claimA.UID)
		Expect(found).To(BeTrue())

		// A retry that adds a failing claim must roll the whole Pod back, including
		// the claim an earlier call prepared, and must not touch the annotation.
		failing := newClaim("claim-failing", "missing-device")
		results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claimA, failing})
		Expect(err).To(MatchError(ContainSubstring("missing-device not found in allocatable devices")))
		Expect(results[failing.UID].Err).To(MatchError(ContainSubstring("missing-device not found in allocatable devices")))
		_, found = d.podManager.Get(podUID, claimA.UID)
		Expect(found).To(BeFalse(), "the earlier prepared claim must be rolled back with the Pod")
		Expect(selection()).To(Equal(published), "the published selection must be left as the last successful prepare wrote it")
	})
	It("rolls back the whole Pod when publishing the Multus selection fails", func(ctx SpecContext) {
		const resource, network, fabric = "example.com/rail", "rail", "fabric"
		attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributeMultusResourceName:    {StringValue: new(resource)},
			consts.AttributeNetAttachDefName:      {StringValue: new(network)},
			consts.AttributeNetAttachDefNamespace: {StringValue: new(fabric)},
		}
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: attrs,
		})).To(Succeed())
		vf := vfs[0]
		mockHost.EXPECT().GetRDMADevicesForPCI(vf.PciAddress).Return(nil)
		// Once while preparing, once while rolling the preparation back.
		info.EXPECT().CleanDeviceInfoForDP(resource, vf.PciAddress).Times(2)
		info.EXPECT().SaveDeviceInfoForDP(resource, vf.PciAddress, gomock.Any())
		fake.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("permanent Pod patch failure")
		})
		selection := func() string {
			pod, err := fake.CoreV1().Pods(namespace).Get(ctx, "pod", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return pod.Annotations[consts.MultusNetworksAnnotation]
		}

		// The claims prepare, but the annotation step is the last one and fails
		// without publishing anything: the whole batch must roll back.
		claimA := getClaim("claim-a")
		results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claimA})
		Expect(err).To(MatchError(ContainSubstring("patch Pod Multus networks")))
		Expect(results[claimA.UID].Err).NotTo(HaveOccurred(), "the claim itself prepared fine")
		_, found := d.podManager.Get(podUID, claimA.UID)
		Expect(found).To(BeFalse(), "the prepared claim must be rolled back when the annotation step fails")
		Expect(selection()).To(BeEmpty(), "no selection may be published")
	})
	It("only rejects a class NAD redirect for requests with an eligible VF", func(ctx SpecContext) {
		claim := getClaim("claim-a")
		class := configapi.DefaultVfConfig()
		class.NetAttachDefName = "rail"
		claimConfig := configapi.DefaultVfConfig()
		claimConfig.NetAttachDefName = "other"
		claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
			vfAllocationConfig(resourceapi.AllocationConfigSourceClass, class),
			vfAllocationConfig(resourceapi.AllocationConfigSourceClaim, claimConfig),
		}
		result, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(result[claim.UID].Devices).To(HaveLen(1))

		// One eligible VF is enough to protect the class's NAD for this request.
		pci := vfs[1].PciAddress
		resource := "example.com/rail"
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[1]: {
				consts.AttributeMultusResourceName: {StringValue: &resource},
				consts.AttributeMultusDeviceID:     {StringValue: &pci},
			},
		})).To(Succeed())
		second := claim.Status.Allocation.Devices.Results[0]
		second.Device = deviceNames[1]
		claim.Status.Allocation.Devices.Results = append(claim.Status.Allocation.Devices.Results, second)
		_, err = d.deviceStateManager.PrepareDevicesForClaim(ctx, new(int), claim)
		Expect(err).To(MatchError(ContainSubstring("conflicts with the DeviceClass network")))
	})
	DescribeTable("reprepares a VFIO claim after failed rollback and restart", func(ctx SpecContext, failDelete bool) {
		const resource, network, fabric = "example.com/rail", "rail", "fabric"
		pci := vfs[0].PciAddress
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: {
				consts.AttributeMultusResourceName:    {StringValue: new(resource)},
				consts.AttributeNetAttachDefName:      {StringValue: new(network)},
				consts.AttributeNetAttachDefNamespace: {StringValue: new(fabric)},
			},
		})).To(Succeed())
		store, err := checkpointmanager.NewCheckpointManager(d.config.DriverPluginPath())
		Expect(err).NotTo(HaveOccurred())
		checkpoints := &failCheckpointWrite{CheckpointManager: store}
		d.podManager, err = podmanager.NewPodManagerWithCheckpointManager(checkpoints)
		Expect(err).NotTo(HaveOccurred())

		var cleanupErr error
		if !failDelete {
			cleanupErr = errors.New("device-info cleanup failed")
		}
		firstPatch := true
		fake.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if !firstPatch {
				return false, nil, nil
			}
			firstPatch = false
			if failDelete {
				checkpoints.writesUntilFailure = 2 // The cleanup intent must persist before deletion fails.
			}
			return true, nil, errors.New("Pod patch failed")
		})

		config := configapi.DefaultVfConfig()
		config.Driver = "vfio-pci"
		claim := getClaim("claim-a")
		claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
			vfAllocationConfig(resourceapi.AllocationConfigSourceClass, config),
		}
		gomock.InOrder(
			mockHost.EXPECT().BindDeviceDriver(pci, config).Return("iavf", nil),
			mockHost.EXPECT().RestoreDeviceDriver(pci, "iavf").Return(nil),
			mockHost.EXPECT().RestoreDeviceDriver(pci, "iavf").Return(nil),
			mockHost.EXPECT().BindDeviceDriver(pci, config).Return("iavf", nil),
		)
		mockHost.EXPECT().GetVFIODeviceFile(pci).Return("/dev/vfio/1", "/dev/vfio/1", nil).Times(2)
		mockHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil).Times(2)
		gomock.InOrder(
			info.EXPECT().CleanDeviceInfoForDP(resource, pci),
			info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any()),
			info.EXPECT().CleanDeviceInfoForDP(resource, pci).Return(cleanupErr),
			info.EXPECT().CleanDeviceInfoForDP(resource, pci).Times(2),
			info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any()),
		)
		claims := []*resourceapi.ResourceClaim{claim}
		_, err = d.PrepareResourceClaims(ctx, claims)
		Expect(err).To(MatchError(ContainSubstring("cleanup failed after Multus reconciliation error")))
		d.podManager, err = podmanager.NewPodManager(d.config)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.podManager.ClaimCleanupPending(claim.UID)).To(BeTrue())
		result, err := d.PrepareResourceClaims(ctx, claims)
		Expect(err).NotTo(HaveOccurred())
		Expect(result[claim.UID].Devices).To(HaveLen(1))
		Expect(d.podManager.ClaimCleanupPending(claim.UID)).To(BeFalse())
	},
		Entry("when device-info cleanup fails", false),
		Entry("when deleting the checkpoint fails", true),
	)
	It("refreshes the claim CDI spec on the already-prepared fast path", func(ctx SpecContext) {
		cdiDir := GinkgoT().TempDir()
		handler, err := cdi.NewHandler(cdiDir)
		Expect(err).NotTo(HaveOccurred())
		cfg := &types.Config{Flags: &types.Flags{KubeletPluginsDirectoryPath: GinkgoT().TempDir()}}
		pm, err := podmanager.NewPodManager(cfg)
		Expect(err).NotTo(HaveOccurred())
		d := &Driver{podManager: pm, cdi: handler}
		claim := &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "claim", UID: "claim-uid"},
			Status: resourceapi.ResourceClaimStatus{
				Allocation:  &resourceapi.AllocationResult{},
				ReservedFor: []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", UID: "pod-uid"}},
			},
		}
		device := &types.PreparedDevice{
			ClaimNamespacedName: kubeletplugin.NamespacedObject{UID: claim.UID},
			Device:              drapbv1.Device{DeviceName: "dev"},
			ContainerEdits:      &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{Env: []string{"TEST=1"}}},
		}
		Expect(pm.Set("pod-uid", claim.UID, types.PreparedDevices{device})).To(Succeed())
		specFile := func() string {
			var found string
			Expect(filepath.Walk(cdiDir, func(path string, info os.FileInfo, err error) error {
				if err == nil && !info.IsDir() && strings.Contains(path, string(claim.UID)) {
					found = path
				}
				return nil
			})).To(Succeed())
			return found
		}

		res := d.prepareResourceClaim(ctx, new(time.Duration), new(int), claim)
		Expect(res.Err).NotTo(HaveOccurred())
		Expect(specFile()).NotTo(BeEmpty())
		Expect(os.Remove(specFile())).To(Succeed())
		res = d.prepareResourceClaim(ctx, new(time.Duration), new(int), claim)
		Expect(res.Err).NotTo(HaveOccurred())
		Expect(res.Devices).To(HaveLen(1))
		Expect(specFile()).NotTo(BeEmpty(), "the fast path must re-create the deleted claim spec")
	})

	It("records the applied configuration on the claim", func() {
		calls := statusUpdates(nil)

		result, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{newClaim("claim-a", deviceNames[0])})
		Expect(err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Devices).To(HaveLen(1))
		Expect(calls["claim-a"].Load()).To(Equal(int32(1)))

		devices := getClaim("claim-a").Status.Devices
		Expect(devices).To(HaveLen(1))
		Expect(devices[0].Driver).To(Equal(consts.DriverName))
		Expect(devices[0].Pool).To(Equal("pool-a"))
		Expect(devices[0].Device).To(Equal(deviceNames[0]))
		Expect(devices[0].Data).NotTo(BeNil())
		Expect(string(devices[0].Data.Raw)).To(ContainSubstring(`"kind":"VfConfig"`))
		Expect(devices[0].NetworkData).To(BeNil())
	})

	It("still returns the prepared devices when the status write fails", func() {
		// The write is best-effort, so the kubelet still gets the prepared devices.
		calls := statusUpdates(apierrors.NewForbidden(gr, "claim-a", errors.New("denied")))

		result, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{newClaim("claim-a", deviceNames[0])})
		Expect(err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Devices).To(HaveLen(1))
		Expect(calls["claim-a"].Load()).To(Equal(int32(1)), "a permanent error is not retried")
		Expect(getClaim("claim-a").Status.Devices).To(BeEmpty())
		_, found := d.podManager.Get(podUID, "claim-a-uid")
		Expect(found).To(BeTrue())
	})

	It("does not count device preparation against the status-write budget", func() {
		d.prepareStatusTimeout = 300 * time.Millisecond
		bindDelay = 2 * d.prepareStatusTimeout

		result, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{newClaim("claim-a", deviceNames[0])})
		Expect(err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Devices).To(HaveLen(1))
		Expect(getClaim("claim-a").Status.Devices).To(HaveLen(1), "a slow bind must not use up the time of the status write")
	})

	It("does not count another claim's preparation against the status-write budget", func() {
		d.prepareStatusTimeout = 300 * time.Millisecond
		bindDelay = 2 * d.prepareStatusTimeout

		_, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{
			newClaim("claim-a", deviceNames[0]),
			newClaim("claim-b", deviceNames[1]),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(getClaim("claim-a").Status.Devices).To(HaveLen(1))
		Expect(getClaim("claim-b").Status.Devices).To(HaveLen(1), "claim-b's bind must not use up its write time")
	})

	It("stops the status writes in time to answer before the kubelet's deadline", func() {
		statusUpdates(apierrors.NewServerTimeout(gr, "update", 1))
		ctx, cancel := context.WithTimeout(context.Background(), statusWriteReserve+300*time.Millisecond)
		defer cancel()

		result, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{newClaim("claim-a", deviceNames[0])})
		Expect(err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Devices).To(HaveLen(1))
		Expect(ctx.Err()).NotTo(HaveOccurred(), "the call must return before the kubelet's deadline")
	})

	It("shares one status-write budget across the claims of a call", func() {
		// The API keeps timing out; a budget per claim would double the time the call takes.
		d.prepareStatusTimeout = 300 * time.Millisecond
		calls := statusUpdates(apierrors.NewServerTimeout(gr, "update", 1))

		start := time.Now()
		result, err := d.PrepareResourceClaims(context.Background(), []*resourceapi.ResourceClaim{
			newClaim("claim-a", deviceNames[0]),
			newClaim("claim-b", deviceNames[1]),
		})
		elapsed := time.Since(start)
		Expect(err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Devices).To(HaveLen(1))
		Expect(result["claim-b-uid"].Devices).To(HaveLen(1))
		Expect(calls["claim-a"].Load()).To(BeNumerically(">=", 1))
		Expect(calls["claim-b"]).To(BeNil(), "the budget was spent on claim-a, so claim-b's write must not start")
		Expect(elapsed).To(BeNumerically("<", 2*d.prepareStatusTimeout))
	})
})
