package localmesh

import "fmt"

// LinkLimits counts reservations during setup and until the connection is released.
type LinkLimits struct {
	Outgoing uint32 `json:"outgoing" cbor:"o"`
	Max      uint32 `json:"max" cbor:"m"`
}

// MaxCarrierConnections bounds configurable runtime reservations and workers.
const MaxCarrierConnections = LANMaxConnections

type CarrierLimits map[string]LinkLimits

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
			return fmt.Errorf("%s link limits require 0 <= outgoing <= max and 1 <= max <= %d", carrier, MaxCarrierConnections)
		}
	}
	return nil
}
