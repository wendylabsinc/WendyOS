# Run by systemd after a minute of unanswered commands. Recheck the
# physical adapter and radio users inside the job, immediately before close.
set -eu
[ "$#" = 3 ]
export LC_ALL=C
board=$(sed -n 's/^BOARD=//p' /etc/wendyos/device-type)
case "$board" in
    raspberry-pi-4) uart=arm,pl011 ;;
    raspberry-pi-5) uart=brcm,bcm7271-uart ;;
    *) exit 1 ;;
esac
device=/sys/bus/serial/devices/serial0-0
driver=/sys/bus/serial/drivers/hci_uart_bcm
hci=/sys/class/bluetooth/hci0
[ "$(readlink -f "$hci/device")" = "$(readlink -f "$device")" ]
[ "$(readlink -f "$device/driver")" = "$driver" ]
[ "$(tr -d '\000' < "$device/of_node/compatible")" = brcm,bcm43438-bt ]
tr '\000' '\n' < "$device/of_node/../compatible" | grep -Fxq "$uart"
[ -s "$device/of_node/shutdown-gpios" ]
[ -w "$driver/unbind" ] && [ -w "$driver/bind" ] || exit 1
[ "$(cat "$hci"/rfkill*/soft)" = 0 ]
[ "$(cat "$hci"/rfkill*/hard)" = 0 ]
property() {
    busctl --timeout=2 get-property org.bluez /org/bluez/hci0 "org.bluez.$1" "$2"
}
[ "$(property Adapter1 Address)" = "s \"$1\"" ]
[ "$(property Adapter1 Powered)" = 'b true' ]
[ "$(property Adapter1 Discovering)" = 'b false' ]
[ "$(property LEAdvertisingManager1 ActiveInstances)" = 'y 0' ]
connections=$(hcitool -i hci0 con)
[ "$connections" = 'Connections:' ]
stats=$(hciconfig hci0)
# hciconfig can print the kernel's uint32 counter as a signed integer.
case "$stats" in
    *"RX bytes:$2 "*|*"RX bytes:$3 "*) ;;
    *) exit 1 ;;
esac

# Atomic, once per boot even across Agent restarts. A failed HCI Reset
# cannot restart the UART. Only detach the verified Bluetooth serial child.
mkdir /run/wendy-ble-recovery
restore() {
    if [ ! -L "$device/driver" ]; then
        printf serial0-0 > "$driver/bind"
    fi
}
trap restore EXIT
trap 'exit 1' TERM INT
hciconfig hci0 down
[ "$(readlink -f "$hci/device")" = "$(readlink -f "$device")" ]
[ "$(readlink -f "$device/driver")" = "$driver" ]
printf serial0-0 > "$driver/unbind"
restore
[ "$(readlink -f "$device/driver")" = "$driver" ]
trap - EXIT TERM INT

# A missing BlueZ object can otherwise end the carrier as "no hardware".
# Give the kernel and bluetoothd time to enumerate before the next retry.
for attempt in 1 2 3 4 5 6 7 8 9 10; do
    if [ "$(property Adapter1 Address)" = "s \"$1\"" ] &&
       property LEAdvertisingManager1 ActiveInstances >/dev/null; then
        exit 0
    fi
    sleep 1
done
exit 1
