#pragma once
#include <sys/types.h>
#include <stddef.h>
#include <stdint.h>

int wendy_terminal_cell_width(uint32_t scalar);

int wendy_live_openpty(int *master, int *slave, unsigned short rows, unsigned short columns);
// TIOCSWINSZ notifies the controlling terminal's foreground group (SIGWINCH).
int wendy_live_resize(int master, unsigned short rows, unsigned short columns);
int wendy_live_spawn(char *const argv[], int controlling_tty, pid_t *pid);
// Suppresses SIGPIPE only for this write and calling thread, preserving its mask.
ssize_t wendy_live_write(int fd, const void *bytes, size_t count);
