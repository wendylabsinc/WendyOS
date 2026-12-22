package agentdial

// VMDeviceIDPrefix marks a discovery row as a local VM rather than a device on
// the network. Dotless, so resolveTargetInner still treats it as a provider-ish
// key rather than an address.
const VMDeviceIDPrefix = "vm:"
