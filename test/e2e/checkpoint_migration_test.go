//go:build e2e

package e2e_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/test/e2e/framework"
)

var _ = Describe("checkpoint migration", Label(framework.LabelStandalone, "CheckpointMigration"), Serial, func() {
	It("upgrades a running standalone pod and reuses its VF", func() {
		release := os.Getenv("E2E_MIGRATION_RELEASE")
		if release == "" {
			Skip("requires a disposable cluster running the checkpoint release")
		}
		kubeconfig, repo, tag := os.Getenv("KUBECONFIG"), os.Getenv("E2E_MIGRATION_REPOSITORY"), os.Getenv("E2E_MIGRATION_TAG")
		Expect(kubeconfig).NotTo(BeEmpty())
		Expect(repo).NotTo(BeEmpty())
		Expect(tag).NotTo(BeEmpty())
		clients.SkipUnlessStandalone(ctx)
		const ns = "vf-test1"
		root, err := framework.RepoRoot()
		Expect(err).NotTo(HaveOccurred())
		fixture, err := framework.DemoPath("single-vf-claim", "single-vf.yaml")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			clients.Cleanup(ctx, framework.CleanupSpec{Namespaces: []string{ns}, SriovResourcePolicies: []string{"all-devices"}})
		})
		_, err = clients.ApplyYAML(ctx, fixture)
		Expect(err).NotTo(HaveOccurred())
		pod := clients.WaitForPodReady(ctx, ns, "pod0")
		name := framework.ResourceClaimNameForPodClaim(pod, "vf")
		clients.WaitForResourceClaimDeviceNetworkData(ctx, ns, name, "net1")
		claim := clients.WaitForResourceClaimAllocated(ctx, ns, name)
		pci, err := clients.ExecInPod(ctx, ns, pod.Name, "ctr0", "readlink", "-f", "/sys/class/net/net1/device")
		Expect(err).NotTo(HaveOccurred())
		pci = filepath.Base(pci)
		Expect(pci).To(MatchRegexp("^[[:xdigit:]]{4}:[[:xdigit:]]{2}:[[:xdigit:]]{2}[.][0-7]$"))
		// Observe both files through the host directory, even when the plugin image has no shell.
		pluginDir := os.Getenv("E2E_MIGRATION_PLUGIN_DIR")
		if pluginDir == "" {
			pluginDir = filepath.Join("/var/lib/kubelet/plugins", framework.DriverName)
		}
		observer := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "state-reader", Namespace: ns}, Spec: corev1.PodSpec{
			NodeName: pod.Spec.NodeName, Containers: []corev1.Container{{Name: "reader", Image: pod.Spec.Containers[0].Image, Command: []string{"sleep", "infinity"}, VolumeMounts: []corev1.VolumeMount{{Name: "state", MountPath: "/state", ReadOnly: true}}}},
			Volumes: []corev1.Volume{{Name: "state", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: pluginDir}}}},
		}}
		_, err = clients.Clientset.CoreV1().Pods(ns).Create(ctx, observer, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		clients.WaitForPodReady(ctx, ns, observer.Name)
		source, err := clients.ExecInPod(ctx, ns, observer.Name, "reader", "cat", "/state/checkpoint.json")
		Expect(err).NotTo(HaveOccurred())
		Expect(source).To(ContainSubstring(string(claim.UID)))
		By("upgrading the installed release while its VF is in use")
		upgrade := exec.CommandContext(ctx, "helm", "upgrade", release, filepath.Join(root, "deployments/helm/dra-driver-sriov"), "--kubeconfig", kubeconfig, "-n", framework.DriverNamespace, "--reset-then-reuse-values", "--set-string", "image.repository="+repo, "--set-string", "image.tag="+tag, "--wait", "--timeout", "10m")
		out, err := upgrade.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))
		By("waiting for the prepared-state database to replace the checkpoint")
		Eventually(func() error {
			_, err := clients.ExecInPod(ctx, ns, observer.Name, "reader", "sh", "-c", "test -s /state/prepared-state.db && test ! -e /state/checkpoint.json")
			return err
		}).WithTimeout(framework.DefaultTimeout).WithPolling(framework.DefaultInterval).Should(Succeed())
		after := clients.WaitForPodReady(ctx, ns, pod.Name)
		Expect(after.UID).To(Equal(pod.UID))
		Expect(after.Status.ContainerStatuses[0].ContainerID).To(Equal(pod.Status.ContainerStatuses[0].ContainerID))
		clients.ExpectInterfaceHasAddress(ctx, ns, pod.Name, "ctr0", "net1")
		Expect(clients.Clientset.CoreV1().Pods(ns).Delete(ctx, pod.Name, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func() bool {
			_, err := clients.Clientset.ResourceV1().ResourceClaims(ns).Get(ctx, name, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}).WithTimeout(framework.DefaultTimeout).WithPolling(framework.DefaultInterval).Should(BeTrue())

		By("allocating the same PCI function on the same node")
		templates := clients.Clientset.ResourceV1().ResourceClaimTemplates(ns)
		template, err := templates.Get(ctx, "single-vf", metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		template.ObjectMeta = metav1.ObjectMeta{Name: "same-vf", Namespace: ns}
		request := template.Spec.Spec.Devices.Requests[0].Exactly
		request.Selectors = append(request.Selectors, resourceapi.DeviceSelector{CEL: &resourceapi.CELDeviceSelector{Expression: fmt.Sprintf("device.attributes[%q].pciAddress == %q", framework.DriverName, pci)}})
		_, err = templates.Create(ctx, template, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		next := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "reuse", Namespace: ns}, Spec: *pod.Spec.DeepCopy()}
		next.Spec.NodeName = ""
		// Pin scheduling without bypassing the DRA scheduler.
		node, err := clients.Clientset.CoreV1().Nodes().Get(ctx, pod.Spec.NodeName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		next.Spec.NodeSelector = map[string]string{corev1.LabelHostname: node.Labels[corev1.LabelHostname]}
		next.Spec.ResourceClaims[0].ResourceClaimTemplateName = &template.Name
		_, err = clients.Clientset.CoreV1().Pods(ns).Create(ctx, next, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		clients.WaitForPodReady(ctx, ns, next.Name)
		addr, err := clients.ExecInPod(ctx, ns, next.Name, "ctr0", "readlink", "-f", "/sys/class/net/net1/device")
		Expect(err).NotTo(HaveOccurred())
		Expect(filepath.Base(strings.TrimSpace(addr))).To(Equal(pci))
	})
})
