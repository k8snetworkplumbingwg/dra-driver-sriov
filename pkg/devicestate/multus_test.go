package devicestate

import (
	"encoding/json"
	"fmt"
	"sync"

	"go.uber.org/mock/gomock"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mockhost "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("Multus network mappings", func() {
	const resource = "example.com/rail"
	const pci = "0000:01:02.1"
	var m *Manager
	var vf resourceapi.Device
	var cfg *configapi.VfConfig
	BeforeEach(func() {
		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		net := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "rail", Namespace: "fabric", UID: "nad-uid", Annotations: map[string]string{consts.MultusResourceNameAnnotation: resource}}}
		m = &Manager{multusAutoAttach: true, k8sClient: flags.ClientSets{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(net).Build()}}
		vf = resourceapi.Device{Name: "vf", Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			consts.AttributeNetAttachDefName:      {StringValue: ptr.To("rail")},
			consts.AttributeNetAttachDefNamespace: {StringValue: ptr.To("fabric")},
		}}
		cfg = configapi.DefaultVfConfig()
		cfg.Driver = "default"
	})
	It("pins the administrator's NAD identity and enforces matching class configuration", func(ctx SpecContext) {
		cfg.RequireAutoAttach = true
		network, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		Expect(network).To(Equal(&types.MultusNetwork{Name: "rail", Namespace: "fabric", UID: "nad-uid"}))
		cfg.NetAttachDefName = "other"
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(MatchError(ContainSubstring("conflicts")))
		cfg.NetAttachDefName = "rail"
		cfg.NetAttachDefNamespace = "fabric"
		vf.Attributes = nil
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		cfg.NetAttachDefName = ""
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(HaveOccurred())
	})
	It("handles missing, partial and mismatched mappings", func(ctx SpecContext) {
		_, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, "different", pci)
		Expect(err).To(MatchError(ContainSubstring("advertise")))
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, "")
		Expect(err).To(MatchError(ContainSubstring("deviceID")))
		delete(vf.Attributes, consts.AttributeNetAttachDefNamespace)
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(MatchError(ContainSubstring("name and namespace")))
		vf.Attributes = nil
		net, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).NotTo(HaveOccurred())
		Expect(net).To(BeNil())
		cfg.RequireAutoAttach = true
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(MatchError(ContainSubstring("mapping is missing")))
		m.multusAutoAttach = false
		_, err = m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		Expect(err).To(MatchError(ContainSubstring("enabled")))
	})
	It("keeps a legacy unqualified class NAD usable without Multus resource attributes", func(ctx SpecContext) {
		vf.Attributes = nil
		cfg.NetAttachDefName = "standalone-network"
		for _, driver := range []string{"default", "vfio-pci"} {
			cfg.Driver = driver
			network, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, "", "")
			Expect(err).NotTo(HaveOccurred())
			Expect(network).To(BeNil())
		}
		cfg.RequireAutoAttach = true
		_, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, "", "")
		Expect(err).To(MatchError(ContainSubstring("resourceName and deviceID")))
	})
	It("rejects userspace bindings for a managed VF", func(ctx SpecContext) {
		for _, driver := range []string{"vfio-pci", "igb_uio", "uio_pci_generic"} {
			cfg.Driver = driver
			_, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
			Expect(err).To(MatchError(ContainSubstring("kernel VF driver")))
		}
	})
	DescribeTable("checks the current binding when no driver was requested", func(ctx SpecContext, driver string, usable bool) {
		original := host.GetHelpers()
		mock := mockhost.NewMockInterface(gomock.NewController(GinkgoT()))
		host.Helpers = mock
		DeferCleanup(func() { host.Helpers = original })
		mock.EXPECT().GetDriverByBusAndDevice(pci).Return(driver, nil)
		if driver != "" {
			mock.EXPECT().IsDpdkDriver(driver).Return(!usable)
		}
		cfg.Driver = ""
		network, err := m.resolveMultusNetwork(ctx, "tenant", vf, cfg, resource, pci)
		if usable {
			Expect(err).NotTo(HaveOccurred())
			Expect(network.Name).To(Equal("rail"))
		} else {
			Expect(err).To(MatchError(ContainSubstring("kernel VF driver")))
		}
	}, Entry("kernel VF", "iavf", true), Entry("userspace VF", "vfio-pci", false), Entry("unbound VF", "", false))
	It("preserves class requirements for wildcard and prioritized requests and blocks claim redirects", func() {
		params := func(source resourceapi.AllocationConfigSource, requests []string, cfg *configapi.VfConfig) resourceapi.DeviceAllocationConfiguration {
			raw, err := json.Marshal(cfg)
			Expect(err).NotTo(HaveOccurred())
			return resourceapi.DeviceAllocationConfiguration{Source: source, Requests: requests, DeviceConfiguration: resourceapi.DeviceConfiguration{Opaque: &resourceapi.OpaqueDeviceConfiguration{Driver: consts.DriverName, Parameters: runtime.RawExtension{Raw: raw}}}}
		}
		class := configapi.DefaultVfConfig()
		class.RequireAutoAttach = true
		class.NetAttachDefName = "rail"
		claim := configapi.DefaultVfConfig()
		claim.IfName = "net2"
		results := []resourceapi.DeviceRequestAllocationResult{{Driver: consts.DriverName, Request: "nic/first"}}
		for _, requests := range [][]string{nil, {"nic"}} {
			alloc := []resourceapi.DeviceAllocationConfiguration{params(resourceapi.AllocationConfigSourceClass, requests, class), params(resourceapi.AllocationConfigSourceClaim, []string{"nic/first"}, claim)}
			configs, err := getMapOfOpaqueDeviceConfigForDevice(configapi.Decoder, alloc, true, results)
			Expect(err).NotTo(HaveOccurred())
			got := configs["nic/first"]
			Expect(got.RequireAutoAttach).To(BeTrue())
			Expect(got.NetAttachDefName).To(Equal("rail"))
			Expect(got.IfName).To(Equal("net2"))
		}
		// A legacy VFIO claim can repeat the NAD named by its class.
		claim.NetAttachDefName, claim.Driver = "rail", "vfio-pci"
		alloc := []resourceapi.DeviceAllocationConfiguration{
			params(resourceapi.AllocationConfigSourceClass, []string{"nic"}, class),
			params(resourceapi.AllocationConfigSourceClaim, nil, claim),
		}
		configs, err := getMapOfOpaqueDeviceConfigForDevice(configapi.Decoder, alloc, true, results)
		Expect(err).NotTo(HaveOccurred())
		Expect(configs["nic/first"].NetAttachDefName).To(Equal("rail"))
		Expect(configs["nic/first"].Driver).To(Equal("vfio-pci"))
		claim.NetAttachDefNamespace = "untrusted"
		alloc[1] = params(resourceapi.AllocationConfigSourceClaim, nil, claim)
		_, err = getMapOfOpaqueDeviceConfigForDevice(configapi.Decoder, alloc, true, results)
		Expect(err).To(MatchError(ContainSubstring("DeviceClass")))
		for _, restricted := range []configapi.VfConfig{{NetAttachDefName: "other"}, {NetAttachDefNamespace: "other"}, {RequireAutoAttach: true}} {
			restricted.TypeMeta = claim.TypeMeta
			_, err := getMapOfOpaqueDeviceConfigForDevice(configapi.Decoder, []resourceapi.DeviceAllocationConfiguration{params(resourceapi.AllocationConfigSourceClaim, nil, &restricted)}, true, results)
			Expect(err).To(MatchError(ContainSubstring("DeviceClass")))
		}
	})
	It("reads consistent mapping snapshots while policies reconcile", func(ctx SpecContext) {
		m.allocatable = types.AllocatableDevices{"vf": vf}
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
