package commands

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/wendylabsinc/wendy/go/internal/shared/vm"
)

func newVMSerialCmd() *cobra.Command {
	var port string
	var baud uint32
	var clear bool
	cmd := &cobra.Command{
		Use: "serial [name]", Short: "Show or configure host serial passthrough for a stopped VM",
		Long: "Persist one host serial port and exact baud for foreground VM starts: a COM port on Windows, a /dev path on macOS and Linux. Uses 8N1, no handshake, DTR/RTS disabled. Guest baud changes do not alter the host. Stop the VM before changing its mapping.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, err := resolveVMName(args, "configure serial passthrough for")
			if err != nil {
				return err
			}
			s, err := vm.NewStore()
			if err != nil {
				return err
			}
			if err := vm.ValidName(name); err != nil {
				return err
			}
			st, err := s.Status(name)
			if err != nil {
				return err
			}
			if !st.Exists {
				return fmt.Errorf("no VM named %q", name)
			}
			changed := cmd.Flags().Changed("port") || cmd.Flags().Changed("baud")
			if clear && changed {
				return fmt.Errorf("use either --clear or --port and --baud")
			}
			if clear {
				return s.ConfigureSerial(name, nil)
			}
			if changed {
				if !cmd.Flags().Changed("port") || !cmd.Flags().Changed("baud") {
					return fmt.Errorf("specify both --port <host serial port> and --baud <exact rate>")
				}
				return s.ConfigureSerial(name, &vm.SerialConfig{Port: vm.NormalizeSerialPort(port), Baud: baud})
			}
			c, err := s.ReadSerial(name)
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(c)
		},
	}
	cmd.Flags().StringVar(&port, "port", "", "Host serial port: COM12 on Windows, /dev/cu.usbmodem… on macOS, /dev/ttyACM0 or /dev/serial/by-id/… on Linux")
	cmd.Flags().Uint32Var(&baud, "baud", 0, "Exact baud supported by the host driver; no rounding")
	cmd.Flags().BoolVar(&clear, "clear", false, "Remove the persisted mapping")
	return cmd
}
