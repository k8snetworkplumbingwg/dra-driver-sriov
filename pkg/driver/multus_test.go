package driver

import (
	"encoding/json"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("Multus attachments", func() {
	const annotation = consts.MultusNetworksAnnotation
	var d *Driver
	var pod *corev1.Pod
	var consumer resourceapi.ResourceClaimConsumerReference
	var vf *types.PreparedDevice
	var rail *nadv1.NetworkAttachmentDefinition
	newVF := func() *types.PreparedDevice {
		return &types.PreparedDevice{Config: configapi.DefaultVfConfig(), MultusResourceName: "example.com/rail", MultusNetwork: &types.MultusNetwork{Namespace: "fabric", Name: "rail", UID: "net"}}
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
		d = &Driver{client: core, config: &types.Config{Flags: &types.Flags{NodeName: "node"}, K8sClient: flags.ClientSets{Client: obj}}}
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
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(attach(ctx, vf)).To(Succeed())
		p := read(ctx)
		entries, err := parseMultusNetworks(p)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(ConsistOf(&nadv1.NetworkSelectionElement{Name: "rail", Namespace: "fabric", InterfaceRequest: "net1"}))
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
	It("counts each existing VF selection once across claims and retries", func(ctx SpecContext) {
		const manual = `{"name":"rail","namespace":"fabric","interface":"custom","extension":9007199254740993}`
		setAnnotation(ctx, "["+manual+"]")
		vf.ClaimNamespacedName.Name = "first"
		next := newVF()
		next.ClaimNamespacedName.Name = "second"
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("[" + manual + "]"))
		Expect(attach(ctx, next, vf)).To(Succeed())
		got := read(ctx).Annotations[annotation]
		Expect(got).To(ContainSubstring(manual))
		var entries []json.RawMessage
		Expect(json.Unmarshal([]byte(got), &entries)).To(Succeed())
		Expect(entries).To(HaveLen(2))
		Expect(attach(ctx, vf, next)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(got))
	})
	It("matches explicitly named interfaces before unnamed allocations", func(ctx SpecContext) {
		setAnnotation(ctx, "fabric/rail@net2,bond@bond0")
		named := newVF()
		named.IfName = "net2"
		Expect(attach(ctx, vf, named)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@net1,fabric/rail@net2,bond@bond0"))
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
	It("reserves strict NAD matches before flexible manual network matches", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name = "other"
		other.UID = "other"
		other.ResourceVersion = ""
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		flexible := newVF()
		flexible.MultusNetwork = &types.MultusNetwork{Name: "other", Namespace: "fabric", UID: "other"}
		vf.Config = &configapi.VfConfig{RequireAutoAttach: true}
		setAnnotation(ctx, "fabric/rail")
		Expect(attach(ctx, flexible, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/other@net1,fabric/rail"))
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
	It("fails if an allocated NAD is missing, replaced, or advertises another resource", func(ctx SpecContext) {
		vf.MultusNetwork.UID = "previous"
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("changed")))
		vf.MultusNetwork.UID = rail.UID
		vf.MultusResourceName = "example.com/other"
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("changed")))
		Expect(d.config.K8sClient.Delete(ctx, rail)).To(Succeed())
		Expect(apierrors.IsNotFound(attach(ctx, vf))).To(BeTrue())
		Expect(read(ctx).Annotations).To(BeEmpty())
	})
	It("preserves an optional manual network but enforces a required NAD", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name = "other"
		other.ResourceVersion = ""
		other.UID = "other"
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		setAnnotation(ctx, "fabric/other")
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/other"))
		vf.Config.RequireAutoAttach = true
		Expect(attach(ctx, vf)).To(MatchError(ContainSubstring("conflicts")))
	})
	It("preserves the first interface across a later claim in Multus PCI order", func(ctx SpecContext) {
		vf.ClaimNamespacedName.Name = "z"
		next := newVF()
		next.ClaimNamespacedName.Name, next.IfName = "a", "net2"
		p := read(ctx)
		p.Status.ResourceClaimStatuses = []corev1.PodResourceClaimStatus{
			{Name: "first", ResourceClaimName: &vf.ClaimNamespacedName.Name},
			{Name: "second", ResourceClaimName: &next.ClaimNamespacedName.Name},
		}
		_, err := core.CoreV1().Pods(p.Namespace).UpdateStatus(ctx, p, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(attach(ctx, next, vf)).To(Succeed())
		p = read(ctx)
		entries, err := parseMultusNetworks(p)
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(2))
		Expect(entries[0].InterfaceRequest).To(Equal("net1"))
		Expect(entries[1].InterfaceRequest).To(Equal("net2"))
		Expect(attach(ctx, next, vf)).To(Succeed())
		Expect(read(ctx).Annotations).To(Equal(p.Annotations))
	})
	It("counts the manual network for an unmanaged VF on the same resource", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "manual", "manual", ""
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		setAnnotation(ctx, "fabric/manual")
		manual := &types.PreparedDevice{MultusResourceName: vf.MultusResourceName}
		vf.Config.RequireAutoAttach = true
		Expect(attach(ctx, manual, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/manual,fabric/rail@net2"))
		Expect(attach(ctx, manual, vf)).To(Succeed())
		setAnnotation(ctx, "fabric/rail")
		Expect(attach(ctx, manual, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail,fabric/rail@net2"))
		setAnnotation(ctx, "")
		Expect(attach(ctx, manual, vf)).To(MatchError(ContainSubstring("needs a manual")))
	})
	It("consumes manual NADs on a shared rail in the order supplied", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "other", "other", ""
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		const networks = "fabric/other,fabric/rail"
		setAnnotation(ctx, networks)
		Expect(attach(ctx, vf, newVF())).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(networks))
	})
	It("honors the effective interface of an unnamed manual entry", func(ctx SpecContext) {
		setAnnotation(ctx, "fabric/rail")
		vf.IfName = "net1"
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail"))
		vf.IfName = "net2"
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@net2"))
		setAnnotation(ctx, "fabric/rail")
		newDevice := newVF()
		newDevice.IfName = "rail0"
		Expect(attach(ctx, newDevice, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal("fabric/rail@rail0,fabric/rail@net2"))
	})
	It("keeps the requested interface on a manual rail when another rail is inserted", func(ctx SpecContext) {
		other := rail.DeepCopy()
		other.Name, other.UID, other.ResourceVersion = "other", "other", ""
		other.Annotations[consts.MultusResourceNameAnnotation] = "example.com/other"
		Expect(d.config.K8sClient.Create(ctx, other)).To(Succeed())
		second := newVF()
		second.MultusResourceName = "example.com/other"
		second.MultusNetwork = &types.MultusNetwork{Namespace: "fabric", Name: "other", UID: "other"}
		vf.IfName = "net1"
		setAnnotation(ctx, `[{"name":"rail","namespace":"fabric","extension":9007199254740993}]`)
		Expect(attach(ctx, vf, second)).To(Succeed())
		value := read(ctx).Annotations[annotation]
		var entries []map[string]json.RawMessage
		Expect(json.Unmarshal([]byte(value), &entries)).To(Succeed())
		Expect(entries).To(HaveLen(2))
		Expect(string(entries[0]["interface"])).To(Equal(`"net2"`))
		Expect(string(entries[1]["interface"])).To(Equal(`"net1"`))
		Expect(string(entries[1]["extension"])).To(Equal("9007199254740993"))
		Expect(attach(ctx, vf, second)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(value))
	})
	It("recognizes the legacy interface spelling without rewriting the annotation", func(ctx SpecContext) {
		const annotationValue = `[{"name":"rail","namespace":"fabric","interfaceRequest":"rail0"}]`
		setAnnotation(ctx, annotationValue)
		vf.IfName = "rail0"
		Expect(attach(ctx, vf)).To(Succeed())
		Expect(read(ctx).Annotations[annotation]).To(Equal(annotationValue))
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
})
