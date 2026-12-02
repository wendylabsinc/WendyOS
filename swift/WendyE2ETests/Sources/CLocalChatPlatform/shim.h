#include <stdint.h>
#include <zlib.h>

/* Thin libc bindings; fixture policy and orchestration remain in Swift.
 * Feature-test macros stay in the C translation unit, outside Swift modules. */
int local_chat_cell_width(uint32_t scalar);

#ifdef __linux__
#include <sys/mount.h>
#include <sys/prctl.h>
int local_chat_holder_prepare(void);
int local_chat_holder_stopping(void);
int local_chat_prctl(int operation, unsigned long value);
int local_chat_pidfd_open(int pid);
int local_chat_pidfd_signal(int descriptor, int signal);
int local_chat_limit(int resource, unsigned long soft, unsigned long hard);
enum {
    LOCAL_CHAT_RLIMIT_CORE,
    LOCAL_CHAT_RLIMIT_NOFILE,
    LOCAL_CHAT_RLIMIT_FSIZE
};
#endif
