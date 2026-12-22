package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/usbsetup"

// Tests can simulate a pending interface without probing the host.
var pendingUSBSetupIface = usbsetup.PendingInterface

func pendingUSBSetupNotice() string { return usbsetup.Notice(pendingUSBSetupIface()) }
