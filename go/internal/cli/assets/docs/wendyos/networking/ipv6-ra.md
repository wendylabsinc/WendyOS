# IPv6 Router Advertisements (radvd)

> **Note:** The WendyOS images do not install `radvd`. This page describes the recipe for builds that add it.

A build with `radvd` (Router Advertisement Daemon) runs it on `usb0` to signal IPv6 availability on the USB NCM interface. No DHCPv6 server is used.

## What radvd Does Here

Hosts self-assign a link-local address on any interface as soon as it comes up (RFC 4862 §5.3) — no Router Advertisement is required for that. On builds that include it, `radvd` sends periodic RAs with `AdvDefaultLifetime 0` (the device is not a default router) to signal to the host that IPv6 is active on the NCM interface. This ensures platforms that delay IPv6 processing until an RA is received (notably macOS) bring up their `fe80::` address promptly. The `fe80::/64` prefix entry in the config with `AdvAutonomous on` is a no-op for SLAAC — RFC 4862 §5.5.3 excludes link-local prefixes from prefix information processing — but is kept for compatibility with strict radvd configurations.

## Configuration

File: `/etc/radvd.conf` (source: `recipes-connectivity/radvd/files/radvd.conf`)

```
interface usb0 {
    AdvSendAdvert on;

    MinRtrAdvInterval 3;
    MaxRtrAdvInterval 10;

    AdvDefaultPreference low;

    # Do not advertise as default router
    AdvDefaultLifetime 0;

    # SLAAC, not DHCPv6
    AdvManagedFlag off;
    AdvOtherConfigFlag off;

    prefix fe80::/64 {
        AdvOnLink on;
        AdvAutonomous on;
        AdvRouterAddr on;
    };
};
```

Key settings explained:

| Setting | Value | Reason |
|---|---|---|
| `AdvSendAdvert on` | — | Enable RA sending |
| `MinRtrAdvInterval` | 3 s | Frequent RAs for fast host configuration after cable insert |
| `MaxRtrAdvInterval` | 10 s | Upper bound; low to keep the host synchronized |
| `AdvDefaultLifetime` | 0 | The device is not an IPv6 default router |
| `AdvDefaultPreference` | low | Deprioritise in multi-router environments (e.g. macOS ICS) |
| `AdvManagedFlag off` | — | SLAAC, no DHCPv6 |
| `AdvOtherConfigFlag off` | — | No stateless DHCPv6 for DNS etc. |
| prefix `fe80::/64` | `AdvAutonomous on` | No-op for SLAAC (link-local prefixes are excluded by RFC 4862 §5.5.3); kept for radvd config compatibility |

## systemd Service

If the package has no service unit, `radvd_%.bbappend` supplies this `radvd.service`:

```ini
[Unit]
Description=IPv6 Router Advertisement Daemon
After=network-online.target wendyos-usbgadget-prepare.service
Wants=network-online.target
Requires=wendyos-usbgadget-prepare.service

[Service]
Type=forking
ExecStartPre=/bin/sh -c 'test -e /sys/class/net/usb0 || sleep 2'
ExecStart=/usr/sbin/radvd -C /etc/radvd.conf
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
```

The `ExecStartPre` guard waits up to 2 additional seconds if `usb0` does not yet exist; radvd may still fail if the interface is absent after that window. The recipe enables the service.

The Yocto recipe adds `kernel-module-ipv6` as a runtime dependency to ensure the IPv6 kernel module is available.

## Kernel IPv6 Forwarding

When the agent enables IPv6 forwarding for mesh networking or Internet sharing, it installs a firewall rule that drops other forwarded IPv6 traffic. This works independently of `radvd`.

## Verifying IPv6

```bash
# On the device — check usb0 link-local address
ip -6 addr show usb0

# Only on builds that include radvd
systemctl status radvd

# On the host — check that a link-local address appeared on the NCM interface
ip -6 addr show enxXXXXXXXXXXXX

# Ping the device from the host using link-local (zone ID required)
ping6 fe80::xxxx:xxxx:xxxx:xxxx%enxXXXXXXXXXXXX

# Ping the host from the device
ping6 fe80::xxxx:xxxx:xxxx:xxxx%usb0
```

## Relationship to mDNS

Avahi uses both IPv4 and IPv6 (`use-ipv4=yes`, `use-ipv6=yes`). Once the host has a link-local address on the NCM interface (self-assigned when the interface comes up), Avahi on the device can resolve the device hostname via its `fe80::` address as well as its IPv4 address. This provides a fallback if DHCP has not yet completed.
