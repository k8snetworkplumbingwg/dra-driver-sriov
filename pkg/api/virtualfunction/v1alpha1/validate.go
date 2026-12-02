package v1alpha1

import "fmt"

// Validate ensures that VfConfig has a valid set of values.
func (c *VfConfig) Validate() error {
	if c.RequireAutoAttach {
		if c.NetAttachDefName == "" && c.NetAttachDefNamespace != "" {
			return fmt.Errorf("network namespace requires a NAD name")
		}
		return nil
	}
	if c.Driver == "" {
		return fmt.Errorf("no driver set")
	}
	if c.NetAttachDefName == "" {
		return fmt.Errorf("no net attach def name set")
	}

	return nil
}
