package nri

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containernetworking/cni/libcni"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	netutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	bolt "go.etcd.io/bbolt"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	"k8s.io/utils/keymutex"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cni"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var testReservationIdentity = preparedstate.ReservationIdentity{NodeName: "node", AttachmentOwner: preparedstate.OwnerNRI, Fingerprint: "test-allocation"}

type beforePodLock struct {
	keymutex.KeyMutex
	before func()
}

func (l beforePodLock) LockKey(key string) {
	l.before()
	l.KeyMutex.LockKey(key)
}

type sandboxCNI struct {
	libcni.CNI
	adds, deletes []string
	addErr        error
}

func (c *sandboxCNI) AddNetwork(_ context.Context, _ *libcni.PluginConfig, rt *libcni.RuntimeConf) (cnitypes.Result, error) {
	c.adds = append(c.adds, rt.IfName)
	if c.addErr != nil {
		return nil, c.addErr
	}
	return &current.Result{CNIVersion: "1.0.0", Interfaces: []*current.Interface{{Name: rt.IfName, Sandbox: rt.NetNS}}}, nil
}

func (c *sandboxCNI) GetCachedAttachments(string) ([]*libcni.NetworkAttachment, error) {
	return nil, nil
}

func (c *sandboxCNI) DelNetwork(_ context.Context, _ *libcni.PluginConfig, rt *libcni.RuntimeConf) error {
	c.deletes = append(c.deletes, rt.IfName)
	return nil
}

func newHookStore() (string, *preparedstate.Store) {
	GinkgoHelper()
	path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
	db, err := bolt.Open(path, 0600, nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(db.Update(func(tx *bolt.Tx) error {
		_, err := tx.CreateBucket([]byte("claims"))
		return err
	})).NotTo(HaveOccurred())
	Expect(db.Close()).To(Succeed())
	store, err := preparedstate.Open(path)
	Expect(err).NotTo(HaveOccurred())
	return path, store
}

func prepareHookClaim(store *preparedstate.Store, uid string, numbers ...int) {
	GinkgoHelper()
	prepareHookClaimWithPlugin(store, uid, "sriov", numbers...)
}

func prepareHookClaimWithPlugin(store *preparedstate.Store, uid, pluginType string, numbers ...int) {
	GinkgoHelper()
	claim := kubeletplugin.NamespacedObject{UID: k8stypes.UID(uid), NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: uid}}
	var devices types.PreparedDevices
	for _, n := range numbers {
		address := fmt.Sprintf("0000:01:00.%d", n)
		device := &types.PreparedDevice{PciAddress: address, IfName: fmt.Sprintf("net%d", n),
			NetAttachDefConfig: fmt.Sprintf(`{"cniVersion":"1.0.0","type":%q,"deviceID":%q}`, pluginType, address)}
		device.Device.RequestNames = []string{"request"}
		device.Device.DeviceName, device.Device.PoolName = device.IfName, "node"
		devices = append(devices, device)
	}
	Expect(store.Reserve(testReservationIdentity, claim, "pod", devices)).To(Succeed())
	record, err := store.Get(claim.UID)
	Expect(err).NotTo(HaveOccurred())
	Expect(store.MarkPrepared(record.Snapshot(), record.Devices)).To(Succeed())
}

// pausedSandboxAdd holds a successful CNI result until the test lets the hook commit it.
type pausedSandboxAdd struct {
	sandboxCNI
	added  chan struct{}
	resume chan struct{}
}

func (c *pausedSandboxAdd) AddNetwork(ctx context.Context, net *libcni.PluginConfig, rt *libcni.RuntimeConf) (cnitypes.Result, error) {
	result, err := c.sandboxCNI.AddNetwork(ctx, net, rt)
	close(c.added)
	<-c.resume
	return result, err
}

// exitAfterCNI ends the child process after libcni updates its on-disk cache,
// before the sandbox hook can record completion or close the database.
type exitAfterCNI struct{ libcni.CNI }

const cniCompletedExitCode = 43

func (c exitAfterCNI) AddNetwork(ctx context.Context, net *libcni.PluginConfig, rt *libcni.RuntimeConf) (cnitypes.Result, error) {
	result, err := c.CNI.AddNetwork(ctx, net, rt)
	if err == nil {
		os.Exit(cniCompletedExitCode)
	}
	return result, err
}

func (c exitAfterCNI) DelNetwork(ctx context.Context, net *libcni.PluginConfig, rt *libcni.RuntimeConf) error {
	err := c.CNI.DelNetwork(ctx, net, rt)
	if err == nil {
		os.Exit(cniCompletedExitCode)
	}
	return err
}

func publicationTarget(name string, devices ...string) *resourceapi.ResourceClaim {
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: k8stypes.UID(name)},
		Status: resourceapi.ResourceClaimStatus{
			ReservedFor: []resourceapi.ResourceClaimConsumerReference{{UID: "pod"}},
			Allocation:  &resourceapi.AllocationResult{},
		},
	}
	for _, device := range devices {
		allocation := &claim.Status.Allocation.Devices
		allocation.Results = append(allocation.Results, resourceapi.DeviceRequestAllocationResult{
			Driver: consts.DriverName, Pool: "node", Device: device,
		})
	}
	return claim
}

// recoveryCNI records the DEL inputs even when the plugin returns an error.
type recoveryCNI struct {
	sandboxCNI
	cache     []*libcni.NetworkAttachment
	inputs    []libcni.RuntimeConf
	configs   []string
	delErr    error
	delErrors map[string]error
}

func (c *recoveryCNI) GetCachedAttachments(string) ([]*libcni.NetworkAttachment, error) {
	return c.cache, nil
}

func (c *recoveryCNI) DelNetwork(_ context.Context, cfg *libcni.PluginConfig, rt *libcni.RuntimeConf) error {
	c.inputs = append(c.inputs, *rt)
	c.configs = append(c.configs, string(cfg.Bytes))
	if c.delErrors != nil {
		return c.delErrors[rt.IfName]
	}
	return c.delErr
}

// syncAndClean drives one worker pass deterministically in tests that
// inspect CNI calls without starting the background workers.
func syncAndClean(ctx context.Context, p *Plugin, pods []*api.PodSandbox) error {
	if _, err := p.Synchronize(ctx, pods, nil); err != nil {
		return err
	}
	GinkgoHelper()
	Expect(p.reserved.orphanWake).To(Receive())
	p.reserved.retryOrphans(ctx)
	return nil
}

type blockingDeleteCNI struct {
	sandboxCNI
	started chan struct{}
	release chan struct{}
}

func (c *blockingDeleteCNI) DelNetwork(ctx context.Context, cfg *libcni.PluginConfig, rt *libcni.RuntimeConf) error {
	select {
	case c.started <- struct{}{}:
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.release:
		return c.sandboxCNI.DelNetwork(ctx, cfg, rt)
	}
}

