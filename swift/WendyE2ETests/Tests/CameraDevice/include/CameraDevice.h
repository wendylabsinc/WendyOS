#ifndef WENDY_CAMERA_DEVICE_H
#define WENDY_CAMERA_DEVICE_H
#include <stdint.h>
#ifdef __linux__
#include <sys/sysmacros.h>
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
