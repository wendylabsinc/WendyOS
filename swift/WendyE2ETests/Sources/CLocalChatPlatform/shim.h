#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include <errno.h>
#include <locale.h>
#include <stdint.h>
#include <wchar.h>
#include <zlib.h>

/* Thin libc bindings; fixture policy and orchestration remain in Swift. */
static inline int local_chat_cell_width(uint32_t scalar) {
    locale_t utf8 = newlocale(LC_CTYPE_MASK, "C.UTF-8", (locale_t)0);
    if (!utf8) utf8 = newlocale(LC_CTYPE_MASK, "en_US.UTF-8", (locale_t)0);
    if (!utf8) return -2;
    locale_t previous = uselocale(utf8);
    int result = wcwidth((wchar_t)scalar);
    uselocale(previous);
    freelocale(utf8);
    return result;
}

#ifdef __linux__
#include <sys/prctl.h>
#include <sys/mount.h>
#include <sys/resource.h>
#include <sys/syscall.h>
#include <unistd.h>

int local_chat_holder_prepare(void);
int local_chat_holder_stopping(void);

static inline int local_chat_prctl(int operation, unsigned long value) {
    return prctl(operation, value, 0, 0, 0);
}
static inline int local_chat_pidfd_open(pid_t pid) {
    return (int)syscall(SYS_pidfd_open, pid, 0);
}
static inline int local_chat_pidfd_signal(int descriptor, int signal) {
    return (int)syscall(SYS_pidfd_send_signal, descriptor, signal, (void *)0, 0);
}
static inline int local_chat_limit(int resource, unsigned long soft, unsigned long hard) {
    struct rlimit value = { (rlim_t)soft, (rlim_t)hard };
    return setrlimit(resource, &value);
}
enum {
    LOCAL_CHAT_RLIMIT_CORE = RLIMIT_CORE,
    LOCAL_CHAT_RLIMIT_NOFILE = RLIMIT_NOFILE,
    LOCAL_CHAT_RLIMIT_FSIZE = RLIMIT_FSIZE
};
#endif
