import socket
import threading
import time
import pytest
from pymavlink.dialects.v20 import common as mav
from air_ground.flight import FlightClient


def test_repeated_out_of_order_or_invalid_wire_pose_cannot_renew_lease():
    server=socket.socket(socket.AF_INET,socket.SOCK_DGRAM)
    server.bind(('127.0.0.1',0))
    client=FlightClient(server.getsockname()[1],threading.Event(),lambda:None)
    encoder=mav.MAVLink(None,srcSystem=1,srcComponent=1)
    def send(stamp,x=1.):
        packet=encoder.local_position_ned_encode(stamp,x,2.,-.3,0.,0.,0.).pack(encoder)
        server.sendto(packet,client.socket.getsockname())
        for _ in range(3):
            client.pump()
    try:
        send(1000)
        assert client.position().tolist()==pytest.approx([2.,1.,.3])
        client.measured=(client.measured[0],time.monotonic()-1.)
        for stamp,x in ((1000,9.),(999,9.),(1001,float('nan'))):
            send(stamp,x)
            with pytest.raises(RuntimeError,match='stale'):client.position()
        send(1001,3.)
        assert client.position().tolist()==pytest.approx([2.,3.,.3])
        client.measured_boot_ms=2**32-2
        send(1,4.)
        assert client.position().tolist()==pytest.approx([2.,4.,.3])
    finally:
        client.close();server.close()
