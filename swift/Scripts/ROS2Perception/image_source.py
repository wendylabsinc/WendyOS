"""A Humble camera on the private device bus. Each frame identifies its exposure."""
from pathlib import Path

WIDTH, HEIGHT = 320, 240

def pixels(phase, sequence):
    # Twenty tiles, four rows of five: a light/dark sync pair, two phase bits,
    # and a 16-bit exposure number. Large tiles survive MJPEG/H.264 encoding.
    if phase not in (0, 1, 2) or not 0 < sequence < 65536:
        raise ValueError((phase, sequence))
    bits = (2 << 18) | (phase << 16) | sequence
    rows = []
    for y in range(4):
        row = b"".join(bytes([224 if bits & (1 << (19 - 5*y - x)) else 32]) * 64
                       for x in range(5))
        rows.append(row * 60)
    return b"".join(rows)


def main():
    import rclpy
    from sensor_msgs.msg import Image
    from std_msgs.msg import UInt8

    name = Path("/perception/identity").read_text().strip()
    rclpy.init()
    camera = rclpy.create_node(name + "_source")
    topic = "/" + name + "/image_raw"
    writer = camera.create_publisher(Image, topic, 10)
    phase = sequence = 0
    epoch = camera.get_clock().now().nanoseconds // 10**9

    def change(message):
        nonlocal phase
        if message.data == phase + 1 and message.data <= 2:
            phase = message.data

    def expose():
        nonlocal sequence
        sequence += 1
        image = Image()
        # A camera clock starts at the current ROS second and exposes at 8 Hz.
        sec, nanos = divmod(sequence * 125_000_000, 10**9)
        image.header.stamp.sec = epoch + sec
        image.header.stamp.nanosec = nanos
        image.header.frame_id = name
        image.height, image.width, image.step = HEIGHT, WIDTH, WIDTH
        image.encoding = "mono8"
        image.data = pixels(phase, sequence)
        writer.publish(image)

    camera.create_subscription(UInt8, "/" + name + "/phase", change, 10)
    camera.create_timer(0.125, expose)
    rclpy.spin(camera)


if __name__ == "__main__":
    main()
