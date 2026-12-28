package v1alpha1

import (
	"errors"
	"fmt"

	"github.com/k8snetworkplumbingwg/dra-driver-sriov/pkg/consts"
)

// VF attribute bounds and allowed values.
const (
	vlanMin = 0
	vlanMax = 4094
	qosMin  = 0
	qosMax  = 7

	VlanProto8021q  = "802.1q"
	VlanProto8021ad = "802.1ad"

	LinkStateAuto    = "auto"
	LinkStateEnable  = "enable"
	LinkStateDisable = "disable"
)

// Validate checks a partial VfConfig before merging it with other configs.
func (c *VfConfig) Validate() error {
	if c.NetAttachDefName == "" && c.NetAttachDefNamespace != "" {
		return errors.New("network namespace requires a NAD name")
	}
	if c.VF != nil {
		if err := c.VF.Validate(); err != nil {
			return err
		}
	}

	return nil
}

// Validate checks the native VF link attributes for valid ranges and values.
// Only non-nil (explicitly requested) fields are validated.
func (v *VFLinkConfig) Validate() error {
	return v.validate()
}

// validate checks the native VF link attributes for valid ranges and values.
// Only non-nil (explicitly requested) fields are validated.
func (v *VFLinkConfig) validate() error {
	vlanFieldsSet := v.VLAN != nil || v.Qos != nil || v.VlanProto != nil
	if vlanFieldsSet && (v.VLAN == nil || v.Qos == nil || v.VlanProto == nil) {
		return fmt.Errorf("vlan, qos and vlanProto must be set together")
	}
	rateFieldsSet := v.MinTxRate != nil || v.MaxTxRate != nil
	if rateFieldsSet && (v.MinTxRate == nil || v.MaxTxRate == nil) {
		return fmt.Errorf("minTxRate and maxTxRate must be set together")
	}

	if v.VLAN != nil && (*v.VLAN < vlanMin || *v.VLAN > vlanMax) {
		return fmt.Errorf("vlan %d out of range [%d-%d]", *v.VLAN, vlanMin, vlanMax)
	}
	if v.Qos != nil && (*v.Qos < qosMin || *v.Qos > qosMax) {
		return fmt.Errorf("qos %d out of range [%d-%d]", *v.Qos, qosMin, qosMax)
	}
	if v.VlanProto != nil {
		switch *v.VlanProto {
		case VlanProto8021q, VlanProto8021ad:
		default:
			return fmt.Errorf("invalid vlanProto %q, expected %q or %q", *v.VlanProto, VlanProto8021q, VlanProto8021ad)
		}
	}
	if v.LinkState != nil {
		switch *v.LinkState {
		case LinkStateAuto, LinkStateEnable, LinkStateDisable:
		default:
			return fmt.Errorf("invalid linkState %q, expected %q, %q or %q", *v.LinkState, LinkStateAuto, LinkStateEnable, LinkStateDisable)
		}
	}
	if v.MinTxRate != nil && *v.MinTxRate < 0 {
		return fmt.Errorf("minTxRate %d must not be negative", *v.MinTxRate)
	}
	if v.MaxTxRate != nil && *v.MaxTxRate < 0 {
		return fmt.Errorf("maxTxRate %d must not be negative", *v.MaxTxRate)
	}
	if v.MinTxRate != nil && v.MaxTxRate != nil && *v.MinTxRate > *v.MaxTxRate {
		return fmt.Errorf("minTxRate %d must not exceed maxTxRate %d", *v.MinTxRate, *v.MaxTxRate)
	}
	return nil
}

// ValidateLinkType rejects native VF options not supported by IPoIB. The kernel
// IPoIB PF exposes VF link state, but no VLAN, spoof checking, trust or rate setters.
func (v *VFLinkConfig) ValidateLinkType(linkType string) error {
	if linkType == consts.LinkTypeInfiniband || linkType == consts.LinkTypeIB {
		if v.VLAN != nil || v.Qos != nil || v.VlanProto != nil || v.SpoofChk != nil || v.Trust != nil || v.MinTxRate != nil || v.MaxTxRate != nil {
			return fmt.Errorf("native InfiniBand VF configuration only supports linkState; vlan, qos, vlanProto, spoofChk, trust, minTxRate and maxTxRate are unsupported")
		}
	}
	return nil
}
