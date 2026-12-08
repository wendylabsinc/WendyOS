#pragma once
#include <sys/types.h>

// All operations are called in the dedicated, single-command supervisor.
int wendy_prepare_supervisor(void);
int wendy_leader_exited(pid_t pid);
int wendy_exit_code(int status);
int wendy_exit_signal(int status);
