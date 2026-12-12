# Fast DDS publisher replacement regression

This test retains one Wendy RTPS participant while a real ROS 2
publisher process is replaced. It receives four raw image topics, unsubscribes
the old writers, and requires two samples from each of eight replacement raw
and RGB image topics. Each phase allows 45 seconds for discovery and delivery.
The ROS interoperability job runs this fixture via
`.github/scripts/test-rtps-publisher-ros2.sh`. Normal `go test ./...` does not start ROS.

To run the same setup locally, execute the ROS interoperability script from
the repository root with Go and Docker installed:

```sh
.github/scripts/test-rtps-publisher-ros2.sh
```

It builds the fixture for the container architecture and runs it with Fast DDS
on loopback inside the pinned ROS 2 Humble test image.

Before the subscription-history repair, the initial phase receives 4/4 topics
but replacement discovers 8/8 and receives 0/8. With the repair, both phases
receive every topic without recreating Wendy's participant.
