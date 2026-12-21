package localmesh

import "crypto/tls"

// BLEKeyExchangeGroups offers hybrid key exchange and keeps X25519 for
// authenticated peers that still run pre-hybrid Wendy Net BLE software.
func BLEKeyExchangeGroups() []tls.CurveID {
	return []tls.CurveID{tls.X25519MLKEM768, tls.X25519}
}
