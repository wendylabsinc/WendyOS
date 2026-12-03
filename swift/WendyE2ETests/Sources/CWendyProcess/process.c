#include "CWendyProcess.h"
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdlib.h>
#ifdef __APPLE__
#include <sys/sysctl.h>
#endif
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

int wendy_group_descendants(pid_t leader) {
    // The unreaped direct child pins both PID and original group ID throughout
    // this observation and the subsequent cleanup. Never count that leader.
    if (wendy_leader_exited(leader) != 1) return -1;
#ifdef __APPLE__
    int query[] = { CTL_KERN, KERN_PROC, KERN_PROC_PGRP, leader };
    size_t size = 0;
    if (sysctl(query, 4, NULL, &size, NULL, 0) < 0) return -1;
    if (!size) return 0;
    if (size > 1024 * 1024) { errno = EOVERFLOW; return -1; }
    struct kinfo_proc *members = malloc(size);
    if (!members) return -1;
    int result = -1;
    if (sysctl(query, 4, members, &size, NULL, 0) == 0 && size % sizeof(*members) == 0) {
        result = 0;
        for (size_t i = 0; i < size / sizeof(*members); i++) {
            if (members[i].kp_proc.p_pid != leader) { result = 1; break; }
        }
    }
    free(members);
    return result;
#else
    // After leader exit this dedicated Linux subreaper has adopted every
    // orphaned branch. Its children remain PID-pinned until our waitpid calls:
    // no unrelated /proc scan, PID reuse, or omission of a newly orphaned branch.
    // A branch outside the original group cannot prove that group empty here;
    // report indeterminate rather than making a clean-exit claim.
    int fd = open("/proc/thread-self/children", O_RDONLY | O_CLOEXEC);
    if (fd < 0) return -1;
    char children[65536];
    size_t used = 0;
    int complete = 0;
    while (used < sizeof(children) - 1) {
        ssize_t count = read(fd, children + used, sizeof(children) - 1 - used);
        if (count < 0 && errno == EINTR) continue;
        if (count < 0) break;
        if (!count) { complete = 1; break; }
        used += (size_t)count;
    }
    close(fd);
    if (!complete) return -1;
    children[used] = 0;
    int seen_leader = 0, indeterminate = 0;
    char *cursor = children;
    while (*cursor) {
        while (*cursor == ' ' || *cursor == '\n') cursor++;
        if (!*cursor) break;
        char *end;
        errno = 0;
        long child = strtol(cursor, &end, 10);
        if (cursor == end || errno || child <= 0 || child > INT_MAX) return -1;
        cursor = end;
        if ((pid_t)child == leader) { seen_leader = 1; continue; }
        pid_t group = getpgid((pid_t)child);
        if (group == leader) return 1;
        indeterminate = 1;
    }
    return seen_leader && !indeterminate ? 0 : -1;
#endif
}
