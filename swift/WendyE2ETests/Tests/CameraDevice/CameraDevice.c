#include "CameraDevice.h"
#include <errno.h>
#ifdef __linux__
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <time.h>
#include <linux/videodev2.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/stat.h>
#include <unistd.h>
#endif

int wendy_open_camera_flags(const char *label, uint64_t inode, uint64_t device, int flags) {
#ifdef __linux__
    int output = (flags & O_ACCMODE) == O_WRONLY;
    int fd = open("/dev/video63", flags | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0) return -1;
    struct stat s;
    struct v4l2_capability cap = {0};
    if (fstat(fd, &s) || ioctl(fd, VIDIOC_QUERYCAP, &cap)) goto fail;
    unsigned caps = cap.capabilities & V4L2_CAP_DEVICE_CAPS ? cap.device_caps : cap.capabilities;
    if (!S_ISCHR(s.st_mode) || s.st_ino != inode || s.st_rdev != device ||
        strncmp((char *)cap.driver, "v4l2 loopback", sizeof cap.driver) ||
        strncmp((char *)cap.card, label, sizeof cap.card) ||
        strncmp((char *)cap.bus_info, "platform:v4l2loopback-063", sizeof cap.bus_info) ||
        (caps & (V4L2_CAP_VIDEO_OUTPUT | V4L2_CAP_VIDEO_CAPTURE)) !=
            (output ? V4L2_CAP_VIDEO_OUTPUT : V4L2_CAP_VIDEO_CAPTURE)) {
        errno = ENODEV;
        goto fail;
    }
    if (output) {
        struct v4l2_format f = {.type = V4L2_BUF_TYPE_VIDEO_OUTPUT};
        f.fmt.pix = (struct v4l2_pix_format){.width = 320, .height = 240,
            .pixelformat = V4L2_PIX_FMT_YUYV, .field = V4L2_FIELD_NONE,
            .bytesperline = 640, .sizeimage = 153600};
        if (ioctl(fd, VIDIOC_S_FMT, &f)) goto fail;
        if (f.fmt.pix.width != 320 || f.fmt.pix.height != 240 ||
            f.fmt.pix.pixelformat != V4L2_PIX_FMT_YUYV || f.fmt.pix.field != V4L2_FIELD_NONE ||
            f.fmt.pix.bytesperline != 640 || f.fmt.pix.sizeimage != 153600) {
            errno = EINVAL;
            goto fail;
        }
    }
    return fd;
fail: {
    int saved = errno;
    close(fd);
    errno = saved;
    return -1;
}
#else
    errno = EINVAL;
    return -1;
#endif
}

#ifdef __linux__
int wendy_open_episode_camera(const char *label, uint64_t inode, uint64_t device, int output) {
    return wendy_open_camera_flags(label, inode, device, (output ? O_WRONLY : O_RDONLY) | O_NONBLOCK);
}

int wendy_camera_format(int fd, uint32_t index, uint32_t *fourcc) {
    struct v4l2_fmtdesc f = {.index = index, .type = V4L2_BUF_TYPE_VIDEO_CAPTURE};
    if (ioctl(fd, VIDIOC_ENUM_FMT, &f) < 0) return -1;
    *fourcc = f.pixelformat;
    return 0;
}

int wendy_camera_size(int fd, uint32_t fourcc, uint32_t *kind, uint32_t *width, uint32_t *height) {
    struct v4l2_frmsizeenum s = {.index = 0, .pixel_format = fourcc};
    if (ioctl(fd, VIDIOC_ENUM_FRAMESIZES, &s) < 0) return -1;
    *kind = s.type;
    *width = s.discrete.width;
    *height = s.discrete.height;
    return 0;
}

int wendy_camera_h264_probe(int fd, struct wendy_camera_pixels *result) {
    struct v4l2_format f = {.type = V4L2_BUF_TYPE_VIDEO_CAPTURE};
    f.fmt.pix = (struct v4l2_pix_format){.width = 320, .height = 240,
        .pixelformat = V4L2_PIX_FMT_H264, .field = V4L2_FIELD_NONE};
    if (ioctl(fd, VIDIOC_S_FMT, &f) < 0) return -1;
    const struct v4l2_pix_format *p = &f.fmt.pix;
    *result = (struct wendy_camera_pixels){p->width, p->height, p->pixelformat,
        p->field, p->bytesperline, p->sizeimage};
    return 0;
}
#endif