var _ = Describe("reserved sandbox callbacks", func() {
	BeforeEach(func() {
		GinkgoT().Setenv(api.PluginNameEnvVar, "dra-test")
		GinkgoT().Setenv(api.PluginIdxEnvVar, "10")
	})

	It("blocks ADD for a missing claim even after rollout readiness succeeds", func(ctx SpecContext) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaim(store, "first", 0)
		prepareHookClaim(store, "second", 1)
		claims, err := store.Claims()
		Expect(err).NotTo(HaveOccurred())
		store.StartClaimRecovery(claims)
		store.AwaitUnprepare(claims[1])
		Expect(store.Ready()).To(HaveOccurred())
		store.FinishClaimRecovery(claims[0])
		Expect(store.Ready()).To(Succeed())

		calls := &sandboxCNI{}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/run/netns/pod"}},
		}}
		Expect(p.RunPodSandbox(ctx, pod)).To(MatchError(ContainSubstring("awaiting unprepare")))
		Expect(calls.adds).To(BeEmpty())
	})

	It("resumes sandbox callbacks after restart", func() {
		path, store := newHookStore()
		defer func() { store.Close() }()
		prepareHookClaim(store, "first", 0, 1)
		prepareHookClaim(store, "second", 2)
		cfg := &types.Config{Flags: &types.Flags{EnableDeviceMetadata: true}}
		calls := &sandboxCNI{}
		runtime := &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}
		metadataErr := errors.New("metadata unavailable")
		metadata := &fakeMetadataUpdater{err: metadataErr}
		newPlugin := func() *Plugin {
			GinkgoHelper()
			p, err := NewReservedNRIPlugin(cfg, store, runtime, metadata)
			Expect(err).NotTo(HaveOccurred())
			return p
		}
		p := newPlugin()
		pod := &api.PodSandbox{Id: "sandbox1", Uid: "pod", Namespace: "default", Name: "worker",
			Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/run/netns/pod"}}}}
		ctx := context.Background()
		// Check the entire pod before issuing ADD for even the first claim.
		second, err := store.Get("second")
		Expect(err).NotTo(HaveOccurred())
		store.StartClaimRecovery([]*preparedstate.ClaimRecord{second})
		Expect(p.RunPodSandbox(ctx, pod)).To(MatchError(ContainSubstring("recovery")))
		Expect(calls.adds).To(BeEmpty())
		store.FinishClaimRecovery(second)
		Expect(p.RunPodSandbox(ctx, pod)).To(MatchError(metadataErr))
		want := []string{"net0", "net1", "net2"}
		Expect(calls.adds).To(Equal(want))
		Expect(store.Close()).To(Succeed())
		reopened, err := preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		store = reopened
		p = newPlugin()
		metadata.err = nil
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		Expect(calls.adds).To(Equal(want))
		Expect(metadata.callCount).To(BeNumerically("==", 3))
		Expect(metadata.devices).NotTo(BeEmpty())
		Expect(metadata.devices[0].Metadata.NetworkData.InterfaceName).To(Equal(metadata.devices[0].DeviceName))

		old := &api.PodSandbox{Uid: pod.Uid, Id: "other-sandbox", Linux: pod.Linux}
		Expect(p.RunPodSandbox(ctx, old)).To(HaveOccurred())
		Expect(p.StopPodSandbox(ctx, old)).To(Succeed())
		Expect(calls.deletes).To(BeEmpty())
		pod.Linux = nil
		for range 2 {
			Expect(p.StopPodSandbox(ctx, pod)).To(Succeed())
		}
		Expect(calls.deletes).To(Equal(want))
		claims, err := store.ClaimsForPod("pod")
		Expect(err).NotTo(HaveOccurred())
		for _, claim := range claims {
			Expect(claim.Attachments).To(BeEmpty())
			Expect(claim.PendingPublications).To(HaveLen(1 + len(claim.Devices)))
		}
	})

	It("compensates a failed ADD without waiting for Stop", func() {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaim(store, "first", 0)
		calls := &sandboxCNI{addErr: errors.New("plugin exited before returning a result")}
		runtime := cni.New("sriov", nil)
		runtime.CNIConfig = calls
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, runtime, nil)
		Expect(err).NotTo(HaveOccurred())
		pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/run/netns/pod"}},
		}}
		Expect(p.RunPodSandbox(context.Background(), pod)).To(MatchError(calls.addErr))
		Expect(calls.deletes).To(Equal([]string{"net0"}))
		record, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(BeEmpty())
		Expect(record.PendingPublications).To(HaveLen(1))
		calls.addErr = nil
		pod.Id = "replacement"
		Expect(p.RunPodSandbox(context.Background(), pod)).To(Succeed())
		Expect(calls.adds).To(HaveLen(2))
	})

	It("waits for the in-flight ADD to commit during shutdown", func(ctx SpecContext) {
		path, store := newHookStore()
		DeferCleanup(store.Close)
		prepareHookClaim(store, "first", 0)

		calls := &pausedSandboxAdd{added: make(chan struct{}), resume: make(chan struct{})}
		resume := sync.OnceFunc(func() { close(calls.resume) })
		defer resume()
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store,
			&cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Name: "worker", Namespace: "default",
			Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/run/netns/pod"}}}}
		hookDone := make(chan error, 1)
		go func() { hookDone <- p.RunPodSandbox(ctx, pod) }()
		Eventually(calls.added).Should(BeClosed())
		closeDone := make(chan error, 1)
		go func() { closeDone <- store.Close() }()
		Eventually(func() error {
			finish, err := store.BeginOperation()
			if err == nil {
				finish()
			}
			return err
		}).Should(HaveOccurred())
		Expect(closeDone).NotTo(Receive())
		Expect(p.StopPodSandbox(ctx, &api.PodSandbox{Uid: "other"})).To(HaveOccurred())
		resume()
		Eventually(hookDone).Should(Receive(BeNil()))
		Eventually(closeDone).Should(Receive(BeNil()))
		reopened, err := preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		defer reopened.Close()
		record, err := reopened.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(HaveLen(1))
		Expect(record.Attachments[0].Phase).To(Equal(preparedstate.Attached))
		Expect(record.PendingPublications).To(HaveLen(2))
		Expect(record.PendingPublications[1].Kind).To(Equal(preparedstate.PatchNetworkStatus))
	})

	DescribeTable("adopts a legacy CNI attachment and detaches it once after restart", func(ctx SpecContext, version, calls string) {
		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("TEST_CNI_DIR", dir)
		script := fmt.Sprintf(`#!/bin/sh
echo "$CNI_COMMAND" >> "$TEST_CNI_DIR/calls"
case "$CNI_COMMAND" in
ADD) echo '{"cniVersion":"%s","interfaces":[{"name":"net0","sandbox":"/proc/self/ns/net"}]}' ;;
CHECK|DEL) exit 0 ;;
*) exit 1 ;;
esac
`, version)
		Expect(os.WriteFile(filepath.Join(dir, "sriov"), []byte(script), 0700)).To(Succeed())
		rt := &cni.Runtime{DriverName: consts.DriverName, CNIConfig: libcni.NewCNIConfigWithCacheDir([]string{dir}, dir, nil)}
		owner := kubeletplugin.NamespacedObject{UID: "claim", NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "network"}}
		vf := &types.PreparedDevice{PciAddress: "0000:01:00.1", IfName: "net0", ClaimNamespacedName: owner, PodUID: "pod", NetAttachDefConfig: fmt.Sprintf(`{"cniVersion":"%s","type":"sriov","deviceID":"0000:01:00.1"}`, version)}
		vf.Device.PoolName, vf.Device.DeviceName = "node", "vf"
		pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Name: "worker", Namespace: "default", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/proc/self/ns/net"}}}}
		// Seed libcni's cache as the checkpoint-based driver did before upgrade.
		raw, err := netutils.GetCNIConfigFromSpec(vf.NetAttachDefConfig, rt.DriverName)
		Expect(err).NotTo(HaveOccurred())
		plugin, err := libcni.NetworkPluginConfFromBytes(raw)
		Expect(err).NotTo(HaveOccurred())
		_, err = rt.CNIConfig.AddNetwork(ctx, plugin, &libcni.RuntimeConf{
			ContainerID: pod.Id, NetNS: getNetworkNamespace(pod), IfName: vf.IfName,
			Args: [][2]string{
				{"IgnoreUnknown", "true"},
				{"K8S_POD_NAMESPACE", pod.Namespace},
				{"K8S_POD_NAME", pod.Name},
				{"K8S_POD_INFRA_CONTAINER_ID", pod.Id},
				{"K8S_POD_UID", pod.Uid},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		cp := types.NewCheckpointForTest()
		cp.V1.PreparedClaimsByPodUID["pod"] = types.PreparedDevicesByClaimID{"claim": {vf}}
		data, err := types.MarshalCheckpointForTest(cp)
		Expect(err).NotTo(HaveOccurred())
		path := filepath.Join(dir, consts.DriverPluginCheckpointFile)
		Expect(os.WriteFile(path, data, 0600)).To(Succeed())
		boot, err := preparedstate.ReadBootID()
		Expect(err).NotTo(HaveOccurred())
		inventory := &CheckpointInventory{boot: boot}
		migration := preparedstate.Migration{Adopt: func(store *preparedstate.Store, claim kubeletplugin.NamespacedObject, podUID k8stypes.UID, devices types.PreparedDevices) error {
			if err := store.Reserve(testReservationIdentity, claim, podUID, devices); err != nil {
				return err
			}
			rec, err := store.Get(claim.UID)
			if err != nil {
				return err
			}
			if err := store.MarkPrepared(rec.Snapshot(), devices); err != nil {
				return err
			}
			return inventory.AdoptAttachments(ctx, store, rt, claim.UID, podUID)
		}}
		// Missing and ambiguous runtime evidence must preserve the checkpoint.
		stopped := &api.PodSandbox{Id: "stopped", Uid: pod.Uid, Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: filepath.Join(dir, "removed-netns")}},
		}}
		noNamespace := &api.PodSandbox{Id: "empty", Uid: pod.Uid}
		other := &api.PodSandbox{Id: "other", Uid: pod.Uid, Linux: pod.Linux}
		for _, pods := range [][]*api.PodSandbox{nil, {stopped, noNamespace}, {pod, pod}, {pod, other}} {
			inventory.pods = pods
			Expect(preparedstate.OpenNodeState(dir, migration)).Error().To(HaveOccurred())
			Expect(os.ReadFile(path)).To(Equal(data))
		}
		// A matching cache key alone cannot establish ownership, even without CHECK.
		wrongPod := &api.PodSandbox{Id: pod.Id, Uid: pod.Uid, Namespace: pod.Namespace, Name: "other", Linux: pod.Linux}
		inventory.pods = []*api.PodSandbox{wrongPod}
		Expect(preparedstate.OpenNodeState(dir, migration)).Error().To(MatchError(ContainSubstring("conflicting CNI inputs")))
		Expect(os.ReadFile(path)).To(Equal(data))

		// NRI can retain stopped sandboxes on either side of the current one.
		inventory.pods = []*api.PodSandbox{stopped, pod, noNamespace}
		node, err := preparedstate.OpenNodeState(dir, migration)
		Expect(err).NotTo(HaveOccurred())
		Expect(node.Close()).To(Succeed())
		node, err = preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(node.Close)
		hooks, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, node.Store, rt, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(hooks.StopPodSandbox(ctx, stopped)).To(Succeed())
		Expect(hooks.RunPodSandbox(ctx, pod)).To(Succeed())
		for range 2 {
			Expect(hooks.StopPodSandbox(ctx, pod)).To(Succeed())
		}
		Expect(os.ReadFile(filepath.Join(dir, "calls"))).To(Equal([]byte(calls)))
		record, err := node.Store.Get(owner.UID)
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(BeEmpty())
	},
		Entry("with CHECK", "1.0.0", "ADD\nCHECK\nDEL\n"),
		Entry("before CHECK was introduced", "0.3.1", "ADD\nDEL\n"),
	)
	It("recovers sandbox state after CNI process exit", func(ctx SpecContext) {
		pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/run/netns/pod"}},
		}}
		newPlugin := func(store *preparedstate.Store, client libcni.CNI) *Plugin {
			GinkgoHelper()
			p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{DriverName: "sriov", CNIConfig: client}, nil)
			Expect(err).NotTo(HaveOccurred())
			return p
		}
		const childOp = "DRA_TEST_EXIT_AFTER_CNI"
		if op := os.Getenv(childOp); op != "" {
			dir := os.Getenv("TEST_CNI_DIR")
			node, err := preparedstate.OpenNodeState(dir, preparedstate.Migration{})
			Expect(err).NotTo(HaveOccurred())
			p := newPlugin(node.Store, exitAfterCNI{libcni.NewCNIConfigWithCacheDir([]string{dir}, dir, nil)})
			switch op {
			case "ADD":
				err = p.RunPodSandbox(ctx, pod)
			case "DEL":
				err = p.StopPodSandbox(ctx, pod)
			default:
				Fail(fmt.Sprintf("unknown child operation %q", op))
			}
			Fail(fmt.Sprintf("expected process exit after %s, hook returned %v", op, err))
		}

		dir := GinkgoT().TempDir()
		GinkgoT().Setenv("TEST_CNI_DIR", dir)
		script := `#!/bin/sh
echo "$CNI_COMMAND" >> "$TEST_CNI_DIR/calls"
case "$CNI_COMMAND" in
ADD) echo '{"cniVersion":"1.0.0","interfaces":[{"name":"net0","sandbox":"/run/netns/pod"}]}' ;;
CHECK) test -f "$TEST_CNI_DIR/allow-check" ;;
DEL) exit 0 ;;
*) exit 1 ;;
esac
`
		Expect(os.WriteFile(filepath.Join(dir, "sriov"), []byte(script), 0700)).To(Succeed())
		node, err := preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() {
			if node != nil {
				node.Close()
			}
		})
		prepareHookClaim(node.Store, "first", 0)

		crashAndReopen := func(op string) (*preparedstate.Store, *Plugin) {
			GinkgoHelper()
			Expect(node.Close()).To(Succeed())
			node = nil
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNRI$", "-ginkgo.focus=recovers sandbox state after CNI process exit")
			cmd.Env = append(os.Environ(), childOp+"="+op)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			Expect(errors.As(err, &exit)).To(BeTrue(), string(out))
			Expect(exit.ExitCode()).To(Equal(cniCompletedExitCode))
			node, err = preparedstate.OpenNodeState(dir, preparedstate.Migration{})
			Expect(err).NotTo(HaveOccurred())
			// The original claim must still own the VF before the sandbox retries.
			other := kubeletplugin.NamespacedObject{UID: "other", NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "other"}}
			err = node.Store.Reserve(testReservationIdentity, other, "other-pod", types.PreparedDevices{{PciAddress: "0000:01:00.0"}})
			Expect(err).To(MatchError(preparedstate.ErrDeviceInUse))
			return node.Store, newPlugin(node.Store, libcni.NewCNIConfigWithCacheDir([]string{dir}, dir, nil))
		}
		store, p := crashAndReopen("ADD")
		Expect(p.RunPodSandbox(ctx, pod)).To(HaveOccurred())
		record, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(HaveLen(1))
		Expect(record.Attachments[0].Phase).To(Equal(preparedstate.AddPending))
		Expect(record.PendingPublications).To(HaveLen(1))
		Expect(record.PendingPublications[0].Kind).To(Equal(preparedstate.UpsertDeviceStatus))
		Expect(os.WriteFile(filepath.Join(dir, "allow-check"), nil, 0600)).To(Succeed())
		for range 2 {
			Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		}
		record, err = store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(HaveLen(1))
		Expect(record.Attachments[0].Phase).To(Equal(preparedstate.Attached))
		Expect(record.PendingPublications).To(HaveLen(2))
		Expect(record.Devices[0].NetworkDeviceData).NotTo(BeNil())
		Expect(record.Devices[0].NetworkDeviceData.InterfaceName).To(Equal("net0"))
		attached := record
		store, p = crashAndReopen("DEL")
		record, err = store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(HaveLen(1))
		Expect(record.Attachments[0].Phase).To(Equal(preparedstate.DeletePending))
		for range 2 {
			Expect(p.StopPodSandbox(ctx, pod)).To(Succeed())
		}
		record, err = store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(BeEmpty())
		Expect(record.Devices).To(Equal(attached.Devices))
		Expect(record.PendingPublications).To(Equal(attached.PendingPublications))
		calls, err := os.ReadFile(filepath.Join(dir, "calls"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(calls)).To(Equal("ADD\nCHECK\nCHECK\nDEL\nDEL\n"))
	})

	It("publishes prepare before network status after an outage", func() {
		path, store := newHookStore()
		defer func() { store.Close() }()
		prepareHookClaim(store, "claim", 0, 1)
		prepareHookClaim(store, "replaced", 2)
		target := publicationTarget("claim", "net0", "net1")
		replacement := target.DeepCopy()
		replacement.Name, replacement.UID = "replaced", "new-uid"
		client := k8sfake.NewSimpleClientset(target, replacement)
		newPlugin := func(client *k8sfake.Clientset) *Plugin {
			GinkgoHelper()
			cfg := &types.Config{Flags: &types.Flags{}, K8sClient: flags.ClientSets{Interface: client}}
			p, err := NewReservedNRIPlugin(cfg, store, &cni.Runtime{CNIConfig: &sandboxCNI{}, DriverName: "sriov"}, nil)
			Expect(err).NotTo(HaveOccurred())
			return p
		}
		offline := k8sfake.NewSimpleClientset()
		apiAttempt := make(chan struct{}, 1)
		offline.PrependReactor("get", "resourceclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
			select {
			case apiAttempt <- struct{}{}:
			default:
			}
			return true, nil, errors.New("API unavailable")
		})
		ctx := context.Background()
		p := newPlugin(offline)
		pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/run/netns/pod"}}}}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		p.startWorkers(ctx)
		select {
		case <-apiAttempt:
		case <-time.After(5 * time.Second):
			p.stopWorkers()
			Fail("publisher never attempted to contact Kubernetes")
		}
		p.stopWorkers()
		pending, err := store.ClaimsWithPendingPublications()
		Expect(err).NotTo(HaveOccurred())
		Expect(pending).To(HaveLen(2))
		Expect(pending[0].PendingPublications).To(HaveLen(3))
		Expect(pending[0].PendingPublications[0].Kind).To(Equal(preparedstate.UpsertDeviceStatus))
		Expect(store.Close()).To(Succeed())
		reopened, err := preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		store = reopened
		p = newPlugin(client)
		// Starting the worker must recover the backlog without a new sandbox event.
		p.startWorkers(ctx)
		defer p.stopWorkers()
		Expect(wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) {
			pending, err := store.ClaimsWithPendingPublications()
			return len(pending) == 0, err
		})).NotTo(HaveOccurred())
		// The first API write after restart must publish both prepared VFs before
		// either network patch. A patch alone can also create a device status.
		var writes []*resourceapi.ResourceClaim
		for _, action := range client.Actions() {
			if action.Matches("update", "resourceclaims") && action.GetSubresource() == "status" {
				update := action.(k8stesting.UpdateAction)
				writes = append(writes, update.GetObject().(*resourceapi.ResourceClaim))
			}
		}
		Expect(writes).To(HaveLen(3))
		Expect(writes[0].Status.Devices).To(HaveLen(2))
		for _, device := range writes[0].Status.Devices {
			Expect(device.NetworkData).To(BeNil())
		}
		claims := client.ResourceV1().ResourceClaims("default")
		got, err := claims.Get(ctx, target.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Status.Devices).To(HaveLen(2))
		for _, d := range got.Status.Devices {
			Expect(d.NetworkData).NotTo(BeNil())
			Expect(d.NetworkData.InterfaceName).To(Equal(d.Device))
			Expect(d.Data).NotTo(BeNil())
		}
		got, err = claims.Get(ctx, replacement.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Status.Devices).To(BeEmpty())
	})

	DescribeTable("when status is acknowledged after the inventory scan", func(ctx SpecContext, count int, beginDelete bool) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0)
		calls := &recoveryCNI{}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = GinkgoT().TempDir()
		vf := filepath.Join(p.reserved.hostPCIDir, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(vf, "physfn"))).To(Succeed())
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: filepath.Join(GinkgoT().TempDir(), "removed")}},
		}}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		rec, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.PendingPublications).To(HaveLen(2))
		p.reserved.podOperationLocks = beforePodLock{store.PodOperationLocks(), func() {
			for _, update := range rec.PendingPublications[:count] {
				Expect(store.CompletePublication(rec.ClaimUID, rec.Incarnation, update.Generation)).To(Succeed())
			}
			if beginDelete {
				latest, err := store.Get(rec.ClaimUID)
				Expect(err).NotTo(HaveOccurred())
				_, _, err = store.BeginDelete(latest.Snapshot(), latest.Attachments[0])
				Expect(err).NotTo(HaveOccurred())
			}
		}}
		err = syncAndClean(ctx, p, nil)
		if beginDelete {
			Expect(err).NotTo(HaveOccurred())
			Expect(calls.inputs).To(BeEmpty())
			current, err := store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			Expect(current.Attachments[0].Phase).To(Equal(preparedstate.DeletePending))
			return
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(calls.inputs).To(HaveLen(1))
		current, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Attachments).To(BeEmpty())
		Expect(current.PendingPublications).To(ConsistOf(rec.PendingPublications[count:]))
	}, Entry("reconciles the orphan after one acknowledgement", 1, false),
		Entry("reconciles the orphan after both acknowledgements", 2, false),
		Entry("leaves a concurrent delete untouched", 1, true))

	DescribeTable("reclaims a listed sandbox and allows a replacement", func(ctx SpecContext, reboot bool) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0)
		calls := &recoveryCNI{}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = GinkgoT().TempDir()
		vf := filepath.Join(p.reserved.hostPCIDir, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(vf, "physfn"))).To(Succeed())
		dir := GinkgoT().TempDir()
		sandbox := func(id string) *api.PodSandbox {
			return &api.PodSandbox{Id: id, Uid: "pod", Linux: &api.LinuxPodSandbox{
				Namespaces: []*api.LinuxNamespace{{Type: "network", Path: filepath.Join(dir, id)}},
			}}
		}
		old, replacement := sandbox("old"), sandbox("new")
		Expect(p.RunPodSandbox(ctx, old)).To(Succeed())

		listed := []*api.PodSandbox{old}
		Expect(os.WriteFile(filepath.Join(dir, old.Id), nil, 0600)).To(Succeed())
		Expect(syncAndClean(ctx, p, listed)).To(Succeed())
		Expect(calls.inputs).To(BeEmpty())

		if reboot {
			p.reserved.bootID = "next-boot"
		} else {
			Expect(os.Remove(filepath.Join(dir, old.Id))).To(Succeed())
		}
		Expect(syncAndClean(ctx, p, listed)).To(Succeed())
		Expect(calls.inputs).To(HaveLen(1))
		Expect(calls.inputs[0].ContainerID).To(Equal(old.Id))
		Expect(calls.inputs[0].NetNS).To(BeEmpty())
		Expect(os.WriteFile(filepath.Join(dir, replacement.Id), nil, 0600)).To(Succeed())
		Expect(p.RunPodSandbox(ctx, replacement)).To(Succeed())
		Expect(syncAndClean(ctx, p, []*api.PodSandbox{old, replacement})).To(Succeed())
		Expect(calls.inputs).To(HaveLen(1))
		record, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(HaveLen(1))
		Expect(record.Attachments[0].SandboxID).To(Equal(replacement.Id))
	}, Entry("after a missed Stop on the same boot", false),
		Entry("after reboot with a reused namespace path", true))

	DescribeTable("retries orphan cleanup during unprepare with a listed sandbox", func(ctx SpecContext, reboot bool) {
		path, store := newHookStore()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0, 1)
		namespace := filepath.Join(GinkgoT().TempDir(), "sandbox-netns")
		pod := &api.PodSandbox{Id: "old-sandbox", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: namespace}},
		}}
		calls := &recoveryCNI{}
		pciDir := GinkgoT().TempDir()
		newPlugin := func() *Plugin {
			GinkgoHelper()
			p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
			Expect(err).NotTo(HaveOccurred())
			p.reserved.hostPCIDir = pciDir
			return p
		}
		p := newPlugin()
		if reboot {
			p.reserved.bootID = "old-boot"
		}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		read := func() *preparedstate.ClaimRecord {
			GinkgoHelper()
			record, err := store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			return record
		}
		before := read()
		Expect(store.BeginUnprepare(before.Snapshot())).To(Succeed())
		Expect(store.Close()).To(Succeed())
		var err error
		store, err = preparedstate.Open(path)
		Expect(err).NotTo(HaveOccurred())
		defer store.Close()
		p = newPlugin()
		listed := []*api.PodSandbox{pod}
		Expect(syncAndClean(ctx, p, listed)).To(Succeed())
		Expect(calls.inputs).To(BeEmpty())

		Expect(p.Synchronize(ctx, []*api.PodSandbox{nil}, nil)).Error().To(HaveOccurred())

		orphan := []*api.PodSandbox{{Id: "replacement", Uid: pod.Uid}}
		Expect(store.BeginRecovery("node", preparedstate.OwnerNRI)).To(Succeed())
		store.StartClaimRecovery(nil)
		Expect(syncAndClean(ctx, p, listed)).To(Succeed())
		Expect(store.ReadyForWrite()).To(Succeed())
		Expect(read().Attachments).To(HaveLen(2))
		Expect(calls.inputs).To(BeEmpty())

		for i, vf := range before.Devices {
			root := filepath.Join(pciDir, vf.PciAddress)
			Expect(os.MkdirAll(filepath.Join(root, "net", fmt.Sprintf("vf%d", i)), 0700)).To(Succeed())
			Expect(os.Symlink(pciDir, filepath.Join(root, "physfn"))).To(Succeed())
		}
		if !reboot {
			// The VF returned after synchronization. No further Stop or
			// inventory is needed to finish the interrupted unprepare.
			p.reserved.retryOrphans(ctx)
			Expect(calls.inputs).To(HaveLen(2))
			Expect(read().Attachments).To(BeEmpty())
			Expect(store.FinishUnprepare(read().Snapshot())).To(Succeed())
			return
		}
		Expect(os.WriteFile(namespace, nil, 0600)).To(Succeed())
		p.reserved.bootID = "old-boot"
		Expect(syncAndClean(ctx, p, orphan)).To(Succeed())
		Expect(calls.inputs).To(BeEmpty())

		p.reserved.bootID = "new-boot"
		calls.cache = []*libcni.NetworkAttachment{{ContainerID: pod.Id, Network: "sriov", IfName: "net0", NetNS: "unexpected"}}
		Expect(syncAndClean(ctx, p, listed)).To(Succeed())
		Expect(calls.inputs).To(HaveLen(1))
		Expect(calls.inputs[0].IfName).To(Equal("net1"))
		Expect(read().Attachments).To(HaveLen(1))

		calls.cache = nil
		calls.delErr = errors.New("IPAM unavailable")
		Expect(syncAndClean(ctx, p, listed)).To(Succeed())

		record := read()
		Expect(record.Attachments).To(HaveLen(1))
		Expect(record.Attachments[0].Phase).To(Equal(preparedstate.DeleteFailed))
		calls.delErr = nil
		for range 2 {
			Expect(syncAndClean(ctx, p, listed)).To(Succeed())
		}
		Expect(calls.inputs).To(HaveLen(3))
		for i, index := range []int{1, 0, 0} {
			a, rt := before.Attachments[index], calls.inputs[i]
			Expect(rt.NetNS).To(BeEmpty())
			Expect(rt.IfName).To(Equal(a.IfName))
			Expect(rt.ContainerID).To(Equal(a.SandboxID))
			Expect(rt.Args).To(Equal(a.Args))
			Expect(calls.configs[i]).To(Equal(a.Config))
		}
		record = read()
		Expect(record.Phase).To(Equal(preparedstate.Unpreparing))
		Expect(record.Attachments).To(BeEmpty())
		Expect(record.Devices).To(Equal(before.Devices))
		Expect(record.PendingPublications).To(BeEmpty())
		Expect(store.FinishUnprepare(record.Snapshot())).To(Succeed())
	}, Entry("after a missed Stop on the same boot", false),
		Entry("after reboot", true))

	It("requires a reboot and expected driver to recover a userspace VF", func() {
		r := &reservedHooks{hostPCIDir: GinkgoT().TempDir()}
		vf := &types.PreparedDevice{PciAddress: "0000:01:00.2", OriginalDriver: "vfio-pci"}
		root := filepath.Join(r.hostPCIDir, vf.PciAddress)
		Expect(os.Mkdir(root, 0700)).To(Succeed())
		Expect(os.Symlink(r.hostPCIDir, filepath.Join(root, "physfn"))).To(Succeed())
		Expect(os.Symlink("../../drivers/vfio-pci", filepath.Join(root, "driver"))).To(Succeed())
		Expect(r.verifyHostVF(vf, false)).To(HaveOccurred())
		Expect(r.verifyHostVF(vf, true)).To(Succeed())
		vf.OriginalDriver = "iavf"
		Expect(r.verifyHostVF(vf, true)).To(HaveOccurred())
	})

	DescribeTable("retries a failed Stop after namespace removal", func(ctx SpecContext, restart bool, interrupted bool) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0)
		calls := &recoveryCNI{delErr: errors.New("temporary DEL failure")}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(syncAndClean(ctx, p, nil)).To(Succeed())
		root := GinkgoT().TempDir()
		p.reserved.hostPCIDir = root
		vf := filepath.Join(root, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(root, filepath.Join(vf, "physfn"))).To(Succeed())
		ns := filepath.Join(root, "netns")
		Expect(os.WriteFile(ns, nil, 0600)).To(Succeed())
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: ns}},
		}}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		Expect(p.StopPodSandbox(ctx, pod)).To(MatchError(ContainSubstring("temporary DEL failure")))
		rec, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.Attachments[0].Phase).To(Equal(preparedstate.DeleteFailed))
		if interrupted {
			// A retry committed DEL intent but exited before recording the result.
			_, _, err = store.BeginDelete(rec.Snapshot(), rec.Attachments[0])
			Expect(err).NotTo(HaveOccurred())
			rec, err = store.Get("first")
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(store.BeginUnprepare(rec.Snapshot())).To(Succeed())
		calls.delErr = nil
		if restart {
			// A new plugin has only the stored intent. NRI still lists the stopped sandbox.
			p, err = NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
			Expect(err).NotTo(HaveOccurred())
			p.reserved.hostPCIDir = root
			Expect(syncAndClean(ctx, p, []*api.PodSandbox{pod})).To(Succeed())
		}
		p.reserved.retryOrphans(ctx)
		Expect(calls.inputs).To(HaveLen(1))
		Expect(os.Remove(ns)).To(Succeed())
		p.reserved.retryOrphans(ctx)
		p.reserved.retryOrphans(ctx)
		Expect(calls.inputs).To(HaveLen(2))
		Expect(calls.inputs[1].NetNS).To(BeEmpty())
		rec, err = store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.Attachments).To(BeEmpty())
		Expect(store.FinishUnprepare(rec.Snapshot())).To(Succeed())
	}, Entry("without another NRI callback", false, false),
		Entry("after restart with a listed sandbox", true, false),
		Entry("after an interrupted retry with a listed sandbox", true, true))

	It("attempts every VF and claim after a failed DEL and returns all failures", func(ctx SpecContext) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaim(store, "first", 0, 1)
		prepareHookClaim(store, "second", 2)
		calls := &recoveryCNI{delErrors: map[string]error{"net0": errors.New("first failure"), "net2": errors.New("second failure")}}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: "/run/netns/old"}}}}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		err = p.StopPodSandbox(ctx, pod)
		Expect(errors.Is(err, calls.delErrors["net0"])).To(BeTrue())
		Expect(errors.Is(err, calls.delErrors["net2"])).To(BeTrue())
		Expect(calls.inputs).To(HaveLen(3))
		for _, uid := range []k8stypes.UID{"first", "second"} {
			record, err := store.Get(uid)
			Expect(err).NotTo(HaveOccurred())
			Expect(record.Attachments).To(HaveLen(1))
			Expect(record.Attachments[0].Phase).To(Equal(preparedstate.DeleteFailed))
		}
		calls.delErrors = nil
		Expect(p.StopPodSandbox(ctx, pod)).To(Succeed())
		Expect(calls.inputs).To(HaveLen(5))
		Expect(calls.inputs[3].IfName).To(Equal("net0"))
		Expect(calls.inputs[4].IfName).To(Equal("net2"))
	})

	It("completes synchronization independently of a blocked orphan DEL", func(ctx SpecContext) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0, 1)
		calls := &blockingDeleteCNI{started: make(chan struct{}, 1), release: make(chan struct{})}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = GinkgoT().TempDir()
		for _, addr := range []string{"0000:01:00.0", "0000:01:00.1"} {
			vf := filepath.Join(p.reserved.hostPCIDir, addr)
			Expect(os.MkdirAll(filepath.Join(vf, "net", "vf"), 0700)).To(Succeed())
			Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(vf, "physfn"))).To(Succeed())
		}
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: filepath.Join(GinkgoT().TempDir(), "gone")}},
		}}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		Expect(store.BeginRecovery("node", preparedstate.OwnerNRI)).To(Succeed())
		store.StartClaimRecovery(nil)
		syncCtx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		Expect(p.Synchronize(syncCtx, nil, nil)).Error().NotTo(HaveOccurred())
		Expect(store.ReadyForWrite()).To(Succeed())
		Expect(calls.started).NotTo(Receive())

		p.k8sClient.Interface = k8sfake.NewSimpleClientset()
		p.startWorkers(ctx)
		defer p.stopWorkers()
		Eventually(calls.started, time.Second).Should(Receive())
		// A newer inventory must be accepted while the first VF is still
		// detaching, and must supersede the queued DEL for the second VF.
		Expect(os.WriteFile(pod.Linux.Namespaces[0].Path, nil, 0600)).To(Succeed())
		done := make(chan error, 1)
		go func() {
			_, err := p.Synchronize(ctx, []*api.PodSandbox{pod}, nil)
			done <- err
		}()
		Eventually(done, time.Second).Should(Receive(BeNil()))
		close(calls.release)
		Eventually(func() int {
			record, err := store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			return len(record.Attachments)
		}, time.Second).Should(Equal(1))
		p.stopWorkers()
		Expect(calls.deletes).To(Equal([]string{"net0"}))
	})

	It("retries an orphan after the namespace disappears without a replacement sandbox", func(ctx SpecContext) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0)
		calls := &recoveryCNI{}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = GinkgoT().TempDir()
		ns := filepath.Join(GinkgoT().TempDir(), "old")
		Expect(os.WriteFile(ns, nil, 0600)).To(Succeed())
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: ns}}}}
		vf := filepath.Join(p.reserved.hostPCIDir, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(vf, "physfn"))).To(Succeed())
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		Expect(syncAndClean(ctx, p, nil)).To(Succeed())
		Expect(calls.inputs).To(BeEmpty())
		record, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
		Expect(os.Remove(ns)).To(Succeed())
		p.k8sClient.Interface = k8sfake.NewSimpleClientset()
		p.startWorkers(ctx)
		defer p.stopWorkers()
		Eventually(func() int {
			current, err := store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			return len(current.Attachments)
		}, 5*time.Second).Should(BeZero())
	})

	It("recovers a missed Stop on replacement only after the namespace is gone and the VF returns", func(ctx SpecContext) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0)
		calls := &recoveryCNI{}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = GinkgoT().TempDir()
		ns := filepath.Join(GinkgoT().TempDir(), "old")
		Expect(os.WriteFile(ns, nil, 0600)).To(Succeed())
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: ns}}}}
		replacement := &api.PodSandbox{Id: "new", Uid: "pod", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: ns + "-new"}}}}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		Expect(p.RunPodSandbox(ctx, replacement)).To(MatchError(ContainSubstring("requires reconciliation")))
		Expect(os.Remove(ns)).To(Succeed())
		Expect(p.RunPodSandbox(ctx, replacement)).To(HaveOccurred())
		Expect(calls.inputs).To(BeEmpty())
		Expect(calls.adds).To(HaveLen(1))
		vf := filepath.Join(p.reserved.hostPCIDir, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(vf, "physfn"))).To(Succeed())
		Expect(p.RunPodSandbox(ctx, replacement)).To(Succeed())
		Expect(calls.inputs).To(HaveLen(1))
		Expect(calls.inputs[0].ContainerID).To(Equal("old"))
		Expect(calls.inputs[0].NetNS).To(BeEmpty())
		Expect(calls.adds).To(HaveLen(2))
	})

	DescribeTable("retries failed DEL after Run without another callback", func(ctx SpecContext, replace bool) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0)
		calls := &recoveryCNI{delErr: errors.New("temporary DEL failure")}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		root := GinkgoT().TempDir()
		p.reserved.hostPCIDir = root
		vf := filepath.Join(root, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(root, filepath.Join(vf, "physfn"))).To(Succeed())
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: filepath.Join(root, "gone")}},
		}}
		if replace {
			Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
			pod.Id = "new"
		} else {
			calls.addErr = errors.New("ADD failed")
		}
		runErr := p.RunPodSandbox(ctx, pod)
		Expect(runErr).To(MatchError(calls.delErr))
		if !replace {
			Expect(runErr).To(MatchError(calls.addErr))
		}
		Expect(calls.inputs).To(HaveLen(1))
		calls.delErr = nil
		p.reserved.retryOrphans(ctx)
		Expect(calls.inputs).To(HaveLen(2))
		Expect(calls.inputs[1].ContainerID).To(Equal("old"))
		record, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(BeEmpty())
	}, Entry("during old sandbox reconciliation", true),
		Entry("during failed ADD compensation", false))

	DescribeTable("retries failed cleanup after ADD and DEL both fail on the same boot", func(ctx SpecContext, synchronize bool) {
		_, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0)
		missing := errors.New("plugin not found")
		calls := &recoveryCNI{sandboxCNI: sandboxCNI{addErr: missing}, delErr: missing}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = GinkgoT().TempDir()
		vf := filepath.Join(p.reserved.hostPCIDir, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(vf, "physfn"))).To(Succeed())
		ns := filepath.Join(GinkgoT().TempDir(), "removed")
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: ns}}}}
		Expect(p.RunPodSandbox(ctx, pod)).To(MatchError(missing))
		Expect(calls.inputs).To(HaveLen(1))
		record, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments).To(HaveLen(1))
		Expect(record.Attachments[0].Phase).To(Equal(preparedstate.DeleteFailed))

		replacement := &api.PodSandbox{Id: "new", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: ns + "-new"}},
		}}
		// The failed ADD's rollback is also a pending DEL. Keep the namespace
		// present through synchronization so cleanup must wait for its removal.
		Expect(os.WriteFile(ns, nil, 0600)).To(Succeed())
		Expect(syncAndClean(ctx, p, []*api.PodSandbox{pod})).To(Succeed())
		Expect(p.RunPodSandbox(ctx, replacement)).To(MatchError(ContainSubstring("requires reconciliation")))
		Expect(calls.inputs).To(HaveLen(1))
		Expect(os.Remove(ns)).To(Succeed())

		calls.addErr, calls.delErr = nil, nil
		if synchronize {
			Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
			Expect(syncAndClean(ctx, p, nil)).To(Succeed())
			record, err = store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			Expect(record.Attachments).To(BeEmpty())
		} else {
			Expect(p.RunPodSandbox(ctx, replacement)).To(Succeed())
			Expect(calls.adds).To(HaveLen(2))
		}
		Expect(calls.inputs).To(HaveLen(2))
		Expect(calls.inputs[1].ContainerID).To(Equal("old"))
		Expect(calls.inputs[1].NetNS).To(BeEmpty())
	}, Entry("after synchronization while unpreparing", true),
		Entry("on the next sandbox without synchronization", false))

	DescribeTable("waits for a surviving CNI child", func(ctx SpecContext, operation string, unprepare bool) {
		const childDir = "DRA_TEST_PENDING_CNI_DIR"
		dir := os.Getenv(childDir)
		if dir == "" {
			dir = GinkgoT().TempDir()
		}
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: filepath.Join(dir, "gone")}},
		}}
		config := &types.Config{Flags: &types.Flags{}}
		if os.Getenv(childDir) != "" {
			node, err := preparedstate.OpenNodeState(dir, preparedstate.Migration{})
			Expect(err).NotTo(HaveOccurred())
			defer node.Close()
			prepareHookClaimWithPlugin(node.Store, "first", "test-plugin", 0)
			runtime := cni.New("sriov", []string{dir})
			runtime.CNIConfig = libcni.NewCNIConfigWithCacheDir([]string{dir}, dir, &cni.RawExec{})
			p, err := NewReservedNRIPlugin(config, node.Store, runtime, nil)
			Expect(err).NotTo(HaveOccurred())
			switch operation {
			case "ADD":
				err = p.RunPodSandbox(ctx, pod)
			case "Stop", "orphan":
				seed, e := NewReservedNRIPlugin(config, node.Store, &cni.Runtime{CNIConfig: &sandboxCNI{}, DriverName: "sriov"}, nil)
				Expect(e).NotTo(HaveOccurred())
				if operation == "orphan" {
					seed.reserved.bootID = "previous-boot"
				}
				Expect(seed.RunPodSandbox(ctx, pod)).To(Succeed())
				if operation == "Stop" {
					err = p.StopPodSandbox(ctx, pod)
				} else {
					p.reserved.hostPCIDir = dir
					err = syncAndClean(ctx, p, nil)
				}
			}
			Fail(fmt.Sprintf("expected driver termination during CNI, got %v", err))
		}

		vf := filepath.Join(dir, "0000:01:00.0")
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(dir, filepath.Join(vf, "physfn"))).To(Succeed())
		// Kill only the driver. The plugin holds its inherited descriptor
		// until released, even though the old netns is gone and VF visible.
		script := `#!/bin/sh
set -eu
cd "$DRA_TEST_PENDING_CNI_DIR"
touch started
for i in $(seq 1 400); do
    [ ! -f release ] || exit 0
    sleep 0.05
done
exit 1
`
		Expect(os.WriteFile(filepath.Join(dir, "test-plugin"), []byte(script), 0700)).To(Succeed())
		release := func() error { return os.WriteFile(filepath.Join(dir, "release"), nil, 0600) }
		defer release()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNRI$", "-ginkgo.focus=waits for a surviving CNI child "+CurrentSpecReport().LeafNodeText+"$")
		cmd.Env = append(os.Environ(), childDir+"="+dir)
		cmd.Stdout, cmd.Stderr = GinkgoWriter, GinkgoWriter
		Expect(cmd.Start()).To(Succeed())
		defer func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		}()
		Eventually(filepath.Join(dir, "started"), 10*time.Second).Should(BeAnExistingFile())
		Expect(cmd.Process.Kill()).To(Succeed())
		Expect(cmd.Wait()).To(HaveOccurred())

		node, err := preparedstate.OpenNodeState(dir, preparedstate.Migration{})
		Expect(err).NotTo(HaveOccurred())
		defer node.Close()
		store := node.Store
		calls := &recoveryCNI{}
		p, err := NewReservedNRIPlugin(config, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = dir
		if operation != "ADD" {
			retry := func() error {
				if operation == "Stop" {
					return p.StopPodSandbox(ctx, pod)
				}
				return syncAndClean(ctx, p, nil)
			}
			if operation == "Stop" {
				Expect(retry()).To(HaveOccurred())
			} else {
				Expect(retry()).To(Succeed())
			}
			Expect(calls.inputs).To(BeEmpty())
			record, err := store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			Expect(record.Attachments[0].Phase).To(Equal(preparedstate.DeletePending))
			Expect(record.Attachments[0].DeleteLockBootID).To(Equal(store.BootID()))
			// A replacement inode would let a second DEL bypass the live child.
			path := filepath.Join(dir, "prepared-state.db.add-0000:01:00.0.lock")
			Expect(os.Rename(path, path+".held")).To(Succeed())
			if operation == "Stop" {
				Expect(retry()).To(MatchError(os.ErrNotExist))
			} else {
				Expect(retry()).To(Succeed())
			}
			Expect(calls.inputs).To(BeEmpty())
			Expect(path).NotTo(BeAnExistingFile())
			Expect(os.Rename(path+".held", path)).To(Succeed())
			Expect(release()).To(Succeed())
			Eventually(func() int {
				_ = retry()
				return len(calls.inputs)
			}, 5*time.Second).Should(Equal(1))
			record, err = store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			Expect(record.Attachments).To(BeEmpty())
			return
		}
		replacement := &api.PodSandbox{Id: "new", Uid: "pod", Linux: &api.LinuxPodSandbox{
			Namespaces: []*api.LinuxNamespace{{Type: "network", Path: filepath.Join(dir, "new")}},
		}}
		Expect(p.RunPodSandbox(ctx, pod)).To(MatchError(ContainSubstring("lock CNI operation")))
		Expect(p.RunPodSandbox(ctx, replacement)).To(MatchError(ContainSubstring("lock CNI operation")))
		Expect(p.StopPodSandbox(ctx, pod)).To(MatchError(ContainSubstring("lock CNI operation")))
		record, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(record.Attachments[0].Phase).To(Equal(preparedstate.AddPending))
		if unprepare {
			Expect(store.BeginUnprepare(record.Snapshot())).To(Succeed())
			Expect(syncAndClean(ctx, p, nil)).To(Succeed())
			Expect(p.reserved.orphans.pending).To(HaveLen(1))
		}
		Expect(calls.inputs).To(BeEmpty())

		Expect(release()).To(Succeed())
		if unprepare {
			Eventually(func() int {
				p.reserved.retryOrphans(ctx)
				return len(p.reserved.orphans.pending)
			}, 5*time.Second).Should(BeZero())
			record, err = store.Get("first")
			Expect(err).NotTo(HaveOccurred())
			Expect(store.FinishUnprepare(record.Snapshot())).To(Succeed())
		} else {
			Eventually(func() error { return p.RunPodSandbox(ctx, replacement) }, 5*time.Second).Should(Succeed())
			Expect(calls.adds).To(Equal([]string{"net0"}))
		}
		Expect(calls.inputs).To(HaveLen(1))
		Expect(calls.inputs[0].ContainerID).To(Equal("old"))
		Expect(calls.inputs[0].NetNS).To(BeEmpty())
	}, Entry("during unprepare", "ADD", true), Entry("on replacement Run", "ADD", false),
		Entry("during repeated DEL Stop", "Stop", false), Entry("during orphan DEL after reboot", "orphan", false))

	It("retains pending ADDs with missing lock files and DELs without a lock boot ID", func(ctx SpecContext) {
		path, store := newHookStore()
		defer store.Close()
		prepareHookClaimWithPlugin(store, "first", "test-plugin", 0, 1)
		calls := &recoveryCNI{}
		p, err := NewReservedNRIPlugin(&types.Config{Flags: &types.Flags{}}, store, &cni.Runtime{CNIConfig: calls, DriverName: "sriov"}, nil)
		Expect(err).NotTo(HaveOccurred())
		p.reserved.hostPCIDir = GinkgoT().TempDir()
		missingNS := filepath.Join(GinkgoT().TempDir(), "removed")
		pod := &api.PodSandbox{Id: "old", Uid: "pod", Linux: &api.LinuxPodSandbox{Namespaces: []*api.LinuxNamespace{{Type: "network", Path: missingNS}}}}
		Expect(p.RunPodSandbox(ctx, pod)).To(Succeed())
		rec, err := store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		pending := rec.Attachments[0]
		sibling := rec.Attachments[1]
		_, _, err = store.BeginDelete(rec.Snapshot(), pending)
		Expect(err).NotTo(HaveOccurred())
		// Only the sibling with a completed ADD has evidence that CNI finished.
		vf := filepath.Join(p.reserved.hostPCIDir, rec.Attachments[1].PCIAddress)
		Expect(os.MkdirAll(filepath.Join(vf, "net", "vf1"), 0700)).To(Succeed())
		Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(vf, "physfn"))).To(Succeed())
		Expect(syncAndClean(ctx, p, nil)).To(Succeed())

		rec, err = store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(calls.inputs).To(HaveLen(1))
		Expect(calls.inputs[0].IfName).To(Equal("net1"))
		Expect(rec.Attachments).To(HaveLen(1))
		Expect(rec.Attachments[0].Phase).To(Equal(preparedstate.DeletePending))
		Expect(rec.Attachments[0].PCIAddress).To(Equal(pending.PCIAddress))

		// Recreate an interrupted ADD on the sibling. Both unfinished operations
		// are ambiguous until the boot ID changes and both VFs are back on the host.
		Expect(os.Remove(path + ".add-" + sibling.PCIAddress + ".lock")).To(Succeed())
		sibling.Phase, sibling.Result = "", nil
		Expect(store.BeginAdd(rec.Snapshot(), sibling)).Error().NotTo(HaveOccurred())
		Expect(syncAndClean(ctx, p, nil)).To(Succeed())
		Expect(calls.inputs).To(HaveLen(1))

		root := filepath.Join(p.reserved.hostPCIDir, pending.PCIAddress)
		Expect(os.MkdirAll(filepath.Join(root, "net", "vf0"), 0700)).To(Succeed())
		Expect(os.Symlink(p.reserved.hostPCIDir, filepath.Join(root, "physfn"))).To(Succeed())
		p.reserved.bootID = "next-boot"
		Expect(syncAndClean(ctx, p, nil)).To(Succeed())

		rec, err = store.Get("first")
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.Attachments).To(BeEmpty())
		Expect(calls.inputs).To(HaveLen(3))
	})
})
