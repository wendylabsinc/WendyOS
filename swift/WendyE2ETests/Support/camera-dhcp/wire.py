"""Read only Ethernet DHCP observations from tcpdump's bounded classic pcap."""
import ipaddress
import struct


def require(ok, reason):
    if not ok:
        raise ValueError(reason)


def address(data):
    return str(ipaddress.IPv4Address(data))


def packets(path):
    data = path.read_bytes()
    require(24 <= len(data) <= 2_000_000, "invalid DHCP capture size")
    endian = {b'\xd4\xc3\xb2\xa1': '<', b'\xa1\xb2\xc3\xd4': '>'}[data[:4]]
    require(struct.unpack_from(endian+'I', data, 20)[0] == 1, "expected Ethernet capture")
    result = []
    offset = 24
    while offset < len(data):
        captured, original = struct.unpack_from(endian+'II', data, offset+8)
        offset += 16
        frame = data[offset:offset+captured]
        require(0 < captured == original == len(frame), "truncated DHCP capture")
        offset += captured
        require(frame[12:14] == b'\x08\x00' and frame[23] == 17, "expected IPv4 UDP")
        udp = 14 + 4*(frame[14] & 15)
        src, dst, length = struct.unpack_from('!HHH', frame, udp)
        require((src,dst) in ((67,68),(68,67)), "unexpected DHCP ports")
        payload = frame[udp+8:udp+length]
        require(len(payload) == length-8 and payload[1:3] == b'\x01\x06'
                and payload[236:240] == bytes.fromhex("63825363"), "invalid BOOTP packet")
        options = {}
        cursor = 240
        while cursor < len(payload):
            tag = payload[cursor]
            cursor += 1
            if tag == 255:
                break
            if tag == 0:
                continue
            size = payload[cursor]
            cursor += 1
            value = payload[cursor:cursor+size]
            require(len(value) == size, "short DHCP option")
            options[tag] = value
            cursor += size
        kind, = options[53]
        require(payload[0] == (1 if src == 68 else 2), "wrong BOOTP direction")
        result.append(dict(kind=kind, xid=payload[4:8].hex(), mac=payload[28:34].hex(':'),
                           source=frame[6:12].hex(':'), ip=address(payload[16:20]),
                           server=address(options[54]) if 54 in options else None,
                           requested=address(options[50]) if 50 in options else None))
    return result


def dora(rows, mac, ip, server, source):
    for discover in rows:
        if (discover['kind'],discover['mac'],discover['source']) != (1,mac,mac):
            continue
        expected = [(2,source,ip,server,None),(3,mac,'0.0.0.0',server,ip),(5,source,ip,server,None)]
        for packet in rows[rows.index(discover)+1:]:
            if (packet['mac'],packet['xid']) != (mac,discover['xid']):
                continue
            if tuple(packet[k] for k in ('kind','source','ip','server','requested')) == expected[0]:
                expected.pop(0)
                if not expected:
                    return discover['xid']
    raise ValueError(f"no matching ordered DISCOVER/OFFER/REQUEST/ACK for {mac} {ip} {server}")
