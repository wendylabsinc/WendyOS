#ifdef __linux__
#define _GNU_SOURCE
#endif
#include "shim.h"
#include <errno.h>
#include <locale.h>
#include <wchar.h>

int local_chat_cell_width(uint32_t scalar) {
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
#include <signal.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/syscall.h>
#include <unistd.h>

static volatile sig_atomic_t requested;
static void request_stop(int number) { (void)number; requested = 1; }
int local_chat_holder_prepare(void) {
    requested = 0;
    if (signal(SIGTERM, request_stop) == SIG_ERR) return -1;
    if (signal(SIGINT, request_stop) == SIG_ERR) return -1;
    return 0;
}
int local_chat_holder_stopping(void) { return requested != 0; }
int local_chat_prctl(int operation, unsigned long value) { return prctl(operation, value, 0, 0, 0); }
int local_chat_pidfd_open(int pid) { return (int)syscall(SYS_pidfd_open, pid, 0); }
int local_chat_pidfd_signal(int descriptor, int signal) {
    return (int)syscall(SYS_pidfd_send_signal, descriptor, signal, (void *)0, 0);
}
int local_chat_limit(int resource, unsigned long soft, unsigned long hard) {
    int native;
    switch (resource) {
        case LOCAL_CHAT_RLIMIT_CORE: native = RLIMIT_CORE; break;
        case LOCAL_CHAT_RLIMIT_NOFILE: native = RLIMIT_NOFILE; break;
        case LOCAL_CHAT_RLIMIT_FSIZE: native = RLIMIT_FSIZE; break;
        default: errno = EINVAL; return -1;
    }
    struct rlimit value = { (rlim_t)soft, (rlim_t)hard };
    return setrlimit(native, &value);
}
#endif
