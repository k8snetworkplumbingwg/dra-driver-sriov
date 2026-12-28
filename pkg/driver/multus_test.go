package driver

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("Multus demo fixtures", func() {
	readObjects := func(path, kind string) []json.RawMessage {
		file, err := os.Open("../../demo/" + path)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(file.Close)
		decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
		var objects []json.RawMessage
		for {
			var raw json.RawMessage
			if err := decoder.Decode(&raw); errors.Is(err, io.EOF) {
				return objects
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			var meta metav1.TypeMeta
			Expect(json.Unmarshal(raw, &meta)).To(Succeed())
			if meta.Kind == kind {
				objects = append(objects, raw)
			}
		}
	}

	It("pins the interfaces named by the bond's member links", func() {
		templates := readObjects("multus-auto-attach-bond/bond.yaml", "ResourceClaimTemplate")
		Expect(templates).To(HaveLen(1))
		var template resourceapi.ResourceClaimTemplate
		Expect(json.Unmarshal(templates[0], &template)).To(Succeed())
		Expect(template.Spec.Spec.Devices.Config).To(BeEmpty())
		classes := map[string]resourceapi.DeviceClass{}
		for _, raw := range readObjects("multus-auto-attach-bond/bond.yaml", "DeviceClass") {
			var class resourceapi.DeviceClass
			Expect(json.Unmarshal(raw, &class)).To(Succeed())
			classes[class.Name] = class
		}
		names := map[string]string{}
		for _, request := range template.Spec.Spec.Devices.Requests {
			Expect(request.Exactly).NotTo(BeNil())
			class, found := classes[request.Exactly.DeviceClassName]
			Expect(found).To(BeTrue())
			Expect(class.Spec.Config).To(HaveLen(1))
			config := class.Spec.Config[0]
			Expect(config.Opaque).NotTo(BeNil())
			Expect(config.Opaque.Driver).To(Equal(consts.DriverName))
			var vf configapi.VfConfig
			Expect(json.Unmarshal(config.Opaque.Parameters.Raw, &vf)).To(Succeed())
			names[request.Name] = vf.IfName
		}
		Expect(names).To(Equal(map[string]string{"primary": "net1", "backup": "net2"}))

		var members []string
		for _, raw := range readObjects("multus-auto-attach-bond/bond.yaml", "NetworkAttachmentDefinition") {
			var nad nadv1.NetworkAttachmentDefinition
			Expect(json.Unmarshal(raw, &nad)).To(Succeed())
			var config struct {
				Type  string `json:"type"`
				Links []struct {
					Name string `json:"name"`
				} `json:"links"`
			}
			Expect(json.Unmarshal([]byte(nad.Spec.Config), &config)).To(Succeed())
			if config.Type == "bond" {
				for _, link := range config.Links {
					members = append(members, link.Name)
				}
			}
		}
		Expect(members).To(ConsistOf(names["primary"], names["backup"]))
	})

	It("uses distinct Whereabouts ranges for the two GPU/NIC rails", func() {
		networks := readObjects("multus-auto-attach-gpu-nic-pairs/gpu-nic-pairs.yaml", "NetworkAttachmentDefinition")
		Expect(networks).To(HaveLen(2))
		var ranges []string
		for _, raw := range networks {
			var nad nadv1.NetworkAttachmentDefinition
			Expect(json.Unmarshal(raw, &nad)).To(Succeed())
			var config struct {
				IPAM struct {
					Type  string `json:"type"`
					Range string `json:"range"`
				} `json:"ipam"`
			}
			Expect(json.Unmarshal([]byte(nad.Spec.Config), &config)).To(Succeed())
			Expect(config.IPAM.Type).To(Equal("whereabouts"))
			ranges = append(ranges, config.IPAM.Range)
		}
		Expect(ranges).To(ConsistOf("192.0.2.0/24", "198.51.100.0/24"))
	})
})

var _ = Describe("Multus attachments", func() {
	const annotation = consts.MultusNetworksAnnotation
	var d *Driver
	var pod *corev1.Pod
	var consumer resourceapi.ResourceClaimConsumerReference
	var vf *types.PreparedDevice
	var rail *nadv1.NetworkAttachmentDefinition
	newVF := func() *types.PreparedDevice {
		return &types.PreparedDevice{Config: configapi.DefaultVfConfig(), MultusResourceName: "example.com/rail", MultusNetwork: &types.MultusNetwork{Namespace: "fabric", Name: "rail"}}
	}
	var core *k8sfake.Clientset
	BeforeEach(func() {
		pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "worker", UID: "pod"}, Spec: corev1.PodSpec{NodeName: "node"}}
		core = k8sfake.NewClientset(pod)
		consumer = resourceapi.ResourceClaimConsumerReference{Resource: "pods", Name: pod.Name, UID: pod.UID}
		rail = &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "rail", Namespace: "fabric", UID: "net", Annotations: map[string]string{consts.MultusResourceNameAnnotation: "example.com/rail"}}, Spec: nadv1.NetworkAttachmentDefinitionSpec{Config: `{"cniVersion":"1.0.0","name":"rail","plugins":[{"type":"sriov","ipam":{"type":"whereabouts","range":"10.1.0.0/24"}},{"type":"sbr"}]}`}}
		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		bond := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "bond"}}
		obj := fake.NewClientBuilder().WithScheme(scheme).WithObjects(rail, bond).Build()
		d = &Driver{client: core, config: &types.Config{
			Flags: &types.Flags{NodeName: "node", DefaultInterfacePrefix: "net"}, K8sClient: flags.ClientSets{Client: obj},
		}}
		vf = newVF()
	})
	read := func(ctx SpecContext) *corev1.Pod {
		GinkgoHelper()
		p, err := core.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		return p
	}
	setAnnotation := func(ctx SpecContext, value string) {
		GinkgoHelper()
		p := read(ctx)
		p.Annotations = map[string]string{annotation: value}
		_, err := core.CoreV1().Pods(p.Namespace).Update(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
	}
	attach := func(ctx SpecContext, devices ...*types.PreparedDevice) error {
		return d.ensureMultusAttachments(ctx, pod.Namespace, consumer, devices)
	}

	It("selects the existing qualified NAD once and preserves its CNI chain", func(ctx SpecContext) {
		d.config.Flags.DefaultInterfacePrefix = ""
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(attach(ctx, vf)).To(Succeed())
		p := read(ctx)
		entries, err := parseMultusNetworks(p)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(ConsistOf(&nadv1.NetworkSelectionElement{Name: "rail", Namespace: "fabric", InterfaceRequest: "vfnet1"}))
		var nads nadv1.NetworkAttachmentDefinitionList
		Expect(d.config.K8sClient.List(ctx, &nads)).To(Succeed())
		Expect(nads.Items).To(HaveLen(2))
		var unchanged nadv1.NetworkAttachmentDefinition
		Expect(d.config.K8sClient.Get(ctx, client.ObjectKeyFromObject(rail), &unchanged)).To(Succeed())
		Expect(unchanged.Spec).To(Equal(rail.Spec))
	})
	It("preserves the namespace and text order before a dependent network", func(ctx SpecContext) {
		vf.IfName = "net1"
		setAnnotation(ctx, "bond@bond0")
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@net1,bond@bond0"))
	})
	It("uses the configured VF prefix and preserves an explicit companion name", func(ctx SpecContext) {
		d.config.Flags.DefaultInterfacePrefix = "rail"
		setAnnotation(ctx, "bond@net1")
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@rail1,bond@net1"))
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@rail1,bond@net1"))
	})
	DescribeTable("preserves unnamed manual companions for Multus to name",
		func(ctx SpecContext, manual, want string) {
			d.config.Flags.DefaultInterfacePrefix = ""
			setAnnotation(ctx, manual)
			Expect(attach(ctx)).To(Succeed(), "manual-only Pods keep implicit names")
			Expect(read(ctx).Annotations[annotation]).To(Equal(manual))
			Expect(attach(ctx, vf)).To(Succeed())
			Expect(read(ctx).Annotations[annotation]).To(Equal(want))
			core.ClearActions()
			Expect(attach(ctx, vf)).To(Succeed())
			Expect(read(ctx).Annotations[annotation]).To(Equal(want))
			for _, action := range core.Actions() {
				Expect(action.GetVerb()).NotTo(Equal("patch"))
			}
		},
		Entry("text", "bond", "fabric/rail@vfnet1,bond"),
		Entry("JSON", `[{"name":"bond"}]`, `[{"name":"rail","namespace":"fabric","interface":"vfnet1"},{"name":"bond"}]`),
	)
	DescribeTable("rejects a possible positional interface collision without patching",
		func(ctx SpecContext, manual, ifName string) {
			vf.IfName = ifName
			setAnnotation(ctx, manual)
			core.ClearActions()
			Expect(attach(ctx, vf)).To(MatchError(And(ContainSubstring(ifName), ContainSubstring("tenant/bond"))))
			Expect(read(ctx).Annotations[annotation]).To(Equal(manual))
			for _, action := range core.Actions() {
				Expect(action.GetVerb()).NotTo(Equal("patch"))
			}
		},
		Entry("text", "bond,fabric/rail@net2", "net2"),
		Entry("JSON", `[{"name":"bond"},{"name":"rail","namespace":"fabric","interface":"net2"}]`, "net2"),
		Entry("with unchanged text", "fabric/rail@net2,bond", "net2"),
		Entry("with unchanged JSON", `[{"name":"rail","namespace":"fabric","interface":"net2"},{"name":"bond"}]`, "net2"),
		Entry("with an index reachable when Multus prepends a default network", "bond,fabric/rail@net3", "net3"),
	)
	It("leaves an unchanged published annotation alone", func(ctx SpecContext) {
		vf.IfName = "net2"
		const published = "fabric/rail@net2,bond@bond0"
		setAnnotation(ctx, published)
		core.ClearActions()
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(published))
		for _, action := range core.Actions() {
			Expect(action.GetVerb()).NotTo(Equal("patch"))
		}
	})
	It("rejects duplicate explicit interface names on Multus replay", func(ctx SpecContext) {
		vf.IfName = "vfnet1"
		const published = "fabric/rail@vfnet1,bond@vfnet1"
		setAnnotation(ctx, published)
		core.ClearActions()
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring(`interface "vfnet1" is already selected`)))
		Expect(read(ctx).Annotations[annotation]).To(Equal(published))
		for _, action := range core.Actions() {
			Expect(action.GetVerb()).NotTo(Equal("patch"))
		}
	})
	DescribeTable("round-trips Multus text interface names on retry", func(ctx SpecContext, existing, ifName, want string) {
		setAnnotation(ctx, existing)
		vf.IfName = ifName
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(want))
		core.ClearActions()
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(want))
		for _, action := range core.Actions() {
			Expect(action.GetVerb()).NotTo(Equal("patch"))
		}
	},
		Entry("inserts a VF before a bond", "bond@bond0", "rail0", "fabric/rail@rail0,bond@bond0"),
		Entry("accepts a hyphenated interface", "bond@bond0", "rail-01", "fabric/rail@rail-01,bond@bond0"),
	)
	It("rejects interface names the NAD client does not accept in a text annotation", func(ctx SpecContext) {
		const manual = "bond@bond0"
		setAnnotation(ctx, manual)
		// The NAD client applies its DNS-1123 label rules to interface names.
		for _, name := range []string{"rail_0", "Rail0", "Bond_0.1", "rail 0", "rail/0", "rail@0", "rail,0", "rail[0"} {
			vf.IfName = name
			Expect(attach(ctx, vf)).To(HaveOccurred(), "requested interface %q", name)
			Expect(read(ctx).Annotations[annotation]).To(Equal(manual))
		}
		for _, invalid := range []string{"fabric/Bad_NAD@rail0", "bad_ns/rail@rail0", "bond@one@two", "bond@rail_0", "bond@Bond0"} {
			setAnnotation(ctx, invalid)
			_, err := parseMultusNetworks(read(ctx))
			Expect(err).To(HaveOccurred(), "existing selection %q", invalid)
		}
	})
	It("treats an existing selection of the mapped NAD as already published", func(ctx SpecContext) {
		const manual = `{"name":"rail","namespace":"fabric","interface":"custom","extension":9007199254740993}`
		setAnnotation(ctx, "["+manual+"]")
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("[" + manual + "]"))
		core.ClearActions()
		next := newVF()
		Expect(attach(ctx, next, vf)).To(Succeed())
		want := "[" + manual + `,{"name":"rail","namespace":"fabric","interface":"net1"}]`
		Expect(read(ctx).Annotations[annotation]).To(Equal(want))
		core.ClearActions()
		Expect(attach(ctx, next, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(want))
		for _, action := range core.Actions() {
			Expect(action.GetVerb()).NotTo(Equal("patch"))
		}
	})
	DescribeTable("keeps matched bond members ahead of their companions",
		func(ctx SpecContext, initial, want string) {
			setAnnotation(ctx, initial)
			named := newVF()
			vf.IfName, named.IfName = "net1", "net2"
			Expect(attach(ctx, vf, named)).To(Succeed())
			Expect(read(ctx).Annotations[annotation]).To(Equal(want))
			core.ClearActions()
			Expect(attach(ctx, vf, named)).To(Succeed())
			Expect(read(ctx).Annotations[annotation]).To(Equal(want))
			for _, action := range core.Actions() {
				Expect(action.GetVerb()).NotTo(Equal("patch"))
			}
		},
		Entry("with a partial text annotation", "bond@bond0,fabric/rail@net2,bond", "fabric/rail@net1,fabric/rail@net2,bond@bond0,bond"),
		Entry("with a complete JSON annotation", `[{"name":"bond","extension":9007199254740993},{"name":"rail","namespace":"fabric","interface":"net1"},{"name":"bond","interface":"bond0"},{"name":"rail","namespace":"fabric","interface":"net2"}]`,
			`[{"name":"rail","namespace":"fabric","interface":"net1"},{"name":"rail","namespace":"fabric","interface":"net2"},{"name":"bond","extension":9007199254740993},{"name":"bond","interface":"bond0"}]`),
	)
	It("rejects existing selections in reverse VF order for one resource", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "other", "other", ""
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		next := newVF()
		next.MultusNetwork.Name = other.Name
		const reversed = "fabric/other@net2,fabric/rail@net1,bond@bond0"
		setAnnotation(ctx, reversed)
		Expect(attach(ctx, vf, next)).To(MatchError(ContainSubstring("allocated VF order")))
		Expect(read(ctx).Annotations[annotation]).To(Equal(reversed))
	})
	It("renders a dotted NAD and its existing text companion as JSON", func(ctx SpecContext) {
		dotted := rail.DeepCopy()
		dotted.Name, dotted.UID, dotted.ResourceVersion = "rail.prod", "dotted", ""
		Expect(d.config.K8sClient.Create(ctx, dotted)).To(Succeed())
		vf.MultusNetwork.Name = dotted.Name
		setAnnotation(ctx, "bond@bond0")
		Expect(attach(ctx, vf)).To(Succeed())
		value := read(ctx).Annotations[annotation]
		Expect(value).To(MatchJSON(`[
			{"name":"rail.prod","namespace":"fabric","interface":"net1"},
			{"name":"bond","namespace":"tenant","interface":"bond0"}
		]`))
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(value))
	})
	It("keeps generated interface names clear of explicit names", func(ctx SpecContext) {
		named := newVF()
		named.IfName = "net1"
		Expect(attach(ctx, vf, named)).To(Succeed())
		got := read(ctx)
		entries, err := parseMultusNetworks(got)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(2))
		Expect(entries[0].InterfaceRequest).To(Equal("net2"))
		Expect(entries[1].InterfaceRequest).To(Equal("net1"))
		Expect(attach(ctx, vf, named)).To(Succeed())
		Expect(read(ctx).Annotations).To(Equal(got.Annotations))
	})
	It("recomputes the patch on conflict and preserves a concurrent manual entry", func(ctx SpecContext) {
		once := true
		gvr := corev1.SchemeGroupVersion.WithResource("pods")
		core.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if !once {
				return false, nil, nil
			}
			once = false
			p := pod.DeepCopy()
			p.Annotations = map[string]string{annotation: "bond@bond0"}
			Expect(core.Tracker().Update(gvr, p, p.Namespace)).To(Succeed())
			return true, nil, apierrors.NewConflict(gvr.GroupResource(), p.Name, nil)
		})
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@net1,bond@bond0"))
	})
	It("leaves an unmanaged claim alone", func(ctx SpecContext) {
		Expect(attach(ctx, &types.PreparedDevice{})).To(Succeed())
		Expect(core.Actions()).To(BeEmpty())
	})
	It("fails if an allocated NAD is missing or advertises another resource", func(ctx SpecContext) {
		vf.MultusResourceName = "example.com/other"
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("changed")))
		vf.MultusResourceName = "example.com/rail"
		Expect(d.config.K8sClient.Delete(ctx, rail)).To(Succeed())
		Expect(apierrors.IsNotFound(attach(ctx, vf))).To(BeTrue())
		Expect(read(ctx).Annotations).To(BeEmpty())
	})
	It("accepts a replaced NAD and republishes the selection exactly once", func(ctx SpecContext) {
		Expect(attach(ctx, vf)).To(Succeed())
		expectation := `[{"name":"rail","namespace":"fabric","interface":"net1"}]`
		Expect(read(ctx).Annotations[annotation]).To(MatchJSON(expectation))
		replacement := rail.DeepCopy()
		replacement.UID, replacement.ResourceVersion = "replaced", ""
		Expect(d.config.K8sClient.Delete(ctx, rail)).To(Succeed())
		Expect(d.config.K8sClient.Create(ctx, replacement)).To(Succeed())
		core.ClearActions()
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(MatchJSON(expectation))
		for _, action := range core.Actions() {
			Expect(action.GetVerb()).NotTo(Equal("patch"))
		}
	})
	It("orders template VFs first, then extended-resource VFs by request mapping", func(ctx SpecContext) {
		vf.ClaimNamespacedName.Name, vf.IfName = "z-template", "template"
		first, second := newVF(), newVF()
		alternate := rail.DeepCopy()
		alternate.Name, alternate.UID, alternate.ResourceVersion = "alternate", "alternate", ""
		Expect(d.config.K8sClient.Create(ctx, alternate)).To(Succeed())
		first.MultusNetwork = &types.MultusNetwork{Name: alternate.Name, Namespace: alternate.Namespace}
		first.ClaimNamespacedName.Name, second.ClaimNamespacedName.Name = "a-extended", "a-extended"
		first.IfName, second.IfName = "first", "second"
		first.Device.RequestNames = []string{"req-first"}
		second.Device.RequestNames = []string{"req-second"}
		p := read(ctx)
		railRequest := corev1.ResourceList{corev1.ResourceName(vf.MultusResourceName): resource.MustParse("1")}
		p.Spec.Containers = []corev1.Container{
			{Name: "worker", Resources: corev1.ResourceRequirements{Limits: railRequest}},
			{Name: "peer", Resources: corev1.ResourceRequirements{Limits: railRequest}},
		}
		p, err := core.CoreV1().Pods(p.Namespace).Update(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		p.Status.ResourceClaimStatuses = []corev1.PodResourceClaimStatus{{Name: "nic", ResourceClaimName: &vf.ClaimNamespacedName.Name}}
		p.Status.ExtendedResourceClaimStatus = &corev1.PodExtendedResourceClaimStatus{
			ResourceClaimName: first.ClaimNamespacedName.Name,
			RequestMappings: []corev1.ContainerExtendedResourceRequest{
				{ContainerName: "worker", ResourceName: vf.MultusResourceName, RequestName: "req-first"},
				{ContainerName: "peer", ResourceName: vf.MultusResourceName, RequestName: "req-second"},
			},
		}
		_, err = core.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		second.Device.RequestNames = []string{"unknown"}
		Expect(attach(ctx, second, first, vf)).To(MatchError(ContainSubstring("no request mapping")))
		Expect(read(ctx).Annotations).To(BeEmpty())
		second.Device.RequestNames = []string{"req-second"}
		p = read(ctx)
		const otherResource = "example.com/other"
		p.Status.ExtendedResourceClaimStatus.RequestMappings[1].ResourceName = otherResource
		_, err = core.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(attach(ctx, second, first, vf)).To(MatchError(And(ContainSubstring(otherResource), ContainSubstring(vf.MultusResourceName))))
		Expect(read(ctx).Annotations).To(BeEmpty())
		p = read(ctx)
		p.Status.ExtendedResourceClaimStatus.RequestMappings[1].ResourceName = vf.MultusResourceName
		_, err = core.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(attach(ctx, second, first, vf)).To(Succeed())
		p = read(ctx)
		entries, err := parseMultusNetworks(p)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(3))
		Expect([]string{entries[0].Name, entries[1].Name, entries[2].Name}).To(Equal([]string{"rail", "alternate", "rail"}))
		Expect([]string{entries[0].InterfaceRequest, entries[1].InterfaceRequest, entries[2].InterfaceRequest}).To(Equal([]string{"template", "first", "second"}))
		// A retry leaves the published annotation exactly as it is.
		Expect(attach(ctx, vf, second, first)).To(Succeed())
		Expect(read(ctx).Annotations).To(Equal(p.Annotations))
	})
	It("rejects a device-plugin VF on the managed resource before changing the Pod", func(ctx SpecContext) {
		const manual = "bond@manual0"
		setAnnotation(ctx, manual)
		p := read(ctx)
		railRequest := corev1.ResourceList{corev1.ResourceName(vf.MultusResourceName): resource.MustParse("1")}
		p.Spec.Containers = []corev1.Container{{Name: "worker", Resources: corev1.ResourceRequirements{Requests: railRequest}}}
		p, err := core.CoreV1().Pods(p.Namespace).Update(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("worker requests device-plugin resource example.com/rail")))
		Expect(read(ctx).Annotations[annotation]).To(Equal(manual))

		limits := railRequest.DeepCopy()
		limits["example.com/other"] = resource.MustParse("1")
		p.Spec.InitContainers = []corev1.Container{{Name: "setup", Resources: corev1.ResourceRequirements{Limits: limits}}}
		p, err = core.CoreV1().Pods(p.Namespace).Update(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		p.Status.ExtendedResourceClaimStatus = &corev1.PodExtendedResourceClaimStatus{
			ResourceClaimName: "extended",
			RequestMappings: []corev1.ContainerExtendedResourceRequest{
				{ContainerName: "worker", ResourceName: vf.MultusResourceName, RequestName: "req1"},
				{ContainerName: "setup", ResourceName: "example.com/other", RequestName: "req2"},
			},
		}
		_, err = core.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("setup requests device-plugin resource example.com/rail")))
		Expect(read(ctx).Annotations[annotation]).To(Equal(manual))
	})
	It("allows a device-plugin VF on a different resource", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "other", "other", ""
		other.Annotations[consts.MultusResourceNameAnnotation] = "example.com/other"
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		setAnnotation(ctx, "bond@manual0")
		p := read(ctx)
		p.Spec.Containers = []corev1.Container{{Name: "worker", Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"example.com/other": resource.MustParse("1")},
		}}}
		_, err := core.CoreV1().Pods(p.Namespace).Update(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@net1,bond@manual0"))
	})
	It("rejects a Pod that mixes manual and automatic selections", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "other", "other", ""
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		const networks = "fabric/other@manual0,fabric/rail"
		setAnnotation(ctx, networks)
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring(
			"pod tenant/worker mixes the manual Multus selection fabric/other with automatically attached VFs")))
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("submit it without the " + annotation + " annotation")))
		Expect(read(ctx).Annotations[annotation]).To(Equal(networks))
	})
	It("rejects a requested interface already used by another Pod network", func(ctx SpecContext) {
		const networks = "bond@net1"
		setAnnotation(ctx, networks)
		vf.IfName = "net1"
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring(`interface "net1" is already selected`)))
		Expect(read(ctx).Annotations[annotation]).To(Equal(networks))
	})
	It("parses pretty-printed JSON with newlines and blank lines", func(ctx SpecContext) {
		setAnnotation(ctx, "[\n  {\n    \"name\": \"rail\",\n\n    \"namespace\": \"fabric\"\n  },\n  {\n    \"name\": \"bond\"\n  }\n]")
		entries, err := parseMultusNetworks(read(ctx))
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(ConsistOf(
			&nadv1.NetworkSelectionElement{Name: "rail", Namespace: "fabric"},
			&nadv1.NetworkSelectionElement{Name: "bond", Namespace: pod.Namespace},
		))
	})
	It("inserts selections in the order Multus consumes PCI addresses across resources", func(ctx SpecContext) {
		alt := rail.DeepCopy()
		alt.Name, alt.UID, alt.ResourceVersion = "alt", "alt", ""
		alt.Annotations[consts.MultusResourceNameAnnotation] = "example.com/alt"
		Expect(d.config.K8sClient.Create(ctx, alt)).To(Succeed())

		// Devices arrive out of Multus order: claim "second" (C, B) precedes claim "first" (A).
		a := newVF()
		a.ClaimNamespacedName.Name, a.IfName = "first", "net9"
		b := newVF()
		b.MultusResourceName, b.MultusNetwork, b.ClaimNamespacedName.Name, b.IfName = "example.com/alt", &types.MultusNetwork{Namespace: "fabric", Name: "alt"}, "second", "alt0"
		c := newVF()
		c.ClaimNamespacedName.Name = "second"
		p := read(ctx)
		p.Status.ResourceClaimStatuses = []corev1.PodResourceClaimStatus{
			{Name: "b", ResourceClaimName: &c.ClaimNamespacedName.Name},
			{Name: "a", ResourceClaimName: &a.ClaimNamespacedName.Name},
		}
		_, err := core.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())

		// The devices arrive jumbled: within claim "second" the allocation order is C then B.
		Expect(attach(ctx, a, c, b)).To(Succeed())
		// Multus assigns the rail PCI addresses to the rail selections in claim
		// order (C before A) and the alt address to the alt selection between them.
		Expect(read(ctx).Annotations[annotation]).To(MatchJSON(`[
			{"name": "rail", "namespace": "fabric", "interface": "net1"},
			{"name": "alt", "namespace": "fabric", "interface": "alt0"},
			{"name": "rail", "namespace": "fabric", "interface": "net9"}
		]`))
	})
	It("fails a retry whose published NAD was re-annotated", func(ctx SpecContext) {
		Expect(attach(ctx, vf)).To(Succeed())
		expectation := `[{"name":"rail","namespace":"fabric","interface":"net1"}]`
		Expect(read(ctx).Annotations[annotation]).To(MatchJSON(expectation))
		// The published selection makes the retry take the idempotent path;
		// a NAD whose resource annotation changed must still fail it.
		reannotated := rail.DeepCopy()
		reannotated.Annotations[consts.MultusResourceNameAnnotation] = "example.com/other"
		Expect(d.config.K8sClient.Update(ctx, reannotated)).To(Succeed())
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("NAD fabric/rail changed since device")))
		core.ClearActions()
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("NAD fabric/rail changed since device")))
		Expect(read(ctx).Annotations[annotation]).To(MatchJSON(expectation))
		for _, action := range core.Actions() {
			Expect(action.GetVerb()).NotTo(Equal("patch"))
		}
	})

	It("rejects a Multus resource shared by mapped and unmapped VFs", func(ctx SpecContext) {
		// Multus serves a resource's PCI addresses in order, so a selection
		// for the mapped VF could receive the unmapped VF's address.
		mapped := newVF()
		unmapped := newVF()
		unmapped.MultusNetwork = nil
		Expect(attach(ctx, mapped, unmapped)).To(MatchError(ContainSubstring(
			"multus resource example.com/rail is shared by mapped and unmapped VFs")))
		Expect(read(ctx).Annotations[annotation]).To(BeEmpty())
		// Every VF of the resource mapped, or none, keeps working.
		Expect(attach(ctx, mapped, newVF())).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(MatchJSON(`[
			{"name": "rail", "namespace": "fabric", "interface": "net1"},
			{"name": "rail", "namespace": "fabric", "interface": "net2"}
		]`))
		Expect(attach(ctx, mapped, unmapped)).To(MatchError(ContainSubstring(
			"multus resource example.com/rail is shared by mapped and unmapped VFs")))
	})

	It("rejects duplicate requested interface names", func(ctx SpecContext) {
		vf.IfName = "net1"
		next := newVF()
		next.IfName = vf.IfName
		Expect(attach(ctx, vf, next)).To(MatchError(ContainSubstring("already selected")))
	})
	It("rejects malformed networks and wrong Pod identities before patching", func(ctx SpecContext) {
		setAnnotation(ctx, "[null]")
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("invalid Multus")))
		consumer.UID = "other"
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("reserved")))
		for _, action := range core.Actions() {
			Expect(strings.EqualFold(action.GetVerb(), "patch")).To(BeFalse())
		}
	})

	Describe("planning helpers", func() {
		It("reserves existing and requested names before generating new ones", func() {
			added := []*nadv1.NetworkSelectionElement{{}, {InterfaceRequest: "vfnet2"}}
			interfaces := map[string]bool{"vfnet1": true}
			Expect(assignInterfaceNames(added, interfaces, "vfnet")).To(Succeed())
			Expect(added[0].InterfaceRequest).To(Equal("vfnet3"))
		})
	})
})
