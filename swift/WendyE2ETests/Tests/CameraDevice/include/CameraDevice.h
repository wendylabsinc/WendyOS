#ifndef WENDY_CAMERA_DEVICE_H
#define WENDY_CAMERA_DEVICE_H
#include <stdint.h>
#ifdef __linux__
#include <sys/sysmacros.h>
#include <sys/ioctl.h>
/* v4l2loopback 0.15.4 control ABI. Swift owns the request layout and checks the response. */
static inline int wendy_loopback_version(int fd, uint32_t *version) {
    return ioctl(fd, _IOR(0x7e, 0, uint32_t), version);
}
static inline int wendy_loopback_query(int fd, uint8_t bytes[72]) {
    return ioctl(fd, _IOWR(0x7e, 3, uint8_t[72]), bytes);
}
/* REMOVE takes the video number by value. EBUSY must reach the caller. */
static inline int wendy_loopback_remove(int fd, uint32_t number) {
    return ioctl(fd, _IOW(0x7e, 2, uint32_t), (unsigned long)number);
}
struct wendy_camera_pixels { uint32_t width, height, fourcc, field, stride, size; };
int wendy_open_camera_flags(const char *label, uint64_t inode, uint64_t device, int flags);
int wendy_camera_format(int fd, uint32_t index, uint32_t *fourcc);
int wendy_camera_size(int fd, uint32_t fourcc, uint32_t *kind, uint32_t *width, uint32_t *height);
int wendy_camera_h264_probe(int fd, struct wendy_camera_pixels *result);
static inline unsigned wendy_camera_major(uint64_t device) { return major(device); }
static inline unsigned wendy_camera_minor(uint64_t device) { return minor(device); }
#endif

// Open only the admitted virtual camera, comparing the original inode and device after open.
// On Linux this also checks the V4L2 driver, card, bus and exclusive capture/output capability.
int wendy_open_episode_camera(const char *label, uint64_t inode, uint64_t device, int output);
#endif
