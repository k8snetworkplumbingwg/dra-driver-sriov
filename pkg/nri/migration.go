package nri

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/cni"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/preparedstate"
)

// sandboxInventory collects one complete runtime snapshot before the regular
// hooks register. The stub requires at least one subscribed lifecycle event.
type sandboxInventory struct{ snapshots chan []*api.PodSandbox }

func (s *sandboxInventory) PostStartContainer(context.Context, *api.PodSandbox, *api.Container) error {
	return nil
}
func (s *sandboxInventory) Synchronize(_ context.Context, pods []*api.PodSandbox, _ []*api.Container) ([]*api.ContainerUpdate, error) {
	select {
	case s.snapshots <- pods:
	default:
	}
	return nil, nil
}

// CheckpointInventory identifies the sandboxes and boot present during migration.
type CheckpointInventory struct {
	pods []*api.PodSandbox
	boot string
}

// ReadCheckpointInventory waits for NRI's initial synchronization.
func ReadCheckpointInventory(ctx context.Context) (*CheckpointInventory, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	boot, err := preparedstate.ReadBootID()
	if err != nil {
		return nil, err
	}
	closed := make(chan struct{}, 1)
	collector := &sandboxInventory{snapshots: make(chan []*api.PodSandbox, 1)}
	st, err := stub.New(collector, stub.WithOnClose(func() {
		select {
		case closed <- struct{}{}:
		default:
		}
	}))
	if err != nil {
		return nil, err
	}
	if err = st.Start(ctx); err != nil {
		return nil, err
	}
	defer st.Stop()
	select {
	case pods := <-collector.snapshots:
		return &CheckpointInventory{pods: pods, boot: boot}, nil
	case <-closed:
		return nil, errors.New("NRI closed before inventory synchronization")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// NRI can still list stopped sandboxes after a restart. It does not expose
// readiness, so exclude only candidates without a surviving network namespace.
func (s *CheckpointInventory) checkpointSandbox(podUID k8stypes.UID) (*api.PodSandbox, error) {
	var pod *api.PodSandbox
	for _, candidate := range s.pods {
		if candidate.GetUid() != string(podUID) {
			continue
		}
		netNS := getNetworkNamespace(candidate)
		if netNS == "" {
			continue
		}
		if _, err := os.Stat(netNS); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("inspect network namespace for sandbox %q: %w", candidate.Id, err)
		}
		if pod != nil {
			return nil, fmt.Errorf("multiple sandboxes for pod %q with existing network namespaces", podUID)
		}
		pod = candidate
	}
	if pod == nil || pod.Id == "" {
		return nil, fmt.Errorf("cannot identify the live sandbox and namespace for pod %q", podUID)
	}
	return pod, nil
}

// AdoptAttachments verifies the exact CNI inputs and cached result against a
// live sandbox. Only CHECK is executed. The normal stop hook later runs DEL.
func (s *CheckpointInventory) AdoptAttachments(ctx context.Context, store *preparedstate.Store, runtime *cni.Runtime, uid, podUID k8stypes.UID) error {
	pod, err := s.checkpointSandbox(podUID)
	if err != nil {
		return err
	}
	record, err := store.Get(uid)
	if err != nil {
		return err
	}
	for _, vf := range record.Devices {
		if err := runtime.AdoptCheckpointNetwork(ctx, store, uid, vf, pod, getNetworkNamespace(pod), s.boot); err != nil {
			return fmt.Errorf("adopt VF %s: %w", vf.PciAddress, err)
		}
	}
	return nil
}
