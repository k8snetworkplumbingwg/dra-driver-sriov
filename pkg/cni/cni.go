/*
Copyright 2025 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package cni provides integration between ResourceClaims and the (CNI) specification.
// It implements the logic required to attach and detach network interfaces
// for Pods based on ResourceClaims.
package cni

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/containerd/nri/pkg/api"
	"github.com/containernetworking/cni/libcni"
	cnitypes "github.com/containernetworking/cni/pkg/types"
	cni100 "github.com/containernetworking/cni/pkg/types/100"
	netattdefclientutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/klog/v2"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

// Runtime represents a CNI (Container Network Interface) runtime environment
// that manages the lifecycle of network attachments for Pods via ResourceClaims.
type Runtime struct {
	CNIConfig  libcni.CNI
	DriverName string
}

// New creates and returns a new CNI Runtime instance.
func New(
	driverName string,
	cniPath []string,
) *Runtime {
	exec := &RawExec{
		Stderr: os.Stderr,
		// ChrootDir: chrootDir,
	}

	rntm := &Runtime{
		CNIConfig:  libcni.NewCNIConfig(cniPath, exec),
		DriverName: driverName,
	}

	return rntm
}

func podArgs(pod *api.PodSandbox) [][2]string {
	return [][2]string{
		{"IgnoreUnknown", "true"},
		{"K8S_POD_NAMESPACE", pod.Namespace},
		{"K8S_POD_NAME", pod.Name},
		{"K8S_POD_INFRA_CONTAINER_ID", pod.Id},
		{"K8S_POD_UID", pod.Uid},
	}
}

// networkInputs builds the plugin configuration and runtime arguments for one
// VF. ADD and DEL use the same sandbox identity, interface name and pod arguments.
func (rntm *Runtime) networkInputs(pod *api.PodSandbox, podNetworkNamespace string, deviceConfig *types.PreparedDevice) (*libcni.PluginConfig, *libcni.RuntimeConf, error) {
	rt := &libcni.RuntimeConf{
		ContainerID: pod.Id,
		NetNS:       podNetworkNamespace,
		IfName:      deviceConfig.IfName,
		Args:        podArgs(pod),
	}
	rawNetConf, err := netattdefclientutils.GetCNIConfigFromSpec(deviceConfig.NetAttachDefConfig, rntm.DriverName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to GetCNIConfigFromSpec: %w", err)
	}

	pluginConf, err := libcni.NetworkPluginConfFromBytes(rawNetConf)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to NetworkPluginConfFromBytes: %w", err)
	}
	return pluginConf, rt, nil
}

// addNetwork executes the prepared request and converts the plugin result for claim status.
func (rntm *Runtime) addNetwork(ctx context.Context, pluginConf *libcni.PluginConfig, rt *libcni.RuntimeConf) (*resourcev1.NetworkDeviceData, map[string]any, error) {
	cniResult, err := rntm.CNIConfig.AddNetwork(ctx, pluginConf, rt)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to AddNetwork: %w", err)
	}
	klog.FromContext(ctx).V(3).Info("Runtime.AttachedNetwork", "cniResult", cniResult)
	return networkStatusFromResult(cniResult)
}

// networkStatusFromResult converts a fresh or recovered ADD result for claim status.
func networkStatusFromResult(cniResult cnitypes.Result) (*resourcev1.NetworkDeviceData, map[string]any, error) {
	if cniResult == nil {
		return nil, nil, fmt.Errorf("cni result is nil")
	}

	// Convert to NetworkDeviceData (minimal info)
	netData, err := cniResultToNetworkData(cniResult)
	if err != nil {
		return nil, nil, err
	}

	// Convert full CNI 1.0.0 result to a generic map to avoid information loss
	cni100Result, err := cni100.NewResultFromResult(cniResult)
	if err != nil {
		return netData, nil, fmt.Errorf("failed to convert CNI result to 1.0.0: %v", err)
	}
	raw, err := json.Marshal(cni100Result)
	if err != nil {
		return netData, nil, fmt.Errorf("failed to marshal CNI result: %v", err)
	}
	var resultMap map[string]interface{}
	if err := json.Unmarshal(raw, &resultMap); err != nil {
		return netData, nil, fmt.Errorf("failed to unmarshal CNI result into map: %v", err)
	}

	return netData, resultMap, nil
}

// delNetwork runs CNI DEL with the plugin configuration and sandbox inputs used for ADD.
func (rntm *Runtime) delNetwork(ctx context.Context, pluginConf *libcni.PluginConfig, rt *libcni.RuntimeConf) error {
	if err := rntm.CNIConfig.DelNetwork(ctx, pluginConf, rt); err != nil {
		return fmt.Errorf("failed to DelNetwork: %w", err)
	}

	return nil
}
