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

// Status codes returned by WendySignerProvider callbacks.
#define WENDY_SIGNER_SUCCESS 0
#define WENDY_SIGNER_FAILED 1
#define WENDY_SIGNER_UNSUPPORTED 2
#define WENDY_SIGNER_LOCKED 3
#define WENDY_SIGNER_CANCELLED 4
#define WENDY_SIGNER_INVALIDATED 5

// Static callbacks for a hardware-backed ML-DSA-65 identity. They may run
// concurrently and outlive the account while a connected device is in use.
// Return one of the WENDY_SIGNER_* codes above. Unknown failures map to storage.
//
// create transfers a malloc-owned opaque reference (1 to 131072 bytes), never
// a private key. The bridge frees it even on failure. Other pointers are borrowed
// only for the call. Fill publicKey and signature in full. sign receives the
// original message (possibly empty) with no prehash or signature context.
typedef struct {
    int (*create)(void **reference, size_t *referenceLength, void *publicKey, size_t publicKeyLength);
    int (*restore)(const void *reference, size_t referenceLength, void *publicKey, size_t publicKeyLength);
    int (*sign)(const void *reference, size_t referenceLength, const void *message, size_t messageLength, void *signature, size_t signatureLength);
} WendySignerProvider;

// Like WendyCameraAccount, requiring a signer for new and restored identities.
// Pass an all-zero store for a memory-only account. A supplied store retains
// the same ownership rules as WendyCameraAccount.
char *WendyCameraOpaqueAccount(char *request, WendyCredentialStore store, WendySignerProvider provider);

typedef struct {
    void *data;
    size_t length;
    char *failure;
} WendyCameraChunk;

// A successful read yields length bytes of binary video (possibly empty).
// On failure, only failure is populated, with a null-terminated error code.
WendyCameraChunk WendyCameraNext(int64_t handle);

#endif
