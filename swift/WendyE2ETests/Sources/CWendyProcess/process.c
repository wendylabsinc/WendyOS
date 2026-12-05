#include "CWendyProcess.h"
#include <errno.h>
#include <signal.h>
#include <sys/wait.h>
#include <unistd.h>
#ifdef __linux__
#include <sys/prctl.h>
#endif

int wendy_prepare_supervisor(void) {
#ifdef __linux__
    // Only this command's supervisor adopts orphaned grandchildren.
    return prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0);
#else
    return 0;
#endif
}

int wendy_leader_exited(pid_t pid) {
    // WNOWAIT pins the group ID until the supervisor has signalled it.
    siginfo_t info = {0};
    int rc;
    do { rc = waitid(P_PID, (id_t)pid, &info, WEXITED | WNOWAIT | WNOHANG); }
    while (rc < 0 && errno == EINTR);
    return rc == 0 ? (info.si_pid == pid) : -1;
}

int wendy_exit_code(int status) { return WIFEXITED(status) ? WEXITSTATUS(status) : -1; }
int wendy_exit_signal(int status) { return WIFSIGNALED(status) ? WTERMSIG(status) : 0; }
