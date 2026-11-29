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
		boundPCI    []string
		fake        *k8sfake.Clientset
		d           *Driver
	)

	newClaim := func(name, device string) *resourceapi.ResourceClaim {
		return &resourceapi.ResourceClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: k8stypes.UID(name + "-uid")},
			Spec:       resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{Requests: []resourceapi.DeviceRequest{{Name: "vf", Exactly: &resourceapi.ExactDeviceRequest{DeviceClassName: "blue"}}}}},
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
		boundPCI = nil
		mockHost.EXPECT().BindDeviceDriver(gomock.Any(), gomock.Cond(func(cfg *configapi.VfConfig) bool {
			return cfg.Driver == ""
		})).DoAndReturn(func(pci string, _ *configapi.VfConfig) (string, error) {
			boundPCI = append(boundPCI, pci)
			time.Sleep(bindDelay)
			return "", nil
		}).AnyTimes()

		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		nad := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{
			Name: "rail", Namespace: "fabric", UID: "rail-uid", Annotations: map[string]string{consts.MultusResourceNameAnnotation: "example.com/rail"},
		}}
		cfg := &types.Config{Flags: &types.Flags{
			ConfigurationMode: string(consts.ConfigurationModeMultus), NodeName: "node",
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

	DescribeTable("defers VF reuse until the previous claim finishes cleanup", func(ctx SpecContext, restartDuringCleanup, deleteOwner bool) {
		const resource = "example.com/rail"
		pci := vfs[0].PciAddress
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: {consts.AttributeMultusResourceName: {StringValue: new(resource)}},
		})).To(Succeed())
		a, b := getClaim("claim-a"), getClaim("claim-b")
		b.Status.ReservedFor[0].UID = "next-pod-uid"
		// B's first VF is free, but its second VF still belongs to A.
		b.Status.Allocation.Devices.Results = append(b.Status.Allocation.Devices.Results, a.Status.Allocation.Devices.Results[0])
		prepare := func(claim *resourceapi.ResourceClaim) error {
			_, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
			return err
		}
		releaseA := func() error {
			key := kubeletplugin.NamespacedObject{NamespacedName: client.ObjectKeyFromObject(a), UID: a.UID}
			result, err := d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{key})
			Expect(err).NotTo(HaveOccurred())
			return result[a.UID]
		}
		expectPublish := func() {
			mockHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil)
			gomock.InOrder(
				info.EXPECT().CleanDeviceInfoForDP(resource, pci),
				info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any()),
			)
		}
		expectPublish()
		Expect(prepare(a)).To(Succeed())
		if restartDuringCleanup {
			info.EXPECT().CleanDeviceInfoForDP(resource, pci).Return(errors.New("device-info busy"))
			Expect(releaseA()).To(MatchError(ContainSubstring("device-info busy")))
			pm, err := podmanager.NewPodManager(d.config)
			Expect(err).NotTo(HaveOccurred())
			d.podManager = pm
			Expect(pm.ClaimCleanupPending(a.UID)).To(BeTrue())
		}
		if deleteOwner {
			Expect(fake.ResourceV1().ResourceClaims(a.Namespace).Delete(ctx, a.Name, metav1.DeleteOptions{})).To(Succeed())
		}

		err := prepare(b)
		Expect(boundPCI).To(Equal([]string{pci}), "B must leave even its free VF untouched")
		Expect(err).To(MatchError(And(ContainSubstring(pci), ContainSubstring(string(a.UID)), ContainSubstring(string(b.UID)))))
		Expect(err).To(MatchError(And(
			ContainSubstring(string(a.Status.ReservedFor[0].UID)),
			ContainSubstring("Check kubelet unprepare"),
			ContainSubstring("cordon and drain"),
		)))
		_, prepared := d.podManager.Get(b.Status.ReservedFor[0].UID, b.UID)
		Expect(prepared).To(BeFalse())

		info.EXPECT().CleanDeviceInfoForDP(resource, pci)
		Expect(releaseA()).To(Succeed())
		expectPublish()
		Expect(prepare(b)).To(Succeed())
		Expect(releaseA()).To(Succeed(), "duplicate unprepare must preserve the successor's device info")
		Expect(prepare(b)).To(Succeed())
	},
		Entry("with a prepared owner", false, false),
		Entry("with a pending owner recovered from checkpoint", true, false),
		Entry("with a pending owner whose ResourceClaim was deleted", true, true),
	)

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
	DescribeTable("rolls back the whole Pod when publishing the Multus selection fails", func(ctx SpecContext, patchApplied bool) {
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
		mockHost.EXPECT().GetRDMADevicesForPCI(vf.PciAddress).Return(nil).Times(2)
		// Initial prepare, rollback, then successful retry.
		info.EXPECT().CleanDeviceInfoForDP(resource, vf.PciAddress).Times(3)
		info.EXPECT().SaveDeviceInfoForDP(resource, vf.PciAddress, gomock.Any()).Times(2)
		patchErr := errors.New("Pod patch failure")
		patchCalls := 0
		applyPatch := k8stesting.ObjectReaction(fake.Tracker())
		fake.PrependReactor("patch", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			patchCalls++
			if patchErr != nil {
				if patchApplied {
					handled, _, err := applyPatch(action)
					Expect(handled).To(BeTrue())
					Expect(err).NotTo(HaveOccurred())
				}
				return true, nil, patchErr
			}
			return false, nil, nil
		})
		selection := func() string {
			pod, err := fake.CoreV1().Pods(namespace).Get(ctx, "pod", metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			return pod.Annotations[consts.MultusNetworksAnnotation]
		}

		claimA := getClaim("claim-a")
		results, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claimA})
		Expect(err).To(MatchError(ContainSubstring("patch Pod Multus networks")))
		Expect(results[claimA.UID].Err).NotTo(HaveOccurred(), "the claim itself prepared fine")
		_, found := d.podManager.Get(podUID, claimA.UID)
		Expect(found).To(BeFalse(), "the prepared claim must be rolled back when the annotation step fails")
		published := selection()
		if patchApplied {
			Expect(published).To(ContainSubstring(network))
		} else {
			Expect(published).To(BeEmpty())
		}
		Expect(getClaim("claim-a").Status.Devices).To(BeEmpty(), "rolled-back devices must not be reported as applied")

		patchErr = nil
		_, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claimA})
		Expect(err).NotTo(HaveOccurred())
		pod, err := fake.CoreV1().Pods(namespace).Get(ctx, "pod", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		entries, err := parseMultusNetworks(pod)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Name).To(Equal(network))
		if patchApplied {
			Expect(selection()).To(Equal(published))
			Expect(patchCalls).To(Equal(1))
		}
		Expect(getClaim("claim-a").Status.Devices).To(HaveLen(1))
	},
		Entry("when the patch is rejected", false),
		Entry("when the patch is saved but its response is lost", true),
	)
	DescribeTable("clears the released VF's applied status on a best-effort basis", func(ctx SpecContext, path string, deleting bool, conflicts, wantUpdates int, wantCleared bool) {
		const resource, network, fabric = "example.com/rail", "rail", "fabric"
		claim := getClaim("claim-a")
		config := configapi.DefaultVfConfig()
		config.Driver = "vfio-pci"
		claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
			vfAllocationConfig(resourceapi.AllocationConfigSourceClass, config),
		}
		other := resourceapi.AllocatedDeviceStatus{Driver: "example.com/other", Pool: "pool-a", Device: deviceNames[0]}
		claim.Status.Devices = []resourceapi.AllocatedDeviceStatus{other}
		_, err := fake.ResourceV1().ResourceClaims(namespace).UpdateStatus(ctx, claim, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: {
				consts.AttributeMultusResourceName:    {StringValue: new(resource)},
				consts.AttributeNetAttachDefName:      {StringValue: new(network)},
				consts.AttributeNetAttachDefNamespace: {StringValue: new(fabric)},
			},
		})).To(Succeed())
		pci := vfs[0].PciAddress
		mockHost.EXPECT().GetDriverByBusAndDevice(pci).Return("iavf", nil)
		mockHost.EXPECT().BindDeviceDriver(pci, config).Return("iavf", nil)
		mockHost.EXPECT().GetVFIODeviceFile(pci).Return("/dev/vfio/1", "/dev/vfio/1", nil)
		mockHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil)
		mockHost.EXPECT().RestoreDeviceDriver(pci, "iavf").Return(nil)
		info.EXPECT().CleanDeviceInfoForDP(resource, pci).Times(2)
		info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any())
		_, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(getClaim(claim.Name).Status.Devices).To(HaveLen(2))
		if deleting {
			latest := getClaim(claim.Name)
			latest.DeletionTimestamp = new(metav1.Now())
			_, err := fake.ResourceV1().ResourceClaims(namespace).Update(ctx, latest, metav1.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())
		}
		updates := 0
		fake.PrependReactor("update", "resourceclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "status" {
				return false, nil, nil
			}
			updates++
			if updates <= conflicts {
				return true, nil, apierrors.NewConflict(gr, claim.Name, errors.New("cannot remove status"))
			}
			return false, nil, nil
		})
		if path == "rollback" {
			Expect(d.config.K8sClient.Delete(ctx, &nadv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Namespace: fabric, Name: network},
			})).To(Succeed())
			_, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
			Expect(err).To(MatchError(ContainSubstring(network)))
			Expect(err.Error()).NotTo(ContainSubstring("cannot remove status"))
		} else {
			if path == "pending" {
				_, found, err := d.podManager.BeginClaimCleanup(claim.UID)
				Expect(err).NotTo(HaveOccurred())
				Expect(found).To(BeTrue())
			}
			results, err := d.UnprepareResourceClaims(ctx, []kubeletplugin.NamespacedObject{{
				NamespacedName: client.ObjectKeyFromObject(claim), UID: claim.UID,
			}})
			Expect(err).NotTo(HaveOccurred())
			Expect(results[claim.UID]).To(Succeed())
		}
		Expect(d.podManager.ClaimCleanupPending(claim.UID)).To(BeFalse())
		_, found := d.podManager.Get(podUID, claim.UID)
		Expect(found).To(BeFalse(), "the released VF must be removed from the checkpoint")
		Expect(updates).To(Equal(wantUpdates))
		if !wantCleared {
			Expect(getClaim(claim.Name).Status.Devices).To(HaveLen(2))
			Expect(getClaim(claim.Name).Status.Devices).To(ContainElement(other))
		} else {
			Expect(getClaim(claim.Name).Status.Devices).To(Equal([]resourceapi.AllocatedDeviceStatus{other}))
		}
	},
		Entry("when rollback can update status", "rollback", false, 0, 1, true),
		Entry("when rollback's first status update conflicts", "rollback", false, 1, 2, true),
		Entry("when unprepare releases a reusable claim", "unprepare", false, 0, 1, true),
		Entry("when unprepare repeatedly conflicts", "unprepare", false, 100, 5, false),
		Entry("when ordinary unprepare releases a deleting claim", "unprepare", true, 0, 0, false),
		Entry("when rolling back a deleting claim", "rollback", true, 0, 1, true),
		Entry("when finishing a deleting claim's pending cleanup", "pending", true, 0, 1, true),
	)
	DescribeTable("rolls back a new claim when another claim for the Pod is pending cleanup", func(ctx SpecContext, failCleanup bool) {
		sibling := getClaim("claim-b")
		Expect(d.podManager.Set(podUID, sibling.UID, nil)).To(Succeed())
		_, pending, err := d.podManager.BeginClaimCleanup(sibling.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(BeTrue())

		claim := getClaim("claim-a")
		if failCleanup {
			const resource = "example.com/rail"
			pci := vfs[0].PciAddress
			Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
				deviceNames[0]: {consts.AttributeMultusResourceName: {StringValue: new(resource)}},
			})).To(Succeed())
			mockHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil)
			info.EXPECT().CleanDeviceInfoForDP(resource, pci)
			info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any())
			info.EXPECT().CleanDeviceInfoForDP(resource, pci).Return(errors.New("test cleanup failure"))
		}
		_, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).To(MatchError(ContainSubstring("no prepared devices found for pod")))
		if failCleanup {
			Expect(err).To(MatchError(ContainSubstring("test cleanup failure")))
		}
		_, found := d.podManager.Get(podUID, claim.UID)
		Expect(found).To(BeFalse())
		Expect(d.podManager.ClaimCleanupPending(sibling.UID)).To(BeTrue())
		Expect(d.podManager.ClaimCleanupPending(claim.UID)).To(Equal(failCleanup))
	},
		Entry("with successful cleanup", false),
		Entry("with failed cleanup", true),
	)
	It("automatically attaches a mapped VF in MULTUS mode", func(ctx SpecContext) {
		const resource, network, fabric = "example.com/rail", "rail", "fabric"
		Expect(d.deviceStateManager.UpdatePolicyDevices(ctx, map[string]map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			deviceNames[0]: {
				consts.AttributeMultusResourceName:    {StringValue: new(resource)},
				consts.AttributeNetAttachDefName:      {StringValue: new(network)},
				consts.AttributeNetAttachDefNamespace: {StringValue: new(fabric)},
			},
		})).To(Succeed())
		pci := vfs[0].PciAddress
		mockHost.EXPECT().GetRDMADevicesForPCI(pci).Return(nil)
		info.EXPECT().CleanDeviceInfoForDP(resource, pci)
		info.EXPECT().SaveDeviceInfoForDP(resource, pci, gomock.Any())
		_, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{getClaim("claim-a")})
		Expect(err).NotTo(HaveOccurred())
		pod, err := fake.CoreV1().Pods(namespace).Get(ctx, "pod", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(pod.Annotations[consts.MultusNetworksAnnotation]).To(ContainSubstring(network))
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
			mockHost.EXPECT().GetDriverByBusAndDevice(pci).Return("iavf", nil),
			mockHost.EXPECT().BindDeviceDriver(pci, config).Return("iavf", nil),
			mockHost.EXPECT().RestoreDeviceDriver(pci, "iavf").Return(nil),
			mockHost.EXPECT().RestoreDeviceDriver(pci, "iavf").Return(nil),
			mockHost.EXPECT().GetDriverByBusAndDevice(pci).Return("iavf", nil),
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
	It("restores the checkpointed driver before retrying a failed prepare", func(ctx SpecContext) {
		claim := getClaim("claim-a")
		config := configapi.DefaultVfConfig()
		config.Driver = "vfio-pci"
		claim.Status.Allocation.Devices.Config = []resourceapi.DeviceAllocationConfiguration{
			vfAllocationConfig(resourceapi.AllocationConfigSourceClass, config),
		}
		pciAddress := vfs[0].PciAddress
		mockHost.EXPECT().GetDriverByBusAndDevice(pciAddress).Return("iavf", nil).AnyTimes()
		var beforeBind types.PreparedDevices
		gomock.InOrder(
			mockHost.EXPECT().BindDeviceDriver(pciAddress, config).DoAndReturn(func(string, *configapi.VfConfig) (string, error) {
				reloaded, err := podmanager.NewPodManager(d.config)
				Expect(err).NotTo(HaveOccurred())
				beforeBind, _ = reloaded.GetByClaim(kubeletplugin.NamespacedObject{UID: claim.UID})
				return "iavf", nil
			}),
			mockHost.EXPECT().GetVFIODeviceFile(pciAddress).Return("", "", errors.New("VFIO device file unavailable")),
			mockHost.EXPECT().RestoreDeviceDriver(pciAddress, "iavf").Return(errors.New("original driver temporarily unavailable")),
		)

		claims := []*resourceapi.ResourceClaim{claim}
		_, err := d.PrepareResourceClaims(ctx, claims)
		Expect(err).To(MatchError(ContainSubstring("original driver temporarily unavailable")))
		d.podManager, err = podmanager.NewPodManager(d.config)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.podManager.ClaimCleanupPending(claim.UID)).To(BeTrue())
		Expect(beforeBind).To(HaveLen(1))
		Expect(beforeBind[0].OriginalDriver).To(Equal("iavf"))
		_, prepared := d.podManager.Get(podUID, claim.UID)
		Expect(prepared).To(BeFalse())

		gomock.InOrder(
			mockHost.EXPECT().RestoreDeviceDriver(pciAddress, "iavf").Return(nil),
			mockHost.EXPECT().BindDeviceDriver(pciAddress, config).Return("iavf", nil),
			mockHost.EXPECT().GetVFIODeviceFile(pciAddress).Return("/dev/vfio/1", "/dev/vfio/1", nil),
		)
		results, err := d.PrepareResourceClaims(ctx, claims)
		Expect(err).NotTo(HaveOccurred())
		Expect(results[claim.UID].Devices).To(HaveLen(1))
		Expect(d.podManager.ClaimCleanupPending(claim.UID)).To(BeFalse())
	})

	It("reuses or recovers the claim CDI spec on the already-prepared fast path", func(ctx SpecContext) {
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

		res, _ := d.prepareResourceClaim(ctx, new(int), claim)
		Expect(res.Err).NotTo(HaveOccurred())
		path := specFile()
		Expect(path).NotTo(BeEmpty())
		modTime := time.Unix(100, 0)
		Expect(os.Chtimes(path, modTime, modTime)).To(Succeed())
		res, _ = d.prepareResourceClaim(ctx, new(int), claim)
		Expect(res.Err).NotTo(HaveOccurred())
		stat, err := os.Stat(path)
		Expect(err).NotTo(HaveOccurred())
		Expect(stat.ModTime().Equal(modTime)).To(BeTrue(), "a valid claim spec should not be rewritten")
		Expect(os.Remove(path)).To(Succeed())
		res, _ = d.prepareResourceClaim(ctx, new(int), claim)
		Expect(res.Err).NotTo(HaveOccurred())
		Expect(res.Devices).To(HaveLen(1))
		Expect(specFile()).NotTo(BeEmpty(), "the fast path must re-create the deleted claim spec")

		Expect(os.WriteFile(path, []byte("underspecified: true\n"), 0600)).To(Succeed())
		res, _ = d.prepareResourceClaim(ctx, new(int), claim)
		Expect(res.Err).NotTo(HaveOccurred())
		_, err = cdiapi.ReadSpec(path, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Remove(path)).To(Succeed())
		Expect(os.Mkdir(path, 0700)).To(Succeed())
		res, _ = d.prepareResourceClaim(ctx, new(int), claim)
		Expect(res.Err).To(HaveOccurred())
		Expect(res.Devices).To(BeEmpty())
	})

	It("records the applied configuration on the claim", func() {
		ctx := context.Background()
		claim := getClaim("claim-a")
		other := resourceapi.AllocatedDeviceStatus{Driver: "example.com/other", Pool: "pool", Device: "other"}
		claim.Status.Devices = []resourceapi.AllocatedDeviceStatus{other}
		_, err := fake.ResourceV1().ResourceClaims(namespace).UpdateStatus(ctx, claim, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		calls := statusUpdates(nil)

		result, err := d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Err).NotTo(HaveOccurred())
		Expect(result["claim-a-uid"].Devices).To(HaveLen(1))
		Expect(calls["claim-a"].Load()).To(Equal(int32(1)))

		claim = getClaim("claim-a")
		Expect(claim.Status.Devices).To(HaveLen(2))
		Expect(claim.Status.Devices[0]).To(Equal(other))
		device := &claim.Status.Devices[1]
		Expect(device.Driver).To(Equal(consts.DriverName))
		Expect(device.Pool).To(Equal("pool-a"))
		Expect(device.Device).To(Equal(deviceNames[0]))
		Expect(device.Data).NotTo(BeNil())
		Expect(string(device.Data.Raw)).To(ContainSubstring(`"kind":"VfConfig"`))
		Expect(device.NetworkData).To(BeNil())
		device.NetworkData = &resourceapi.NetworkDeviceData{InterfaceName: "existing"}
		_, err = fake.ResourceV1().ResourceClaims(namespace).UpdateStatus(ctx, claim, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		_, err = d.PrepareResourceClaims(ctx, []*resourceapi.ResourceClaim{claim})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls[claim.Name].Load()).To(Equal(int32(2)), "the cached prepare must not write device status")
		Expect(getClaim(claim.Name).Status.Devices).To(Equal(claim.Status.Devices))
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
