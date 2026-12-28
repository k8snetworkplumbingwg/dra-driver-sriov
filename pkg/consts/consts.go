/*
 * Copyright 2025 The Kubernetes Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package consts

import (
	"time"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/dynamic-resource-allocation/deviceattribute"
)

const (
	GroupName                  = "sriovnetwork.k8snetworkplumbingwg.io"
	DriverName                 = "sriovnetwork.k8snetworkplumbingwg.io"
	DriverPluginCheckpointFile = "checkpoint.json"
	MultusAttributePrefix      = "k8s.cni.cncf.io"
	DefaultInterfacePrefix     = "vfnet"

	PodResource = "pods"

	AttributePciAddress    = DriverName + "/pciAddress"
	AttributePFName        = DriverName + "/PFName"
	AttributeEswitchMode   = DriverName + "/EswitchMode"
	AttributeVendorID      = DriverName + "/vendor"
	AttributeDeviceID      = DriverName + "/deviceID"
	AttributePFDeviceID    = DriverName + "/pfDeviceID"
	AttributeVFID          = DriverName + "/vfID"
	AttributeResourceName  = DriverName + "/resourceName"
	AttributeLinkType      = DriverName + "/linkType"
	AttributeRDMACapable   = DriverName + "/rdmaCapable"
	AttributeInterfaceName = DriverName + "/interfaceName"

	// AttributeVdpaType is the vDPA management type of the VF ("vhost" or "virtio").
	// It is only published when the VF exposes a vDPA device.
	AttributeVdpaType = DriverName + "/vdpaType"
	// AttributePKey is the InfiniBand partition key of the VF.
	// It is only published for InfiniBand links.
	AttributePKey = DriverName + "/pKey"
	// AttributeRepresentor is the host-side switchdev representor netdev name of
	// the VF (e.g. "enp3s0f0_0"). It is only published for PFs that were in
	// switchdev mode at discovery and lets tooling (e.g. tc-flower hardware
	// offload) locate the representor. It is static per-VF topology, not claim
	// ownership; see docs/design/representor-attributes.md for the consumer
	// contract. The driver does not program or flush tc state on the representor.
	AttributeRepresentor = DriverName + "/representor"
	// AttributePhysPortName is the kernel phys_port_name of the VF representor
	// (e.g. "pf0vf0"). It is the kernel-stable identifier of the representor and
	// is published alongside AttributeRepresentor when phys_port_name could be
	// read; it may be absent while AttributeRepresentor is present. See
	// docs/design/representor-attributes.md.
	AttributePhysPortName = DriverName + "/physPortName"

	// Administrators can publish both attributes to select an existing NAD for the device.
	AttributeNetAttachDefName      = DriverName + "/netAttachDefName"
	AttributeNetAttachDefNamespace = DriverName + "/netAttachDefNamespace"

	AttributeMultusDeviceID     = MultusAttributePrefix + "/deviceID"
	AttributeMultusResourceName = MultusAttributePrefix + "/resourceName"
	// Use upstream Kubernetes standard attribute prefix for pciAddress
	AttributeStandardPciAddress = deviceattribute.StandardDeviceAttributePrefix + "pciBusID"
	// AttributePfPciAddress is for the PCI address of the Physical Function (PF).
	AttributePfPciAddress = DriverName + "/pfPciAddress"

	// this is the most-common nonstandard prefix, supported by dranet and dracpu
	DraNetCompatPrefix = "dra.net"
	AttributeNUMANode  = DraNetCompatPrefix + "/numaNode"

	// Network device constants
	NetClass  = 0x02 // Network controller class
	SysBusPci = "/sys/bus/pci/devices"

	// Eswitch mode constants (as reported by devlink)
	EswitchModeLegacy    = "legacy"
	EswitchModeSwitchdev = "switchdev"

	// Link type constants
	LinkTypeEth        = "eth"
	LinkTypeEthernet   = "ethernet"
	LinkTypeIB         = "ib"
	LinkTypeInfiniband = "infiniband"
	LinkTypeUnknown    = "unknown"

	// RDMA device constants
	SysClassInfiniband = "/sys/class/infiniband"

	// vDPA type constants (as reported via the vdpa device's bound driver)
	VdpaTypeVhost  = "vhost"
	VdpaTypeVirtio = "virtio"
)

// Multus annotations on NADs and Pods.
const (
	MultusResourceNameAnnotation = "k8s.v1.cni.cncf.io/resourceName"
	MultusNetworksAnnotation     = "k8s.v1.cni.cncf.io/networks"
)

// Kubernetes standard attributes
var (
	// AttributePCIeRoot identifies the PCIe root complex of the device
	AttributePCIeRoot resourceapi.QualifiedName = deviceattribute.StandardDeviceAttributePCIeRoot
)

// ReservedAttributes is the set of attribute keys populated by driver discovery
// (DiscoverSriovDevices). Policy-defined DeviceAttributes must NOT override these
// keys — any attempt will be silently skipped with a warning log.
var ReservedAttributes = map[resourceapi.QualifiedName]bool{
	AttributeVendorID:           true,
	AttributeDeviceID:           true,
	AttributePFDeviceID:         true,
	AttributePciAddress:         true,
	AttributeMultusDeviceID:     true,
	AttributePFName:             true,
	AttributeEswitchMode:        true,
	AttributeVFID:               true,
	AttributePCIeRoot:           true,
	AttributePfPciAddress:       true,
	AttributeStandardPciAddress: true,
	AttributeLinkType:           true,
	AttributeRDMACapable:        true,
	AttributeVdpaType:           true,
	AttributePKey:               true,
	AttributeRepresentor:        true,
	AttributePhysPortName:       true,
	AttributeNUMANode:           true,
}

type ConfigurationMode string

const (
	ConfigurationModeStandalone ConfigurationMode = "STANDALONE"
	ConfigurationModeMultus     ConfigurationMode = "MULTUS"
)

// IsStandaloneMode reports whether the configured mode is STANDALONE or empty.
func IsStandaloneMode(mode string) bool {
	return mode == "" || ConfigurationMode(mode) == ConfigurationModeStandalone
}

// IsMultusMode reports whether the configured mode is MULTUS.
func IsMultusMode(mode string) bool {
	return ConfigurationMode(mode) == ConfigurationModeMultus
}

// DefaultPrepareStatusTimeout bounds the claim status writes of one prepare call.
const DefaultPrepareStatusTimeout = 10 * time.Second

var Backoff = wait.Backoff{
	Duration: 100 * time.Millisecond, // Initial delay
	Factor:   2.0,                    // Exponential factor
	Jitter:   0.1,                    // 10% jitter
	Steps:    5,                      // Maximum 5 attempts
	Cap:      2 * time.Second,        // Maximum delay between attempts
}
