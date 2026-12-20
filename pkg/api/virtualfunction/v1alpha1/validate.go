package v1alpha1

import (
	"fmt"
	"regexp"
	"strings"

	cniutils "github.com/containernetworking/cni/pkg/utils"

	k8svalidation "k8s.io/apimachinery/pkg/util/validation"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

var driverIdentifier = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

// Validate checks configuration fields and mode-specific NAD requirements.
func (c *VfConfig) Validate(configurationMode string) error {
	if c == nil {
		return fmt.Errorf("VfConfig is nil")
	}
	if c.Driver != "" && !driverIdentifier.MatchString(c.Driver) {
		return fmt.Errorf("driver must be a single identifier, not a path")
	}
	if c.IfName != "" {
		if err := cniutils.ValidateInterfaceName(c.IfName); err != nil || strings.ContainsRune(c.IfName, '\x00') {
			return fmt.Errorf("invalid Linux interface name %q", c.IfName)
		}
	}
	if c.NetAttachDefName != "" && len(k8svalidation.IsDNS1123Subdomain(c.NetAttachDefName)) != 0 {
		return fmt.Errorf("invalid netAttachDefName %q", c.NetAttachDefName)
	}
	if c.NetAttachDefNamespace != "" && len(k8svalidation.IsDNS1123Label(c.NetAttachDefNamespace)) != 0 {
		return fmt.Errorf("invalid netAttachDefNamespace %q", c.NetAttachDefNamespace)
	}
	if c.NetAttachDefNamespace != "" && c.NetAttachDefName == "" {
		return fmt.Errorf("netAttachDefNamespace requires netAttachDefName")
	}

	switch consts.ConfigurationMode(configurationMode) {
	case consts.ConfigurationModeMultus:
		return nil
	case consts.ConfigurationModeStandalone:
		if c.Driver != "vfio-pci" || c.NetAttachDefName != "" || c.NetAttachDefNamespace != "" {
			if c.NetAttachDefName == "" || c.NetAttachDefNamespace == "" {
				return fmt.Errorf("standalone attachment requires netAttachDefName and netAttachDefNamespace")
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported configuration mode %q", configurationMode)
	}
}
