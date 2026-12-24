package scan

// Failure codes also cross the macOS __ble-check subprocess boundary. Keep
// them distinct from ordinary process exits (1, 2) and signal termination.
type Failure int

const (
	PermissionDenied Failure = 21 + iota
	Restricted
	PoweredOff
	Unsupported
	AdapterTimeout
	NoAdapter
	CheckFailed
	DiscoveryStopped
	ScanFailed
)

func (f Failure) Error() string {
	switch f {
	case PermissionDenied:
		return "Bluetooth access was denied"
	case Restricted:
		return "Bluetooth access is restricted by system policy"
	case PoweredOff:
		return "Bluetooth is turned off"
	case Unsupported:
		return "Bluetooth Low Energy is unsupported"
	case AdapterTimeout:
		return "Bluetooth adapter startup timed out"
	case NoAdapter:
		return "no matching Bluetooth adapter found"
	case CheckFailed:
		return "Bluetooth unavailable - your terminal may not have Bluetooth permission"
	case DiscoveryStopped:
		return "Bluetooth discovery stopped"
	default:
		return "Bluetooth discovery could not start"
	}
}
