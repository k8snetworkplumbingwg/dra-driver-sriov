package driver

import (
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	drapbv1 "k8s.io/kubelet/pkg/apis/dra/v1beta1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var _ = Describe("Multus attachments", func() {
	Context("renderShadowConfig", func() {
		It("preserves the source network name, IPAM and extension precision", func() {
			source := &nadv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "rail-a"},
				Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"type":"sriov","cniVersion":"1.0.0","ipam":{"type":"host-local","subnet":"10.20.0.0/24"},"extension":9007199254740993}`},
			}
			rendered, err := renderShadowConfig(source, "0000:15:10.0")
			Expect(err).NotTo(HaveOccurred())

			var config map[string]json.RawMessage
			Expect(json.Unmarshal([]byte(rendered), &config)).To(Succeed())
			Expect(string(config["name"])).To(Equal(`"rail-a"`))
			Expect(string(config["deviceID"])).To(Equal(`"0000:15:10.0"`))
			Expect(string(config["ipam"])).To(ContainSubstring("10.20.0.0/24"))
			Expect(string(config["extension"])).To(Equal("9007199254740993"))
		})

		It("sets the PCI device ID for a host-device plugin", func() {
			source := &nadv1.NetworkAttachmentDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: "rail-a"},
				Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"type":"host-device"}`},
			}
			rendered, err := renderShadowConfig(source, "0000:15:10.0")
			Expect(err).NotTo(HaveOccurred())
			Expect(rendered).To(ContainSubstring(`"deviceID":"0000:15:10.0"`))
		})

		DescribeTable("rejects an unsupported template",
			func(config string) {
				source := &nadv1.NetworkAttachmentDefinition{Spec: nadv1.NetworkAttachmentDefinitionSpec{Config: config}}
				_, err := renderShadowConfig(source, "0000:15:10.0")
				Expect(err).To(HaveOccurred())
			},
			Entry("null configuration", `null`),
			Entry("missing plugin type", `{}`),
			Entry("non-string plugin type", `{"type":true}`),
			Entry("plugin list", `{"plugins":[{"type":"sriov"}]}`),
			Entry("conflicting device ID", `{"type":"sriov","deviceID":"0000:29:10.0"}`),
		)
	})

	Context("networkTemplate", func() {
		It("uses the NAD name and namespace from VfConfig", func() {
			device := &types.PreparedDevice{Config: &configapi.VfConfig{NetAttachDefName: "common", NetAttachDefNamespace: "infra"}}
			ref, err := networkTemplate(device, "workload")
			Expect(err).NotTo(HaveOccurred())
			Expect(ref).To(Equal(client.ObjectKey{Namespace: "infra", Name: "common"}))
		})

		It("resolves a device attribute relative to the Pod namespace", func() {
			device := &types.PreparedDevice{
				Config: configapi.DefaultVfConfig(),
				DeviceAttributes: map[string]resourceapi.DeviceAttribute{
					consts.AttributeNetAttachDefName: {StringValue: ptr.To("rail-b")},
				},
			}
			ref, err := networkTemplate(device, "workload")
			Expect(err).NotTo(HaveOccurred())
			Expect(ref).To(Equal(client.ObjectKey{Namespace: "workload", Name: "rail-b"}))
		})

		It("rejects a device attribute that conflicts with VfConfig", func() {
			device := &types.PreparedDevice{
				Config: &configapi.VfConfig{NetAttachDefName: "conflicting"},
				DeviceAttributes: map[string]resourceapi.DeviceAttribute{
					consts.AttributeNetAttachDefName: {StringValue: ptr.To("rail-b")},
				},
			}
			_, err := networkTemplate(device, "workload")
			Expect(err).To(MatchError(ContainSubstring("conflicts with VfConfig")))
		})

		DescribeTable("rejects a non-string NAD attribute",
			func(attr string) {
				device := &types.PreparedDevice{
					Config: configapi.DefaultVfConfig(),
					DeviceAttributes: map[string]resourceapi.DeviceAttribute{
						consts.AttributeNetAttachDefName: {StringValue: ptr.To("rail-b")},
					},
				}
				device.DeviceAttributes[attr] = resourceapi.DeviceAttribute{IntValue: new(int64)}
				_, err := networkTemplate(device, "workload")
				Expect(err).To(MatchError(ContainSubstring(attr)))
			},
			Entry("name", consts.AttributeNetAttachDefName),
			Entry("namespace", consts.AttributeNetAttachDefNamespace),
		)
	})

	Context("parseMultusNetworks", func() {
		It("returns no selections when the annotation is missing", func() {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "test"}}
			selections, err := parseMultusNetworks(pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(selections).To(BeNil())
		})

		It("rejects a null network selection", func() {
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "workload", Namespace: "test",
				Annotations: map[string]string{consts.MultusNetworksAnnotation: "[null]"},
			}}
			_, err := parseMultusNetworks(pod)
			Expect(err).To(HaveOccurred())
		})
	})

	It("skips automatic attachment when there are no prepared devices", func(ctx SpecContext) {
		d := &Driver{}
		Expect(d.ensureMultusAttachments(ctx, &resourceapi.ResourceClaim{}, resourceapi.ResourceClaimConsumerReference{}, nil)).To(Succeed())
	})

	DescribeTable("prepares and cleans up automatic Multus attachments",
		testMultusAttachments,
		Entry("automatic", multusAttachmentScenario{}),
		Entry("comma-separated bond", multusAttachmentScenario{annotation: "bonded@bond0"}),
		Entry("JSON bond", multusAttachmentScenario{annotation: `[{"name":"bonded","interface":"bond0"}]`}),
		Entry("manual template", multusAttachmentScenario{annotation: "template@net1", manual: true, annotated: true}),
		Entry("match selected resource name", multusAttachmentScenario{annotation: "template@net1", manual: true, matchResource: true, annotated: true}),
		Entry("reject resource-bearing template", multusAttachmentScenario{annotated: true}),
		Entry("reject manual selection without a resource name", multusAttachmentScenario{annotation: "template@net1", manual: true}),
	)

	It("returns a not-found error for a selected NAD that is missing", func(ctx SpecContext) {
		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		d := &Driver{config: &types.Config{K8sClient: flags.ClientSets{
			Client: fake.NewClientBuilder().WithScheme(scheme).Build(),
		}}}
		selections := []*nadv1.NetworkSelectionElement{{Namespace: "test", Name: "missing"}}
		_, _, err := d.selectedMultusNetworks(ctx, selections)
		Expect(err).To(MatchError(ContainSubstring("test/missing")))
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
	})

	It("preserves other claims and concurrent Pod changes during attachment cleanup", func(ctx SpecContext) {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: "workload", Namespace: "test", UID: "pod-uid",
			Annotations: map[string]string{consts.MultusNetworksAnnotation: `[{"name":"generated"},{"name":"other-claim"},{"name":"generated","namespace":"other"}]`},
		}}
		generated := newMultusAttachment(pod, "claim-uid", "vf-a", "")
		generated.Name = "generated"
		other := newMultusAttachment(pod, "other-claim-uid", "vf-b", "")
		other.Name = "other-claim"
		previousPod := pod.DeepCopy()
		previousPod.UID = "previous-pod-uid"
		previous := newMultusAttachment(previousPod, "claim-uid", "vf-c", "")
		previous.Name = "previous-pod"
		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		objects := fake.NewClientBuilder().WithScheme(scheme).WithObjects(generated, other, previous).Build()
		core := k8sfake.NewClientset(pod)
		pods := core.CoreV1().Pods(pod.Namespace)
		d := &Driver{client: core, config: &types.Config{K8sClient: flags.ClientSets{Client: objects}}}

		const manual = `{"name":"manual","interface":"net1","extension":9007199254740993}`
		podResource := corev1.SchemeGroupVersion.WithResource("pods")
		conflict := true
		core.PrependReactor("patch", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if !conflict {
				return false, nil, nil
			}
			conflict = false
			Expect(objects.Get(ctx, client.ObjectKeyFromObject(generated), &nadv1.NetworkAttachmentDefinition{})).To(Succeed())
			obj, err := core.Tracker().Get(podResource, pod.Namespace, pod.Name)
			Expect(err).NotTo(HaveOccurred())
			current := obj.(*corev1.Pod)
			annotation := current.Annotations[consts.MultusNetworksAnnotation]
			current.Annotations[consts.MultusNetworksAnnotation] = strings.TrimSuffix(annotation, "]") + "," + manual + "]"
			Expect(core.Tracker().Update(podResource, current, pod.Namespace)).To(Succeed())
			return true, nil, apierrors.NewConflict(podResource.GroupResource(), pod.Name, nil)
		})

		consumer := &resourceapi.ResourceClaimConsumerReference{Resource: "pods", Name: pod.Name, UID: pod.UID}
		Expect(d.deleteMultusAttachments(ctx, pod.Namespace, "claim-uid", consumer)).To(Succeed())
		current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Annotations[consts.MultusNetworksAnnotation]).To(Equal(`[{"name":"other-claim"},{"name":"generated","namespace":"other"},` + manual + `]`))
		err = objects.Get(ctx, client.ObjectKeyFromObject(generated), &nadv1.NetworkAttachmentDefinition{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(objects.Get(ctx, client.ObjectKeyFromObject(other), &nadv1.NetworkAttachmentDefinition{})).To(Succeed())
		Expect(objects.Get(ctx, client.ObjectKeyFromObject(previous), &nadv1.NetworkAttachmentDefinition{})).To(Succeed())
	})

	It("reuses only NADs owned by the current Pod when another node uses the same PCI address", func(ctx SpecContext) {
		scheme := runtime.NewScheme()
		Expect(nadv1.AddToScheme(scheme)).To(Succeed())
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "test", UID: "pod-uid"},
			Spec:       corev1.PodSpec{NodeName: "node"},
		}
		template := &nadv1.NetworkAttachmentDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "template", Namespace: pod.Namespace},
			Spec:       nadv1.NetworkAttachmentDefinitionSpec{Config: `{"type":"sriov"}`},
		}
		objects := fake.NewClientBuilder().WithScheme(scheme).WithObjects(template).Build()
		d := &Driver{config: &types.Config{K8sClient: flags.ClientSets{Client: objects}}}
		devices := types.PreparedDevices{{
			Device:     drapbv1.Device{PoolName: "node", DeviceName: "0000-15-10-0"},
			Config:     &configapi.VfConfig{NetAttachDefName: template.Name},
			PciAddress: "0000:15:10.0",
		}}
		previousPod := pod.DeepCopy()
		previousPod.UID = "previous-pod-uid"
		previousPod.Spec.NodeName = "other-node"
		previousNAD, err := d.createMultusAttachment(ctx, previousPod, "claim-uid", client.ObjectKeyFromObject(template), devices[0])
		Expect(err).NotTo(HaveOccurred())

		selections, err := d.multusDeviceSelections(ctx, pod, "claim-uid", devices, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(selections).To(HaveLen(1))
		Expect(selections[0].Name).NotTo(Equal(previousNAD.Name))

		retried, err := d.multusDeviceSelections(ctx, pod, "claim-uid", devices, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(retried).To(HaveLen(1))
		Expect(retried[0].Name).To(Equal(selections[0].Name))
	})
})

