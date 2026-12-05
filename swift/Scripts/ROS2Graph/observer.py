import json, os, sys, time
from pathlib import Path
import rclpy
rclpy.init()
node = rclpy.create_node(sys.argv[1])
while rclpy.ok():
    rclpy.spin_once(node, timeout_sec=0.2)
    names = sorted((ns.rstrip('/') + '/' + name) for name, ns in node.get_node_names_and_namespaces())
    Path('/tmp/graph.new').write_text(json.dumps([time.monotonic(), names]))
    os.replace('/tmp/graph.new', '/tmp/graph.json')
