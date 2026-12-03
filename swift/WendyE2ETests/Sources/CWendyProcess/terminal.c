#ifdef __linux__
#define _GNU_SOURCE
#endif
#include "WendyLiveProcess.h"
#include <locale.h>
#include <wchar.h>

// Same thread-local UTF-8 width calculation as the Local Chat observer.
// Never change the test process's global locale.
int wendy_terminal_cell_width(uint32_t scalar) {
    locale_t utf8 = newlocale(LC_CTYPE_MASK, "C.UTF-8", (locale_t)0);
    if (!utf8) utf8 = newlocale(LC_CTYPE_MASK, "en_US.UTF-8", (locale_t)0);
    if (!utf8) return -2;
    locale_t previous = uselocale(utf8);
    int result = wcwidth((wchar_t)scalar);
    uselocale(previous);
    freelocale(utf8);
    return result;
}