type multusAttachmentScenario struct {
	annotation                       string
	manual, matchResource, annotated bool
}

func testMultusAttachments(ctx SpecContext, scenario multusAttachmentScenario) {
	GinkgoHelper()
	annotation := scenario.annotation
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "workload", Namespace: "test", UID: "pod-uid"}, Spec: corev1.PodSpec{NodeName: "node"}}
	pod.Annotations = map[string]string{consts.MultusNetworksAnnotation: annotation}
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "test", UID: "claim-uid"},
		Status:     resourceapi.ResourceClaimStatus{ReservedFor: []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: pod.Name, UID: pod.UID}}},
	}
	source := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "template", Namespace: "test"}, Spec: nadv1.NetworkAttachmentDefinitionSpec{Config: `{"type":"sriov","name":"rail-a","ipam":{"type":"host-local","subnet":"10.20.0.0/24"}}`}}
	scheme := runtime.NewScheme()
	Expect(nadv1.AddToScheme(scheme)).To(Succeed())
	if scenario.annotated {
		source.Annotations = map[string]string{consts.MultusResourceNameAnnotation: "sriov-vf"}
	}
	bond := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "bonded", Namespace: pod.Namespace}}
	objects := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, bond).Build()
	core := k8sfake.NewClientset(pod)
	d := &Driver{client: core, config: &types.Config{Flags: &types.Flags{NodeName: "node"}, K8sClient: flags.ClientSets{Interface: core, Client: objects}}}
	devices := types.PreparedDevices{{Device: drapbv1.Device{PoolName: "node", DeviceName: "0000-15-10-0"}, Config: &configapi.VfConfig{Driver: "vfio-pci", NetAttachDefName: "template"}, PciAddress: "0000:15:10.0"}}
	if scenario.matchResource {
		devices[0].Config.NetAttachDefName = ""
		devices[0].DeviceAttributes = map[string]resourceapi.DeviceAttribute{
			consts.AttributeMultusResourceName: {StringValue: ptr.To("sriov-vf")},
		}
	}
	count := 1
	if annotation != "" && !scenario.manual {
		count = 2
		devices[0].IfName = "net1"
		devices = append(devices, &types.PreparedDevice{
			Device: drapbv1.Device{PoolName: "node", DeviceName: "0000-15-10-1"},
			Config: devices[0].Config, PciAddress: "0000:15:10.1", IfName: "net2",
		})
	}
	if scenario.manual || scenario.annotated {
		count = 0
	}
	for range 2 {
		err := d.ensureMultusAttachments(ctx, claim, claim.Status.ReservedFor[0], devices)
		if scenario.annotated != scenario.manual {
			Expect(err).To(MatchError(ContainSubstring(consts.MultusResourceNameAnnotation)))
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
	}
	shadows := &nadv1.NetworkAttachmentDefinitionList{}
	filter := client.MatchingLabels{consts.MultusAttachmentClaimLabel: string(claim.UID)}
	Expect(objects.List(ctx, shadows, filter)).To(Succeed())
	Expect(shadows.Items).To(HaveLen(count))

	updated, err := core.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	if scenario.manual || scenario.annotated {
		Expect(updated.Annotations[consts.MultusNetworksAnnotation]).To(Equal(annotation))
		return
	}
	if annotation != "" {
		Expect(strings.HasPrefix(updated.Annotations[consts.MultusNetworksAnnotation], "[")).To(Equal(strings.HasPrefix(annotation, "[")))
	}
	selections, err := parseMultusNetworks(updated)
	Expect(err).NotTo(HaveOccurred())
	want := count
	if annotation != "" {
		want++
	}
	Expect(selections).To(HaveLen(want))

	for i, device := range devices {
		selection := selections[i]
		shadow := &nadv1.NetworkAttachmentDefinition{}
		Expect(objects.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: selection.Name}, shadow)).To(Succeed())
		Expect(shadow.Name).To(HavePrefix("dra-sriov-"))
		Expect(shadow.GenerateName).To(Equal("dra-sriov-"))
		Expect(shadow.Labels).To(HaveKeyWithValue(consts.MultusAttachmentClaimLabel, string(claim.UID)))
		Expect(shadow.Labels).To(HaveKeyWithValue(consts.MultusAttachmentPodLabel, string(pod.UID)))
		Expect(shadow.Labels).To(HaveKeyWithValue(consts.MultusAttachmentDeviceLabel, device.Device.DeviceName))
		Expect(selection.InterfaceRequest).To(Equal(device.IfName))
		Expect(shadow.Annotations).To(BeEmpty())
		Expect(shadow.OwnerReferences).To(HaveLen(1))
		Expect(shadow.OwnerReferences[0].UID).To(Equal(pod.UID))
		Expect(shadow.Spec.Config).To(ContainSubstring(`"deviceID":"` + device.PciAddress + `"`))
	}
	if annotation != "" {
		Expect(selections[2].Name).To(Equal("bonded"))
		Expect(selections[2].InterfaceRequest).To(Equal("bond0"))
	}
	Expect(objects.Get(ctx, client.ObjectKeyFromObject(source), source)).To(Succeed())
	Expect(source.Spec.Config).NotTo(ContainSubstring("deviceID"))
	Expect(d.deleteMultusAttachments(ctx, claim.Namespace, claim.UID, &claim.Status.ReservedFor[0])).To(Succeed())
	Expect(d.deleteMultusAttachments(ctx, claim.Namespace, claim.UID, &claim.Status.ReservedFor[0])).To(Succeed())
	Expect(objects.List(ctx, shadows, filter)).To(Succeed())
	Expect(shadows.Items).To(BeEmpty())
	updated, err = core.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	if annotation == "" {
		Expect(updated.Annotations).NotTo(HaveKey(consts.MultusNetworksAnnotation))
	} else {
		raw := updated.Annotations[consts.MultusNetworksAnnotation]
		Expect(strings.HasPrefix(raw, "[")).To(Equal(strings.HasPrefix(annotation, "[")))
		remaining, err := parseMultusNetworks(updated)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(Equal(selections[count:]))
	}
	Expect(d.ensureMultusAttachments(ctx, claim, claim.Status.ReservedFor[0], devices)).To(Succeed())
	Expect(objects.List(ctx, shadows, filter)).To(Succeed())
	Expect(shadows.Items).To(HaveLen(count))
}
