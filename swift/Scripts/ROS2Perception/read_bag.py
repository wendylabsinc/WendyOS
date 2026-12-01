"""Read the publicly downloaded Humble sqlite3 recording, independent of Wendy."""
import json
from pathlib import Path
import sys

def require(ok, message):
    if not ok:
        raise ValueError(message)


def exposure(frame):
    require(len(frame) == 320 * 240, "unexpected decoded grayscale plane")
    word = 0
    for row in range(4):
        for col in range(5):
            center = (60 * row + 30) * 320 + 64 * col + 32
            samples = frame[center-4:center+5]
            require(max(samples) < 85 or min(samples) > 165, "ambiguous exposure tile")
            word = (word << 1) | int(min(samples) > 165)
    require(word >> 18 == 2 and (word >> 16 & 3) < 3 and word & 65535, "invalid exposure marker")
    return word >> 16 & 3, word & 65535


def verify(directory, name, viewed):
    import rosbag2_py
    from rclpy.serialization import deserialize_message
    from sensor_msgs.msg import Image

    reader = rosbag2_py.SequentialReader()
    reader.open(rosbag2_py.StorageOptions(uri=directory, storage_id="sqlite3"),
                rosbag2_py.ConverterOptions("", ""))
    def messages():
        while reader.has_next():
            topic, payload, arrival = reader.read_next()
            yield topic, deserialize_message(payload, Image), arrival

    metadata = [(t.name, t.type, t.serialization_format) for t in reader.get_all_topics_and_types()]
    print(json.dumps(check_samples(name, viewed, metadata, messages())))


def check_samples(name, viewed, metadata, messages):
    topic = "/" + name + "/image_raw"
    require(metadata == [(topic, "sensor_msgs/msg/Image", "cdr")], "unexpected bag topics or encoding")
    seen, previous = [], (0, 0, 0)
    epoch = None
    for actual_topic, msg, arrival in messages:
        require(actual_topic == topic and msg.header.frame_id == name, "foreign sample")
        require((msg.width, msg.height, msg.step, msg.encoding, msg.is_bigendian)
                == (320, 240, 320, "mono8", 0), "bad Image geometry or encoding")
        plane = bytes(msg.data)
        phase, seq = exposure(plane)
        stamp = msg.header.stamp.sec * 10**9 + msg.header.stamp.nanosec
        origin = stamp - seq * 125_000_000
        if epoch is None:
            epoch = origin
        require(origin == epoch and origin > 0 and origin % 10**9 == 0, "bad source exposure clock")
        current = (arrival, stamp, seq)
        require(all(a > b for a, b in zip(current, previous)), "timestamps or exposure out of order")
        require(not seen or phase >= seen[-1][0], "phase regressed")
        # Validate every source pixel, independently of the publisher's encoder.
        bits = "10" + format(phase, "02b") + format(seq, "016b")
        rows = [b"".join(bytes([224 if b == "1" else 32])*64 for b in bits[i:i+5])
                for i in range(0, 20, 5)]
        require(plane == b"".join(row * 60 for row in rows), "corrupt image pixels")
        seen.append([phase, seq, stamp, arrival])
        previous = current
    require([p for p, s in viewed] == [0, 1, 2], "missing live phase")
    samples = {(p, s) for p, s, _, _ in seen}
    require(all(tuple(pair) in samples for pair in viewed), "viewed exposures missing from recording")
    return dict(topic=topic, samples=seen, viewed=viewed)


if __name__ == "__main__":
    verify(sys.argv[1], Path("/perception/identity").read_text().strip(), json.loads(sys.argv[2]))
