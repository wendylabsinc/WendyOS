package liteclient

import "golang.org/x/sys/unix"

func configureUSBTTY(fd int) error {
	// Apply raw 8N1 with no flow control or input/output translation.
	settings, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err == nil {
		settings.Iflag, settings.Oflag, settings.Lflag = 0, 0, 0
		settings.Cflag = unix.B115200 | unix.CS8 | unix.CREAD | unix.CLOCAL
		settings.Cc[unix.VMIN], settings.Cc[unix.VTIME] = 1, 0
		err = unix.IoctlSetTermios(fd, unix.TCSETS, settings)
	}
	return err
}
