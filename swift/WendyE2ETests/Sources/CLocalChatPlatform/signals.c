#include "shim.h"
#ifdef __linux__
#include <signal.h>
static volatile sig_atomic_t requested;
static void request_stop(int number) { (void)number; requested = 1; }
int local_chat_holder_prepare(void) {
    requested = 0;
    if (signal(SIGTERM, request_stop) == SIG_ERR) return -1;
    if (signal(SIGINT, request_stop) == SIG_ERR) return -1;
    return 0;
}
int local_chat_holder_stopping(void) { return requested != 0; }
#endif
