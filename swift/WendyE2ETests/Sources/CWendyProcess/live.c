#include "WendyLiveProcess.h"
#include <errno.h>
#include <fcntl.h>
#include <pthread.h>
#include <signal.h>
#include <spawn.h>
#include <sys/ioctl.h>
#include <sys/wait.h>
#include <termios.h>
#include <unistd.h>
#ifdef __APPLE__
#include <util.h>
#else
#include <pty.h>
#endif
extern char **environ;

int wendy_live_openpty(int *master, int *slave, unsigned short rows, unsigned short columns) {
    struct winsize size = { .ws_row = rows, .ws_col = columns };
    if (openpty(master, slave, NULL, NULL, &size) < 0) return errno;
    if (fcntl(*master, F_SETFD, FD_CLOEXEC) < 0 || fcntl(*slave, F_SETFD, FD_CLOEXEC) < 0) {
        int err = errno;
        close(*master); close(*slave);
        return err;
    }
    return 0;
}

int wendy_live_resize(int master, unsigned short rows, unsigned short columns) {
    if (!rows || !columns) return EINVAL;
    struct winsize size = { .ws_row = rows, .ws_col = columns };
    return ioctl(master, TIOCSWINSZ, &size) < 0 ? errno : 0;
}

int wendy_live_spawn(char *const argv[], int controlling_tty, pid_t *pid) {
    if (!controlling_tty) {
        posix_spawnattr_t attr;
        int err = posix_spawnattr_init(&attr);
        if (err) return err;
        sigset_t empty, defaults;
        sigemptyset(&empty); sigemptyset(&defaults);
        sigaddset(&defaults, SIGPIPE); sigaddset(&defaults, SIGINT);
        sigaddset(&defaults, SIGTERM); sigaddset(&defaults, SIGHUP);
        err = posix_spawnattr_setsigmask(&attr, &empty);
        if (!err) err = posix_spawnattr_setsigdefault(&attr, &defaults);
        if (!err) err = posix_spawnattr_setpgroup(&attr, 0);
        if (!err) err = posix_spawnattr_setflags(&attr,
            POSIX_SPAWN_SETPGROUP | POSIX_SPAWN_SETSIGDEF | POSIX_SPAWN_SETSIGMASK);
        if (!err) err = posix_spawn(pid, argv[0], NULL, &attr, argv, environ);
        posix_spawnattr_destroy(&attr);
        return err;
    }
    // The supervisor is dedicated to one child. No Swift code runs after fork.
    int failure[2];
    if (pipe(failure) < 0) return errno;
    if (fcntl(failure[1], F_SETFD, FD_CLOEXEC) < 0) {
        int err = errno; close(failure[0]); close(failure[1]); return err;
    }
    pid_t child = fork();
    if (child == 0) {
        close(failure[0]);
        int err = 0;
        sigset_t empty;
        sigemptyset(&empty);
        if (sigprocmask(SIG_SETMASK, &empty, NULL) < 0) err = errno;
        signal(SIGINT, SIG_DFL); signal(SIGTERM, SIG_DFL);
        signal(SIGPIPE, SIG_DFL); signal(SIGHUP, SIG_DFL);
        if (!err && setsid() < 0) err = errno;
        if (!err && ioctl(STDIN_FILENO, TIOCSCTTY, 0) < 0) err = errno;
        if (!err && tcsetpgrp(STDIN_FILENO, getpid()) < 0) err = errno;
        if (!err) { execve(argv[0], argv, environ); err = errno; }
        (void)write(failure[1], &err, sizeof(err));
        _exit(127);
    }
    int err = errno;
    close(failure[1]);
    if (child < 0) { close(failure[0]); return err; }
    int child_error = 0;
    ssize_t count;
    do { count = read(failure[0], &child_error, sizeof(child_error)); } while (count < 0 && errno == EINTR);
    err = errno;
    close(failure[0]);
    if (count != 0) {
        if (count < 0) kill(child, SIGKILL);
        int status;
        while (waitpid(child, &status, 0) < 0 && errno == EINTR) {}
        return count == sizeof(child_error) ? child_error : (count < 0 ? err : EIO);
    }
    *pid = child;
    return 0;
}

ssize_t wendy_live_write(int fd, const void *bytes, size_t count) {
#ifdef __APPLE__
    // Darwin's pipe SIGPIPE can be process-directed. Use its descriptor-local
    // suppression rather than changing the test process's signal disposition.
    if (fcntl(fd, F_SETNOSIGPIPE, 1) < 0) return -1;
    return write(fd, bytes, count);
#else
    sigset_t blocked, previous, pending;
    sigemptyset(&blocked); sigaddset(&blocked, SIGPIPE);
    int rc = pthread_sigmask(SIG_BLOCK, &blocked, &previous);
    if (rc) { errno = rc; return -1; }
    if (sigpending(&pending) < 0) {
        int err = errno; pthread_sigmask(SIG_SETMASK, &previous, NULL); errno = err; return -1;
    }
    int was_pending = sigismember(&pending, SIGPIPE);
    ssize_t written = write(fd, bytes, count);
    int err = errno;
    if (written < 0 && err == EPIPE && !was_pending &&
        sigpending(&pending) == 0 && sigismember(&pending, SIGPIPE)) {
        int ignored;
        (void)sigwait(&blocked, &ignored);
    }
    pthread_sigmask(SIG_SETMASK, &previous, NULL);
    errno = err;
    return written;
#endif
}
