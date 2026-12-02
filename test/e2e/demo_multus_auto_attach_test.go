//go:build e2e

package e2e_test

import (
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/test/e2e/framework"
)

var _ = Describe("Multus automatic attachment", Label(framework.LabelMultus), Serial, Ordered, ContinueOnFailure, func() {
	BeforeAll(func() {
		clients.SkipUnlessMultus(ctx)
		skipUnlessMultusAutoAttach()
	})

	DescribeTable("attaches allocated VFs without a submitted network annotation",
		func(demo, fixture, namespace, deployment string, count int) {
			if count == 2 {
				clients.SkipUnlessAlignment(ctx)
			}

			pod := runMultusDeployment(demo, fixture, namespace, deployment, "")
			podName := pod.Name
			claimName := framework.ResourceClaimNameForPodClaim(pod, "devices")
			Expect(claimName).NotTo(BeEmpty())
			claim := clients.WaitForResourceClaimAllocated(ctx, namespace, claimName)
			slices, err := clients.Clientset.ResourceV1().ResourceSlices().List(ctx, metav1.ListOptions{})
			Expect(err).NotTo(HaveOccurred())

			type allocatedDevice struct {
				driver, pool, name string
			}
			inventory := map[allocatedDevice]resourceapi.Device{}
			for _, slice := range slices.Items {
				for _, device := range slice.Spec.Devices {
					inventory[allocatedDevice{slice.Spec.Driver, slice.Spec.Pool.Name, device.Name}] = device
				}
			}
			expected := map[string]string{}
			roots := map[string]string{}
			for _, result := range claim.Status.Allocation.Devices.Results {
				device, ok := inventory[allocatedDevice{result.Driver, result.Pool, result.Device}]
				Expect(ok).To(BeTrue(), "missing allocated device %s", result.Device)
				if count == 2 {
					root := device.Attributes["resource.kubernetes.io/pcieRoot"].StringValue
					Expect(root).NotTo(BeNil())
					roots[result.Request] = *root
				}
				if result.Driver == consts.DriverName {
					pci := device.Attributes[consts.AttributePciAddress].StringValue
					Expect(pci).NotTo(BeNil())
					source := "single-network"
					if count == 2 {
						mapped := device.Attributes[consts.AttributeNetAttachDefName].StringValue
						Expect(mapped).NotTo(BeNil())
						source = *mapped
					}
					expected[*pci] = source
				}
			}
			Expect(expected).To(HaveLen(count))
			if count == 2 {
				Expect(roots["gpu-0"]).To(Equal(roots["nic-0"]))
				Expect(roots["gpu-1"]).To(Equal(roots["nic-1"]))
				Expect(roots["gpu-0"]).NotTo(Equal(roots["gpu-1"]))
			}

			var selections []nadv1.NetworkSelectionElement
			Expect(json.Unmarshal([]byte(pod.Annotations[consts.MultusNetworksAnnotation]), &selections)).To(Succeed())
			Expect(selections).To(HaveLen(count))
			var status []nadv1.NetworkStatus
			Expect(json.Unmarshal([]byte(pod.Annotations["k8s.v1.cni.cncf.io/network-status"]), &status)).To(Succeed())
			networkNamespace := namespace
			if count == 1 {
				networkNamespace = "dra-multus-fabric"
				local, err := multusNADs(namespace).List(ctx, metav1.ListOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(local.Items).To(BeEmpty())
			}
			nads := multusNADs(networkNamespace)

			rails := []string{}
			for _, selection := range selections {
				Expect(selection.Namespace).To(Equal(networkNamespace))
				nad, err := nads.Get(ctx, selection.Name, metav1.GetOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(nad.GetAnnotations()[consts.MultusResourceNameAnnotation]).NotTo(BeEmpty())
				config := nadConfig(nad)
				rails = append(rails, config["name"].(string))
				var attachment nadv1.NetworkStatus
				for _, entry := range status {
					if entry.Name == networkNamespace+"/"+selection.Name && (selection.InterfaceRequest == "" || entry.Interface == selection.InterfaceRequest) {
						attachment = entry
						break
					}
				}
				Expect(attachment.Interface).NotTo(BeEmpty())
				path, err := clients.ExecInPod(ctx, namespace, podName, "workload", "readlink", "-f", "/sys/class/net/"+attachment.Interface+"/device")
				Expect(err).NotTo(HaveOccurred())
				pci := filepath.Base(strings.TrimSpace(path))
				Expect(expected).To(HaveKeyWithValue(pci, selection.Name))
				Expect(attachment.DeviceInfo).NotTo(BeNil())
				Expect(attachment.DeviceInfo.Pci).NotTo(BeNil())
				Expect(attachment.DeviceInfo.Pci.PciAddress).To(Equal(pci))
				delete(expected, pci)
				var addresses []struct {
					AddrInfo []struct {
						Local string `json:"local"`
					} `json:"addr_info"`
				}
				output, err := clients.ExecInPod(ctx, namespace, podName, "workload", "ip", "-j", "-4", "addr", "show", "dev", attachment.Interface)
				Expect(err).NotTo(HaveOccurred())
				Expect(json.Unmarshal([]byte(output), &addresses)).To(Succeed())
				Expect(addresses).To(HaveLen(1))
				subnet, err := netip.ParsePrefix(config["ipam"].(map[string]any)["subnet"].(string))
				Expect(err).NotTo(HaveOccurred())
				Expect(addresses[0].AddrInfo).To(ContainElement(Satisfy(func(info struct {
					Local string `json:"local"`
				}) bool {
					address, err := netip.ParseAddr(info.Local)
					return err == nil && subnet.Contains(address)
				})))
			}
			Expect(expected).To(BeEmpty())
			if count == 2 {
				Expect(rails).To(ConsistOf("poc-rail-a", "poc-rail-b"))
			}
		},
		Entry("single VF", "multus-auto-attach", "single-vf.yaml", "dra-multus-poc", "workload1", 1),
		Entry("GPU/NIC pairs", Label(framework.LabelAlignment), "multus-auto-attach-gpu-nic-pairs", "gpu-nic-pairs.yaml", "dra-multus-gpu-nic-pairs", "workload2", 2),
	)

	DescribeTable("inserts both VFs before the bond",
		func(jsonAnnotation bool) {
			ds, err := clients.Clientset.AppsV1().DaemonSets("kube-system").Get(ctx, "bond-cni", metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				Skip("Bond CNI DaemonSet is required")
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(ds.Status.NumberReady).To(BeNumerically(">", 0))

			const namespace = "dra-multus-bond"
			var replacement string
			if jsonAnnotation {
				replacement = `'[{"name":"bonded","interface":"bond0"}]'`
			}
			pod := runMultusDeployment("multus-auto-attach-bond", "bond.yaml", namespace, "bond-workload", replacement)
			annotation := pod.Annotations[consts.MultusNetworksAnnotation]
			Expect(strings.HasPrefix(annotation, "[")).To(Equal(jsonAnnotation))
			selections, err := nadutils.ParseNetworkAnnotation(annotation, namespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(selections).To(HaveLen(3))
			Expect([]string{selections[0].InterfaceRequest, selections[1].InterfaceRequest}).To(ConsistOf("net1", "net2"))
			Expect(selections[0].Name).To(Equal("bond-vf"))
			Expect(selections[1].Name).To(Equal("bond-vf"))
			Expect(selections[2].Name).To(Equal("bonded"))
			Expect(selections[2].InterfaceRequest).To(Equal("bond0"))
			members, err := clients.ExecInPod(ctx, namespace, pod.Name, "workload", "cat", "/sys/class/net/bond0/bonding/slaves")
			Expect(err).NotTo(HaveOccurred())
			Expect(strings.Fields(members)).To(ConsistOf("net1", "net2"))
			clients.ExpectInterfaceHasAddress(ctx, namespace, pod.Name, "workload", "bond0")
		},
		Entry("comma-separated annotation", false),
		Entry("JSON annotation", true),
	)

	It("preserves a manually selected NAD with a resourceName annotation", func() {
		const namespace = "vf-test7"
		const demo = "multus-integration-single-vf"
		pod := runMultusDeployment(demo, demo+".yaml", namespace, "pod0", "")
		nad, err := multusNADs(namespace).Get(ctx, "vf-test1", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(nad.GetAnnotations()).To(HaveKeyWithValue(consts.MultusResourceNameAnnotation, "sriov_nic_1"))
		Expect(pod.Annotations[consts.MultusNetworksAnnotation]).To(Equal("vf-test1"))
		clients.ExpectPodLinkInterfacesExact(ctx, namespace, pod.Name, "ctr0", "lo", "eth0", "net1")
	})

	It("allocates and releases a rail address with Whereabouts and source-based routing", func() {
		const namespace, fabric = "dra-multus-poc", "dra-multus-fabric"
		pools := clients.Dynamic.Resource(schema.GroupVersionResource{Group: "whereabouts.cni.cncf.io", Version: "v1alpha1", Resource: "ippools"})
		_, err := pools.List(ctx, metav1.ListOptions{Limit: 1})
		if apierrors.IsNotFound(err) {
			Skip("Whereabouts with Kubernetes IPPool storage is required")
		}
		Expect(err).NotTo(HaveOccurred())
		applyMultusFixture("multus-auto-attach", "single-vf.yaml", namespace, func(data string) string {
			const original = `"type": "sriov",
      "ipam": {"type": "host-local", "subnet": "10.30.0.0/24"}`
			const chain = `"plugins": [
        {"type": "sriov", "ipam": {"type": "whereabouts", "range": "10.30.0.0/24"}},
        {"type": "sbr"}
      ]`
			Expect(data).To(ContainSubstring(original))
			return strings.Replace(data, original, chain, 1)
		})
		clients.WaitForDeploymentReady(ctx, namespace, "workload1")
		names, err := clients.PodNamesForDeployment(ctx, namespace, "workload1")
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(HaveLen(1))
		pod := clients.WaitForPodReady(ctx, namespace, names[0])
		var status []nadv1.NetworkStatus
		Expect(json.Unmarshal([]byte(pod.Annotations[nadv1.NetworkStatusAnnot]), &status)).To(Succeed())
		var ip string
		for _, attachment := range status {
			if attachment.Name == fabric+"/single-network" {
				Expect(attachment.IPs).To(HaveLen(1))
				ip = attachment.IPs[0]
			}
		}
		address, err := netip.ParseAddr(ip)
		Expect(err).NotTo(HaveOccurred())
		Expect(netip.MustParsePrefix("10.30.0.0/24").Contains(address)).To(BeTrue())
		rules, err := clients.ExecInPod(ctx, namespace, pod.Name, "workload", "ip", "-4", "rule", "show", "from", ip+"/32")
		Expect(err).NotTo(HaveOccurred())
		Expect(rules).To(ContainSubstring("from " + ip + " lookup "))
		hasLease := func(g Gomega) bool {
			list, err := pools.List(ctx, metav1.ListOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			for _, pool := range list.Items {
				cidr, _, err := unstructured.NestedString(pool.Object, "spec", "range")
				g.Expect(err).NotTo(HaveOccurred())
				if cidr != "10.30.0.0/24" {
					continue
				}
				leases, _, err := unstructured.NestedMap(pool.Object, "spec", "allocations")
				g.Expect(err).NotTo(HaveOccurred())
				for _, lease := range leases {
					if lease.(map[string]any)["podref"] == namespace+"/"+pod.Name {
						return true
					}
				}
			}
			return false
		}
		Eventually(hasLease, framework.DefaultTimeout, time.Second).Should(BeTrue())
		Expect(clients.Clientset.AppsV1().Deployments(namespace).Delete(ctx, "workload1", metav1.DeleteOptions{})).To(Succeed())
		Eventually(hasLease, framework.DefaultTimeout, time.Second).Should(BeFalse())
		_, err = multusNADs(fabric).Get(ctx, "single-network", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
	})

	It("rejects a NAD that advertises a different resource", func() {
		const namespace = "dra-multus-poc"
		const key = consts.MultusResourceNameAnnotation
		applyMultusFixture("multus-auto-attach", "single-vf.yaml", namespace, func(data string) string {
			return strings.Replace(data, key+": example.com/single", key+": example.com/other", 1)
		})

		Eventually(func(g Gomega) {
			events, err := clients.Clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(events.Items).To(ContainElement(HaveField("Message", ContainSubstring(key+"=example.com/single"))))
		}, framework.DefaultTimeout, time.Second).Should(Succeed())
		nads, err := multusNADs("dra-multus-fabric").List(ctx, metav1.ListOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(nads.Items).To(HaveLen(1))
		Expect(nads.Items[0].GetName()).To(Equal("single-network"))
	})

})

func runMultusDeployment(demo, fixture, namespace, deployment, bondAnnotation string) *corev1.Pod {
	applyMultusFixture(demo, fixture, namespace, func(data string) string {
		if bondAnnotation != "" {
			return strings.Replace(data, "bonded@bond0", bondAnnotation, 1)
		}
		return data
	})
	clients.WaitForDeploymentReady(ctx, namespace, deployment)
	names, err := clients.PodNamesForDeployment(ctx, namespace, deployment)
	Expect(err).NotTo(HaveOccurred())
	Expect(names).To(HaveLen(1))
	return clients.WaitForPodReady(ctx, namespace, names[0])
}

func applyMultusFixture(demo, fixture, namespace string, edit func(string) string) {
	path, err := framework.DemoPath(demo, fixture)
	Expect(err).NotTo(HaveOccurred())
	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())

	applied, err := clients.ApplyYAMLBytes(ctx, []byte(edit(string(data))))
	DeferCleanup(func() {
		for i := len(applied) - 1; i >= 0; i-- {
			Expect(clients.DeleteObject(ctx, applied[i])).To(Succeed())
		}
		if len(applied) > 0 {
			clients.WaitForNamespaceGone(ctx, namespace)
			if demo == "multus-auto-attach" {
				clients.WaitForNamespaceGone(ctx, "dra-multus-fabric")
			}
		}
	})
	Expect(err).NotTo(HaveOccurred())
}

func multusNADs(namespace string) dynamic.ResourceInterface {
	return clients.Dynamic.Resource(schema.GroupVersionResource{
		Group: nadv1.SchemeGroupVersion.Group, Version: nadv1.SchemeGroupVersion.Version,
		Resource: "network-attachment-definitions",
	}).Namespace(namespace)
}

func nadConfig(nad *unstructured.Unstructured) map[string]any {
	raw, found, err := unstructured.NestedString(nad.Object, "spec", "config")
	Expect(err).NotTo(HaveOccurred())
	Expect(found).To(BeTrue())
	var config map[string]any
	Expect(json.Unmarshal([]byte(raw), &config)).To(Succeed())
	return config
}

func skipUnlessMultusAutoAttach() {
	list, err := clients.Clientset.AppsV1().DaemonSets(framework.DriverNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: framework.DriverLabel + ",app.kubernetes.io/component=kubeletplugin",
	})
	Expect(err).NotTo(HaveOccurred())
	Expect(list.Items).To(HaveLen(1))
	for _, container := range list.Items[0].Spec.Template.Spec.Containers {
		if container.Name == "plugin" {
			for _, env := range container.Env {
				if env.Name == "MULTUS_AUTO_ATTACH" && env.Value == "true" {
					return
				}
			}
		}
	}
	Skip("driver automatic Multus attachment is disabled")
}
