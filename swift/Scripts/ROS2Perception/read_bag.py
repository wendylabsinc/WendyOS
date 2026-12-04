"""Read the public download with Humble and return its independently decoded Image samples."""
import base64
import json
import sys

import rosbag2_py
from rclpy.serialization import deserialize_message
from sensor_msgs.msg import Image


def read(directory):
    reader = rosbag2_py.SequentialReader()
    reader.open(rosbag2_py.StorageOptions(uri=directory, storage_id="sqlite3"),
                rosbag2_py.ConverterOptions("", ""))
    topics = [[t.name, t.type, t.serialization_format] for t in reader.get_all_topics_and_types()]
    print(json.dumps({"topics": topics}))
    count = 0
    while reader.has_next():
        topic, payload, arrival = reader.read_next()
        msg = deserialize_message(payload, Image)
        print(json.dumps(dict(topic=topic, arrival=arrival, frameID=msg.header.frame_id,
                              seconds=msg.header.stamp.sec, nanoseconds=msg.header.stamp.nanosec,
                              width=msg.width, height=msg.height, step=msg.step,
                              encoding=msg.encoding, endian=msg.is_bigendian,
                              plane=base64.b64encode(bytes(msg.data)).decode("ascii"))))
        count += 1
    print(json.dumps({"count": count}))


if __name__ == "__main__":
    read(sys.argv[1])
