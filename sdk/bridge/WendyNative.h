#ifndef WENDY_CAMERA_NATIVE_H
#define WENDY_CAMERA_NATIVE_H

#include <stddef.h>
#include <stdint.h>

// The caller owns every non-null pointer returned by this API and releases
// it with free(). JSON is used only for control messages.
char *WendyCameraCall(char *request);

typedef struct {
    void *data;
    size_t length;
    char *failure;
} WendyCameraChunk;

// A successful read yields length bytes of binary video (possibly empty).
// On failure, only failure is populated, with a null-terminated error code.
WendyCameraChunk WendyCameraNext(int64_t handle);

#endif
