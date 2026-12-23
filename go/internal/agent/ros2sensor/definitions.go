package ros2sensor

import (
	"embed"
	"strings"
)

// msgdefs holds the definition of every message this package publishes and of
// the messages those are made of, as ROS 2 distributes them, comments left
// out. A recording carries them so it can be decoded without ROS 2.
//
//go:embed msgdefs/*/*.msg
var msgdefs embed.FS

// messageDependencies lists, for each published type, the messages it is made
// of, nearest first.
var messageDependencies = map[string][]string{
	"sensor_msgs/msg/Image":               {"std_msgs/Header", "builtin_interfaces/Time"},
	"sensor_msgs/msg/Temperature":         {"std_msgs/Header", "builtin_interfaces/Time"},
	"std_msgs/msg/UInt8MultiArray":        {"std_msgs/MultiArrayLayout", "std_msgs/MultiArrayDimension"},
	"diagnostic_msgs/msg/DiagnosticArray": {"std_msgs/Header", "diagnostic_msgs/DiagnosticStatus", "builtin_interfaces/Time", "diagnostic_msgs/KeyValue"},
}

// definitionSeparator goes between a message and each one it depends on in
// the "ros2msg" schema encoding of MCAP, as rosbag2 writes it.
const definitionSeparator = "================================================================================\n"

// MessageDefinition returns the definition of a message type this package
// publishes, such as "sensor_msgs/msg/Image", followed by the definitions it
// depends on: the text an MCAP schema record with encoding "ros2msg" holds.
func MessageDefinition(rosType string) (string, bool) {
	dependencies, ok := messageDependencies[rosType]
	if !ok {
		return "", false
	}
	var text strings.Builder
	for i, name := range append([]string{strings.Replace(rosType, "/msg/", "/", 1)}, dependencies...) {
		body, err := msgdefs.ReadFile("msgdefs/" + name + ".msg")
		if err != nil {
			return "", false
		}
		if i > 0 {
			text.WriteString(definitionSeparator + "MSG: " + name + "\n")
		}
		text.Write(body)
	}
	return text.String(), true
}
