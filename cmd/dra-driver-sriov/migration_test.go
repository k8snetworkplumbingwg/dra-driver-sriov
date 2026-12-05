package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containernetworking/cni/libcni"
	"github.com/jaypipes/ghw/pkg/pci"
	"github.com/jaypipes/pcidb"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/dynamic-resource-allocation/kubeletplugin"
	podresources "k8s.io/kubelet/pkg/apis/podresources/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	nad "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"

	api "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/sriovdra/v1alpha1"
	configapi "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/api/virtualfunction/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cdi"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cni"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/controller"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/devicestate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/flags"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host"
	mockhost "github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/host/mock"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

type checkpointDeviceInfo struct{ devicestate.DeviceInfoStore }

func (checkpointDeviceInfo) LoadDeviceInfoFromDP(_, id string) (*nad.DeviceInfo, error) {
	return &nad.DeviceInfo{Pci: &nad.PciDevice{PciAddress: id}}, nil
}

func TestCheckpointPolicyNetwork(t *testing.T) {
	for _, mode := range []consts.ConfigurationMode{consts.ConfigurationModeMultus, consts.ConfigurationModeStandalone} {
		t.Run(string(mode), func(t *testing.T) { testCheckpointPolicyNetwork(t, mode) })
	}
}

func testCheckpointPolicyNetwork(t *testing.T, mode consts.ConfigurationMode) {
	const pf, vf, device = "0000:01:00.0", "0000:01:00.1", "0000-01-00-1"
	const resource = "example.com/net"
	original := host.GetHelpers()
	t.Cleanup(func() { host.Helpers = original })
	h := mockhost.NewMockInterface(gomock.NewController(t))
	host.Helpers = h
	h.EXPECT().PCI().Return(&pci.Info{Devices: []*pci.Device{{Address: pf, Class: &pcidb.Class{ID: "02"}, Vendor: &pcidb.Vendor{ID: "8086"}, Product: &pcidb.Product{ID: "1572"}}}}, nil)
	h.EXPECT().IsSriovVF(pf).Return(false)
	h.EXPECT().TryGetPFInterfaceName(pf).Return("eth0")
	h.EXPECT().GetNicSriovMode(pf).Return(consts.EswitchModeLegacy)
	h.EXPECT().GetNumaNode(pf).Return("0", nil)
	h.EXPECT().GetPCIeRoot(pf).Return("pci0000:00", nil)
	h.EXPECT().GetLinkType(pf).Return(consts.LinkTypeEthernet, nil)
	h.EXPECT().GetVFList(pf).Return([]host.VFInfo{{PciAddress: vf, DeviceID: "154c"}}, nil)
	h.EXPECT().VerifyRDMACapability(vf).Return(false)
	h.EXPECT().IsIommufdAvailable().Return(false)
	h.EXPECT().GetDriverByBusAndDevice(vf).Return("iavf", nil).Times(2)

	claim := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "claim", Namespace: "default", UID: "uid"}}
	claim.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{{UID: "pod"}}
	claim.Status.Allocation = &resourceapi.AllocationResult{Devices: resourceapi.DeviceAllocationResult{Results: []resourceapi.DeviceRequestAllocationResult{{Driver: consts.DriverName, Device: device, Pool: "node", Request: "net"}}}}
	policy := &api.SriovResourcePolicy{ObjectMeta: metav1.ObjectMeta{Name: "policy", Namespace: "operator"}}
	policy.Spec.Configs = []api.Config{{DeviceAttributesSelector: &metav1.LabelSelector{}}}
	attrs := &api.DeviceAttributes{ObjectMeta: metav1.ObjectMeta{Name: "attrs", Namespace: "operator"}}
	attrs.Spec.Attributes = map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
		consts.AttributeNetAttachDefName:   {StringValue: new("blue")},
		consts.AttributeMultusResourceName: {StringValue: new(resource)},
	}
	network := &nad.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "blue", Namespace: "default", Annotations: map[string]string{consts.MultusResourceNameAnnotation: resource}}}
	network.Spec.Config = `{"type":"sriov","name":"blue"}`
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node"}}
	cfg := &types.Config{
		Flags: &types.Flags{NodeName: "node", Namespace: "operator", ConfigurationMode: string(mode)},
		K8sClient: flags.ClientSets{
			Interface: k8sfake.NewSimpleClientset(claim),
			Client:    fake.NewClientBuilder().WithScheme(flags.Scheme).WithObjects(policy, attrs, network).Build(),
		},
	}
	handler, err := cdi.NewHandler(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manager, err := devicestate.NewManager(cfg, handler, checkpointDeviceInfo{})
	if err != nil {
		t.Fatal(err)
	}
	owner := kubeletplugin.NamespacedObject{UID: claim.UID, NamespacedName: client.ObjectKeyFromObject(claim)}
	saved := &types.PreparedDevice{
		PodUID: "pod", ClaimNamespacedName: owner, PciAddress: vf, Config: configapi.DefaultVfConfig(),
		ContainerEdits: &cdiapi.ContainerEdits{ContainerEdits: &cdispec.ContainerEdits{}},
	}
	if mode == consts.ConfigurationModeMultus {
		saved.MultusDeviceID, saved.MultusResourceName = vf, resource
		saved.MultusNetwork = &types.MultusNetwork{Name: "old", Namespace: "default"}
	} else {
		saved.IfName = "net1"
		saved.NetAttachDefConfig = `{"name":"old","type":"sriov"}`
	}
	saved.Device.RequestNames = []string{"net"}
	saved.Device.DeviceName = device
	saved.Device.PoolName = "node"
	saved.Device.CdiDeviceIds = []string{handler.GetClaimDevices(string(claim.UID), device), handler.GetPodSpecName("pod")}
	state, err := preparedstate.OpenNodeState(t.TempDir(), preparedstate.Migration{})
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	policies := controller.NewSriovResourcePolicyReconciler(cfg.K8sClient.Client, cfg.Flags.NodeName, cfg.Flags.Namespace, manager)
	migration := checkpointMigration(t.Context(), cfg, manager, nil, policies)
	devices := types.PreparedDevices{saved}
	// A controller requeue must not let migration proceed with an empty inventory.
	err = migration.Adopt(state.Store, owner, "pod", devices)
	if err == nil || !strings.Contains(err.Error(), "not ready for checkpoint migration") {
		t.Fatalf("expected missing node to block policy loading, got %v", err)
	}
	if err := cfg.K8sClient.Client.Create(t.Context(), node); err != nil {
		t.Fatal(err)
	}

	err = migration.Adopt(state.Store, owner, "pod", devices)
	if err == nil || !strings.Contains(err.Error(), "checkpoint allocation or network configuration differs from live claim") {
		t.Fatalf("expected a changed network to fail verification, got %v", err)
	}
	if mode == consts.ConfigurationModeMultus {
		// All claims in this import should use the same policy snapshot.
		if err := cfg.K8sClient.Client.Delete(t.Context(), policy); err != nil {
			t.Fatal(err)
		}
		saved.MultusNetwork.Name = network.Name
		err = migration.Adopt(state.Store, owner, "pod", devices)
	} else {
		// Verify the matching claim against the loaded policy without contacting
		// a live NRI runtime for the subsequent sandbox inventory check.
		saved.NetAttachDefConfig, err = types.AddDeviceIDToNetConf(network.Spec.Config, vf)
		if err != nil {
			t.Fatal(err)
		}
		err = manager.AdoptCheckpointClaim(t.Context(), state.Store, owner, "pod", devices)
	}
	if err != nil {
		t.Fatal(err)
	}
	record, err := state.Store.Get(owner.UID)
	if err != nil {
		t.Fatal(err)
	}
	if mode == consts.ConfigurationModeStandalone && len(record.PendingPublications) != 0 {
		t.Fatal("standalone adoption queued a status replacement before CNI recovery")
	}
	if mode == consts.ConfigurationModeMultus && len(record.PendingPublications) != 1 {
		t.Fatal("Multus adoption lost initial status publication")
	}
}

