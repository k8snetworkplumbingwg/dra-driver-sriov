package cdi

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/types"
)

const (
	cdiVendor = consts.DriverName
	cdiClass  = "vf"
	cdiKind   = cdiVendor + "/" + cdiClass

	cdiCommonDeviceName = "dra-driver-sriov"
	specExtension       = ".yaml"
	stagingDirPrefix    = ".dra-cdi-"
)

type Handler struct {
	rootPath string
}

// NewHandler returns a Handler that writes and removes CDI Spec files.
func NewHandler(cdiRootPath string) (*Handler, error) {
	rootPath, err := filepath.Abs(cdiRootPath)
	if err != nil {
		return nil, fmt.Errorf("resolve CDI spec directory: %w", err)
	}
	removeStagingDirs(rootPath)

	return &Handler{rootPath: rootPath}, nil
}

// removeStagingDirs clears staging at startup, assuming the node plugin is the sole writer.
func removeStagingDirs(rootPath string) {
	dirs, err := os.ReadDir(rootPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		klog.ErrorS(err, "Could not inspect CDI staging directories", "path", rootPath)
		return
	}

	for _, dir := range dirs {
		if !dir.IsDir() || !strings.HasPrefix(dir.Name(), stagingDirPrefix) {
			continue
		}

		path := filepath.Join(rootPath, dir.Name())
		if err := os.RemoveAll(path); err != nil {
			klog.ErrorS(err, "Could not remove CDI staging directory", "path", path)
		}
	}
}

// NOT used right now
func (cdi *Handler) CreateCommonSpecFile() error {
	spec := &cdispec.Spec{
		Kind: cdiKind,
		Devices: []cdispec.Device{
			{
				Name: cdiCommonDeviceName,
				ContainerEdits: cdispec.ContainerEdits{
					Env: []string{
						fmt.Sprintf("KUBERNETES_NODE_NAME=%s", os.Getenv("NODE_NAME")),
						fmt.Sprintf("DRA_RESOURCE_DRIVER_NAME=%s", consts.DriverName),
					},
				},
			},
		},
	}

	minVersion, err := cdispec.MinimumRequiredVersion(spec)
	if err != nil {
		return fmt.Errorf("failed to get minimum required CDI spec version: %v", err)
	}
	spec.Version = minVersion

	specName, err := cdiapi.GenerateNameForTransientSpec(spec, cdiCommonDeviceName)
	if err != nil {
		return fmt.Errorf("failed to generate Spec name: %w", err)
	}

	return cdi.writeSpec(spec, specName)
}

// CreateClaimSpecFile writes the CDI spec for a claim's prepared devices.
func (cdi *Handler) CreateClaimSpecFile(claimUID k8stypes.UID, preparedDevices types.PreparedDevices) error {
	return cdi.writeClaimSpec(claimUID, preparedDevices, false)
}

// EnsureClaimSpecFile reuses a cached claim's CDI spec if its devices and edits match.
func (cdi *Handler) EnsureClaimSpecFile(claimUID k8stypes.UID, preparedDevices types.PreparedDevices) error {
	return cdi.writeClaimSpec(claimUID, preparedDevices, true)
}

// writeClaimSpec builds a claim spec and reuses a matching file when reuse is true.
func (cdi *Handler) writeClaimSpec(claimUID k8stypes.UID, preparedDevices types.PreparedDevices, reuse bool) error {
	if claimUID == "" {
		return fmt.Errorf("claim CDI spec requires a claim UID")
	}
	if len(preparedDevices) == 0 {
		return fmt.Errorf("claim %q CDI spec requires at least one device", claimUID)
	}
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, string(claimUID))

	spec := &cdispec.Spec{
		Kind:    cdiKind,
		Devices: []cdispec.Device{},
	}

	for _, device := range preparedDevices {
		cdiDevice := cdispec.Device{
			Name:           fmt.Sprintf("%s-%s", claimUID, device.Device.DeviceName),
			ContainerEdits: *device.ContainerEdits.ContainerEdits,
		}

		spec.Devices = append(spec.Devices, cdiDevice)
	}
	minVersion, err := cdispec.MinimumRequiredVersion(spec)
	if err != nil {
		return fmt.Errorf("failed to get minimum required CDI spec version: %v", err)
	}
	spec.Version = minVersion

	if reuse {
		old, err := cdiapi.ReadSpec(filepath.Join(cdi.rootPath, specName+specExtension), 0)
		if err == nil && old.Kind == spec.Kind && equality.Semantic.DeepEqual(old.Devices, spec.Devices) {
			return nil
		}
	}
	return cdi.writeSpec(spec, specName)
}

func (cdi *Handler) CreateGlobalPodSpecFile(podUID string, pciAddresses []string) error {
	envs := []string{fmt.Sprintf("SRIOVNETWORK_PCI_ADDRESSES=%s", strings.Join(pciAddresses, ","))}
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, podUID)

	cdiDevice := cdispec.Device{
		Name: podUID,
		ContainerEdits: cdispec.ContainerEdits{
			Env: envs,
		},
	}

	spec := &cdispec.Spec{
		Kind:    cdiKind,
		Devices: []cdispec.Device{cdiDevice},
	}

	minVersion, err := cdispec.MinimumRequiredVersion(spec)
	if err != nil {
		return fmt.Errorf("failed to get minimum required CDI spec version: %v", err)
	}
	spec.Version = minVersion

	return cdi.writeSpec(spec, specName)
}

// writeSpec publishes a CDI spec atomically and cleans up its staging files.
func (cdi *Handler) writeSpec(spec *cdispec.Spec, name string) error {
	if err := os.MkdirAll(cdi.rootPath, 0755); err != nil {
		return fmt.Errorf("create CDI spec directory: %w", err)
	}

	// Stage each write separately so CDI's temporary files are also removed on failure.
	staging, err := os.MkdirTemp(cdi.rootPath, stagingDirPrefix)
	if err != nil {
		return fmt.Errorf("create CDI staging directory: %w", err)
	}
	defer os.RemoveAll(staging)

	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(staging), cdiapi.WithAutoRefresh(false))
	if err != nil {
		return err
	}

	name += specExtension
	if err := cache.WriteSpec(spec, name); err != nil {
		return err
	}

	if err := os.Rename(filepath.Join(staging, name), filepath.Join(cdi.rootPath, name)); err != nil {
		return fmt.Errorf("publish CDI spec %s: %w", name, err)
	}
	return nil
}

// DeleteSpecFile removes the spec for a claim or Pod UID and succeeds if it is already absent.
func (cdi *Handler) DeleteSpecFile(uid string) error {
	specName := cdiapi.GenerateTransientSpecName(cdiVendor, cdiClass, uid)
	err := os.Remove(filepath.Join(cdi.rootPath, specName+specExtension))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (cdi *Handler) GetClaimDevices(claimUID string, device string) string {
	return cdiparser.QualifiedName(cdiVendor, cdiClass, fmt.Sprintf("%s-%s", claimUID, device))
}

func (cdi *Handler) GetPodSpecName(podUID string) string {
	return cdiparser.QualifiedName(cdiVendor, cdiClass, podUID)
}
