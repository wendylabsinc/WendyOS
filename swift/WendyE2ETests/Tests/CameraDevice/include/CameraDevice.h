#ifndef WENDY_CAMERA_DEVICE_H
#define WENDY_CAMERA_DEVICE_H
#include <stdint.h>
#ifdef __linux__
#include <sys/sysmacros.h>
int wendy_write_phase(int fd, uint8_t byte);
static inline unsigned wendy_camera_major(uint64_t device) { return major(device); }
static inline unsigned wendy_camera_minor(uint64_t device) { return minor(device); }
#endif

// Open only the admitted virtual camera, comparing the original inode and device after open.
// On Linux this also checks the V4L2 driver, card, bus and exclusive capture/output capability.
int wendy_open_episode_camera(const char *label, uint64_t inode, uint64_t device, int output);
#endif
