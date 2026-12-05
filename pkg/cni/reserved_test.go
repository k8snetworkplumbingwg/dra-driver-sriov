package cni

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/containerd/nri/pkg/api"
	"github.com/containernetworking/cni/libcni"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	bolt "go.etcd.io/bbolt"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

var testReservationIdentity = preparedstate.ReservationIdentity{NodeName: "node", AttachmentOwner: preparedstate.OwnerNRI, Fingerprint: "test-allocation"}

// observingCNI inspects the committed database at the point libcni receives a request.
type observingCNI struct {
	libcni.CNI
	add func(*libcni.PluginConfig, *libcni.RuntimeConf) (cnitypes.Result, error)
	del func(*libcni.PluginConfig, *libcni.RuntimeConf) error
}

func (c *observingCNI) AddNetwork(_ context.Context, config *libcni.PluginConfig, rt *libcni.RuntimeConf) (cnitypes.Result, error) {
	return c.add(config, rt)
}

func (c *observingCNI) DelNetwork(_ context.Context, config *libcni.PluginConfig, rt *libcni.RuntimeConf) error {
	return c.del(config, rt)
}

var _ = Describe("reserved CNI networks", func() {
	It("recognizes named standalone networks by the VF and sandbox inputs", func() {
		runtime := New("test-driver", nil)
		pod := &api.PodSandbox{Id: "sandbox", Namespace: "default", Name: "worker", Uid: "uid"}
		device := &types.PreparedDevice{IfName: "net1", NetAttachDefConfig: `{"type":"sriov","name":"blue","deviceID":"0000:01:00.1"}`}
		plugin, rt, err := runtime.networkInputs(pod, "/run/netns/pod", device)
		Expect(err).NotTo(HaveOccurred())
		entry := &libcni.NetworkAttachment{Network: plugin.Network.Name, Config: plugin.Bytes, ContainerID: rt.ContainerID, CniArgs: rt.Args}
		Expect(entry.Network).To(Equal("blue"))
		Expect(runtime.MatchesCachedAttachment(entry)).To(BeTrue())
		entry.ContainerID = "other"
		Expect(runtime.MatchesCachedAttachment(entry)).To(BeFalse())
		entry.ContainerID = rt.ContainerID
		entry.Config = []byte(`{"type":"bridge","name":"blue"}`)
		Expect(runtime.MatchesCachedAttachment(entry)).To(BeFalse())
		entry.Config = plugin.Bytes
		entry.CniArgs = nil
		Expect(runtime.MatchesCachedAttachment(entry)).To(BeFalse())
		Expect(runtime.MatchesCachedAttachment(&libcni.NetworkAttachment{Network: runtime.DriverName})).To(BeTrue())
		Expect(runtime.MatchesCachedAttachment(nil)).To(BeFalse())
	})

	DescribeTable("rejects invalid network inputs before CNI ADD", func(config string) {
		runtime := New("test-driver", nil)
		_, _, err := runtime.networkInputs(&api.PodSandbox{Id: "sandbox"}, "/run/netns/pod", &types.PreparedDevice{IfName: "net1", NetAttachDefConfig: config})
		Expect(err).To(HaveOccurred())
	},
		Entry("malformed JSON", "invalid json"),
		Entry("missing plugin type", "{}"),
	)

	DescribeTable("replays the saved DEL after reopening the store", func(interruptAdd bool) {
		ctx := context.Background()
		path := filepath.Join(GinkgoT().TempDir(), "prepared-state.db")
		db, err := bolt.Open(path, 0600, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(db.Update(func(tx *bolt.Tx) error {
			_, err := tx.CreateBucket([]byte("claims"))
			return err
		})).NotTo(HaveOccurred())
		Expect(db.Close()).To(Succeed())
		open := func() *preparedstate.Store {
			GinkgoHelper()
			s, err := preparedstate.Open(path)
			Expect(err).NotTo(HaveOccurred())
			return s
		}
		store := open()
		defer func() { store.Close() }()
		const address = "0000:01:00.1"
		owner := kubeletplugin.NamespacedObject{UID: "claim", NamespacedName: k8stypes.NamespacedName{Namespace: "default", Name: "claim"}}
		pod := &api.PodSandbox{Id: "sandbox", Uid: "pod", Namespace: "default", Name: "worker"}
		device := &types.PreparedDevice{PciAddress: address, IfName: "net1", NetAttachDefConfig: `{"type":"sriov","deviceID":"0000:01:00.1"}`}
		device.Device.DeviceName, device.Device.PoolName = "vf1", "node"
		Expect(store.Reserve(testReservationIdentity, owner, "pod", types.PreparedDevices{device})).To(Succeed())
		read := func() *preparedstate.ClaimRecord {
			GinkgoHelper()
			rec, err := store.Get(owner.UID)
			Expect(err).NotTo(HaveOccurred())
			return rec
		}
		rec := read()
		Expect(store.MarkPrepared(rec.Snapshot(), rec.Devices)).To(Succeed())
		var addConfig string
		var addInputs libcni.RuntimeConf
		addCalls, delCalls := 0, 0
		plugin := &observingCNI{}
		plugin.add = func(config *libcni.PluginConfig, rt *libcni.RuntimeConf) (cnitypes.Result, error) {
			addCalls++
			addConfig, addInputs = string(config.Bytes), *rt
			a := read().Attachments[0]
			Expect(a.Phase).To(Equal(preparedstate.AddPending))
			Expect(a.Config).To(Equal(addConfig))
			Expect(a.NetNS).To(Equal(rt.NetNS))
			Expect(a.SandboxID).To(Equal(rt.ContainerID))
			Expect(a.IfName).To(Equal(rt.IfName))
			Expect(a.Args).To(Equal(rt.Args))
			Expect(config.Network.Name).To(Equal("test-driver"))
			if interruptAdd {
				Expect(store.Close()).To(Succeed())
			}
			return &current.Result{CNIVersion: "1.0.0", Interfaces: []*current.Interface{{Name: rt.IfName, Sandbox: rt.NetNS}}}, nil
		}
		delErr := errors.New("DEL interrupted")
		plugin.del = func(config *libcni.PluginConfig, rt *libcni.RuntimeConf) error {
			delCalls++
			Expect(read().Attachments[0].Phase).To(Equal(preparedstate.DeletePending))
			Expect(string(config.Bytes)).To(Equal(addConfig))
			Expect(*rt).To(Equal(addInputs))
			if delCalls == 1 {
				return delErr
			}
			return nil
		}
		runtime := &Runtime{DriverName: "test-driver", CNIConfig: plugin}
		networks := NewReservedNetworks(store, runtime)
		err = networks.Attach(ctx, read(), address, pod, "/run/netns/worker", "boot")
		if interruptAdd {
			Expect(err).To(MatchError(bolt.ErrDatabaseNotOpen))
			store = open()
			networks = NewReservedNetworks(store, runtime)
			Expect(read().Attachments[0].Phase).To(Equal(preparedstate.AddPending))
			Expect(networks.Attach(ctx, read(), address, pod, "/run/netns/worker", "boot")).To(HaveOccurred())
			Expect(addCalls).To(BeNumerically("==", 1))
		} else {
			Expect(err).NotTo(HaveOccurred())
			Expect(read().Attachments[0].Phase).To(Equal(preparedstate.Attached))
		}
		// A later stop callback can have different metadata or no namespace.
		pod.Name = "later-name"
		Expect(networks.Detach(ctx, read(), address, pod, "other-boot")).To(HaveOccurred())
		Expect(delCalls).To(BeNumerically("==", 0))
		Expect(networks.Detach(ctx, read(), address, pod, "boot")).To(MatchError(delErr))
		Expect(store.Close()).To(Succeed())
		store = open()
		networks = NewReservedNetworks(store, runtime)
		before := read()
		Expect(networks.Detach(ctx, before, address, pod, "boot")).To(Succeed())
		after := read()
		Expect(delCalls).To(BeNumerically("==", 2))
		Expect(after.Attachments).To(BeEmpty())
		Expect(after.Devices).To(Equal(before.Devices))
		Expect(after.PendingPublications).To(Equal(before.PendingPublications))
	}, Entry("after ADD commits", false), Entry("after plugin success before the result commits", true))
})

var _ = Describe("orphan PCI allocation", func() {
	It("accepts an absent allocation or one for a vanished namespace", func() {
		dir := GinkgoT().TempDir()
		attachment := preparedstate.Attachment{PCIAddress: "0000:01:00.1", NetNS: filepath.Join(dir, "old-netns")}
		Expect(checkOrphanPCIAllocation(dir, attachment)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, attachment.PCIAddress), []byte(attachment.NetNS), 0600)).To(Succeed())
		Expect(checkOrphanPCIAllocation(dir, attachment)).To(Succeed())
	})
	It("retains allocations for reused or different namespaces", func() {
		dir := GinkgoT().TempDir()
		attachment := preparedstate.Attachment{PCIAddress: "0000:01:00.1", NetNS: filepath.Join(dir, "old-netns")}
		path := filepath.Join(dir, attachment.PCIAddress)
		Expect(os.WriteFile(path, []byte(attachment.NetNS), 0600)).To(Succeed())
		Expect(os.WriteFile(attachment.NetNS, nil, 0600)).To(Succeed())
		Expect(checkOrphanPCIAllocation(dir, attachment)).To(MatchError(ContainSubstring("existing namespace path")))
		other := []byte(attachment.NetNS + "-other")
		Expect(os.WriteFile(path, other, 0600)).To(Succeed())
		Expect(checkOrphanPCIAllocation(dir, attachment)).To(MatchError(ContainSubstring("different SR-IOV CNI allocation")))
		Expect(os.ReadFile(path)).To(Equal(other))
	})
})
