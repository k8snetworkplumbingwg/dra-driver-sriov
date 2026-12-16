package v1alpha1

import "errors"

// Validate checks a partial VfConfig before merging it with other configs.
func (c *VfConfig) Validate() error {
	if c.NetAttachDefName == "" && c.NetAttachDefNamespace != "" {
		return errors.New("network namespace requires a NAD name")
	}

	return nil
}
