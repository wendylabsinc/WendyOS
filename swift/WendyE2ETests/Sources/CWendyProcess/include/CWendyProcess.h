#pragma once
#include <sys/types.h>

// All operations are called in the dedicated, single-command supervisor.
int wendy_prepare_supervisor(void);
int wendy_leader_exited(pid_t pid);
// Only after observing the direct leader with WNOWAIT, before reaping/signalling.
// 0: leader only, 1: original-group descendant remains, -1: indeterminate.
int wendy_group_descendants(pid_t leader);
int wendy_exit_code(int status);
int wendy_exit_signal(int status);
