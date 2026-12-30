//go:build (!linux && !darwin) || android || ios

package ros2camera

func openH264Decoder() h264Decoder { return nil }
