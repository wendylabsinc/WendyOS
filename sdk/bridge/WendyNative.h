#ifndef WENDY_CAMERA_NATIVE_H
#define WENDY_CAMERA_NATIVE_H

#include <stddef.h>
#include <stdint.h>

// The caller owns every non-null pointer returned by this API and releases
// it with free(). JSON is used only for control messages.
char *WendyCameraCall(char *request);

// Reserve a one-shot control request before scheduling work. Cancel may be
// called concurrently, including before Run. Both Run and Cancel retire the ID.
// "begin" returns "url" and an opaque "attempt" string. Send that string
// with "complete" or "cancelLogin", including when discarding a late URL.
// Always close handles from replies discarded by the native caller.
int64_t WendyCameraStart(void);
char *WendyCameraRun(int64_t id, char *request);
void WendyCameraCancel(int64_t id);

// One protected slot per account and deployment. All callbacks return zero
// for success. load transfers a malloc-owned buffer, or NULL and length 0
// for a missing slot. save borrows the input until it returns. Persist changes
// synchronously. Callbacks may run on different threads and must not re-enter
// this account. release runs once after the last operation, even on failure.
typedef struct {
    void *context;
    int (*load)(void *context, void **data, size_t *length);
    int (*save)(void *context, const void *data, size_t length);
    int (*clear)(void *context);
    void (*release)(void *context);
} WendyCredentialStore;

// Create an account with the same JSON as the memory-only "account" request.
// Ownership of store.context passes to the bridge. Invoke the "restore" request
// on the returned account to resume the stored session.
char *WendyCameraAccount(char *request, WendyCredentialStore store);

typedef struct {
    void *data;
    size_t length;
    char *failure;
} WendyCameraChunk;

// A successful read yields length bytes of binary video (possibly empty).
// On failure, only failure is populated, with a null-terminated error code.
WendyCameraChunk WendyCameraNext(int64_t handle);

#endif