func useTestCNICache(t *testing.T) string {
	t.Helper()
	old := libcni.CacheDir
	libcni.CacheDir = t.TempDir()
	t.Cleanup(func() { libcni.CacheDir = old })
	return libcni.CacheDir
}

func TestFreshNodeRejectsNamedNetworkCache(t *testing.T) {
	cache := useTestCNICache(t)
	if err := os.Mkdir(filepath.Join(cache, "results"), 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"kind": libcni.CNICacheV1, "networkName": "blue", "containerId": "sandbox", "ifName": "net0",
		"config": []byte(`{"name":"blue","type":"sriov","deviceID":"0000:01:00.1"}`),
		"cniArgs": [][2]string{
			{"IgnoreUnknown", "true"}, {"K8S_POD_NAMESPACE", "default"}, {"K8S_POD_NAME", "worker"},
			{"K8S_POD_INFRA_CONTAINER_ID", "sandbox"}, {"K8S_POD_UID", "pod"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(cache, "results", "blue-sandbox-net0"), data, 0600); err != nil {
		t.Fatal(err)
	}
	runtime := cni.New(consts.DriverName, nil)
	cfg := &types.Config{Flags: &types.Flags{CdiRoot: t.TempDir()}}
	err = checkFreshNode(t.Context(), cfg, runtime)
	if err == nil || !strings.Contains(err.Error(), "existing driver CNI attachment") {
		t.Fatalf("expected cached network to block fresh initialization, got %v", err)
	}
}

type emptyPodResources struct {
	podresources.UnimplementedPodResourcesListerServer
}

func (emptyPodResources) List(context.Context, *podresources.ListPodResourcesRequest) (*podresources.ListPodResourcesResponse, error) {
	return &podresources.ListPodResourcesResponse{}, nil
}

func TestFreshNodeCacheEvidence(t *testing.T) {
	root := t.TempDir()
	socketDir := filepath.Join(root, "pod-resources")
	if err := os.Mkdir(socketDir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(socketDir, "kubelet.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	podresources.RegisterPodResourcesListerServer(server, emptyPodResources{})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	cfg := &types.Config{Flags: &types.Flags{CdiRoot: t.TempDir(), KubeletPluginsDirectoryPath: filepath.Join(root, "plugins")}}
	for _, tc := range []struct {
		name, file, data string
		block            bool
	}{
		{"missing cache", "", "", false},
		{"truncated driver result", consts.DriverName + "-sandbox-net0", "{", true},
		{"incomplete driver result", consts.DriverName + "-sandbox-net0", "{}", true},
		{"unreadable driver result", consts.DriverName + "-sandbox-net0", "", true},
		{"unrelated damaged result", consts.DriverName + ".other-sandbox-eth0", "{", false},
		{"unrelated network", "bridge-sandbox-eth0", `{"kind":"cniCacheV1","networkName":"bridge","containerId":"sandbox","ifName":"eth0"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := useTestCNICache(t)
			if tc.file != "" {
				dir := filepath.Join(cache, "results")
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, tc.file)
				var err error
				if tc.data == "" {
					err = os.Symlink("missing", path)
				} else {
					err = os.WriteFile(path, []byte(tc.data), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			dir := t.TempDir()
			migration := checkpointMigration(t.Context(), cfg, nil, cni.New(consts.DriverName, nil), nil)
			state, err := preparedstate.OpenNodeState(dir, migration)
			if state != nil {
				defer state.Close()
			}
			if !tc.block {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.file) {
				t.Fatalf("expected cache file %q to prevent initialization, got %v", tc.file, err)
			}
			if _, err := os.Stat(filepath.Join(dir, "prepared-state.db")); !os.IsNotExist(err) {
				t.Fatalf("unexpected database after failed fresh-node check: %v", err)
			}
		})
	}
}
