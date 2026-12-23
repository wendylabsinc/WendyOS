package main

/*
#include "../../../../sdk/swift/Host/Sources/CWendyHost/include/WendyHost.h"
*/
import "C"

import "unsafe"

//export WDDeviceWiFiCreate
func WDDeviceWiFiCreate(selector *C.char, secure C.int32_t) C.uint64_t {
	return C.uint64_t(desktop.DeviceWiFiCreate(C.GoString(selector), secure != 0))
}

//export WDDeviceWiFiRead
func WDDeviceWiFiRead(id C.uint64_t, scan C.int32_t) *C.WDDeviceWiFiSnapshot {
	value, err := desktop.DeviceWiFiRead(uint64(id), scan != 0)
	p := alloc[C.WDDeviceWiFiSnapshot](1)
	p.status = status(err)
	p.connected = boolInt(value.WiFi.GetConnected())
	p.ssid = C.CString(value.WiFi.GetSsid())
	p.wifi_error, p.scan_error, p.known_error = C.CString(value.WiFiError), C.CString(value.ScanError), C.CString(value.KnownError)
	p.networks, p.network_count = alloc[C.WDWiFiNetwork](len(value.Networks)), C.size_t(len(value.Networks))
	for i, n := range value.Networks {
		unsafe.Slice(p.networks, len(value.Networks))[i] = C.WDWiFiNetwork{ssid: C.CString(n.GetSsid()), security: C.int32_t(n.GetSecurity()), signal: C.int32_t(n.GetSignalStrength()), has_signal: boolInt(n.SignalStrength != nil), known: boolInt(n.GetIsKnown()), connected: boolInt(n.GetIsConnected()), priority: C.int32_t(n.GetPriority())}
	}
	p.known, p.known_count = alloc[C.WDWiFiNetwork](len(value.Known)), C.size_t(len(value.Known))
	for i, n := range value.Known {
		unsafe.Slice(p.known, len(value.Known))[i] = C.WDWiFiNetwork{ssid: C.CString(n.GetSsid()), security: C.int32_t(n.GetSecurity()), known: 1, priority: C.int32_t(n.GetPriority())}
	}
	return p
}

//export WDDeviceWiFiJoin
func WDDeviceWiFiJoin(id C.uint64_t, ssid, password *C.char, security, hidden C.int32_t, outcome *C.int32_t) *C.WDStatus {
	result, err := desktop.DeviceWiFiJoin(uint64(id), C.GoString(ssid), C.GoString(password), int32(security), hidden != 0)
	if outcome != nil {
		*outcome = C.int32_t(result)
	}
	return statusResult(err)
}

//export WDDeviceWiFiCancel
func WDDeviceWiFiCancel(id C.uint64_t) { desktop.DeviceWiFiCancel(uint64(id)) }

//export WDDeviceWiFiClose
func WDDeviceWiFiClose(id C.uint64_t) { desktop.DeviceWiFiClose(uint64(id)) }

//export WDDeviceWiFiSnapshotFree
func WDDeviceWiFiSnapshotFree(p *C.WDDeviceWiFiSnapshot) {
	if p == nil {
		return
	}
	for _, n := range unsafe.Slice(p.networks, int(p.network_count)) {
		free(n.ssid)
	}
	for _, n := range unsafe.Slice(p.known, int(p.known_count)) {
		free(n.ssid)
	}
	free(p.networks)
	free(p.known)
	free(p.ssid)
	free(p.wifi_error)
	free(p.scan_error)
	free(p.known_error)
	free(p.status.message)
	free(p)
}
