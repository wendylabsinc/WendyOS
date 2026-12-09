package localmesh

import (
	"encoding/json"
	"fmt"
)

// LinkLimits counts reservations during setup and until the connection is released.
type LinkLimits struct {
	Outgoing uint32 `json:"outgoing" cbor:"o"`
	Max      uint32 `json:"max" cbor:"m"`
}

// MaxCarrierConnections bounds configurable runtime reservations and workers.
const MaxCarrierConnections = LANMaxConnections

type CarrierLimits map[string]LinkLimits

// UnmarshalJSON recognizes this agent's carriers before decoding their limits.
// A future carrier may use a different representation.
func (limits *CarrierLimits) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	known := make(CarrierLimits)
	for carrier, raw := range fields {
		if defaultConnectionLimits(carrier).Total == 0 {
			continue
		}
		var pair LinkLimits
		if err := json.Unmarshal(raw, &pair); err != nil {
			return fmt.Errorf("%s link limits: %w", carrier, err)
		}
		known[carrier] = pair
	}
	*limits = known
	return nil
}

func defaultConnectionLimits(carrier string) ConnectionLimits {
	switch carrier {
	case "ble":
		return ConnectionLimits{BLEMaxOutgoing, BLEMaxOutgoingAttempts, BLEMaxConnections}
	case "nan":
		return ConnectionLimits{NANMaxOutgoing, NANMaxOutgoingAttempts, NANMaxConnections}
	case CarrierEthernet, CarrierInfrastructureWiFi, "tcp":
		return ConnectionLimits{LANMaxOutgoing, LANMaxOutgoingAttempts, LANMaxConnections}
	default:
		return ConnectionLimits{}
	}
}

func (limits CarrierLimits) Effective(carrier string) ConnectionLimits {
	result := defaultConnectionLimits(carrier)
	if saved, ok := limits[carrier]; ok {
		result.Outgoing, result.Total = int(saved.Outgoing), int(saved.Max)
	}
	return result
}

func (limits CarrierLimits) Validate() error {
	for carrier, pair := range limits {
		if defaultConnectionLimits(carrier).Total == 0 {
			return fmt.Errorf("unknown mesh carrier %q", carrier)
		}
		if pair.Max < 1 || pair.Max > MaxCarrierConnections || pair.Outgoing > pair.Max {
			return fmt.Errorf("%s link limits (outgoing=%d, max=%d) require 0 <= outgoing <= max and 1 <= max <= %d", carrier, pair.Outgoing, pair.Max, MaxCarrierConnections)
		}
	}
	return nil
}
