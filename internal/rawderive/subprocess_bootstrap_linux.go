//go:build linux && cgo && (amd64 || arm64)

package rawderive

/*
#define _GNU_SOURCE
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <sys/syscall.h>
#include <unistd.h>

// Older Linux kernel headers (< 5.9, e.g. 4.19 / glibc 2.17) predate close_range.
// Syscall number 436 is the canonical Linux ABI value on both x86_64 and arm64.
#ifndef SYS_close_range
#if defined(__x86_64__) || defined(__aarch64__)
#define SYS_close_range 436
#endif
#endif

// Fallback for Linux kernels < 5.9 where close_range returns ENOSYS: enumerate
// /proc/self/fd when available, otherwise sweep up to RLIMIT_NOFILE.
static int raw_parser_close_fds_fallback(void) {
    DIR *dir = opendir("/proc/self/fd");
    if (dir != NULL) {
        int dir_fd = dirfd(dir);
        struct dirent *ent;
        while ((ent = readdir(dir)) != NULL) {
            if (ent->d_name[0] < '0' || ent->d_name[0] > '9') continue;
            char *end = NULL;
            long fd = strtol(ent->d_name, &end, 10);
            if (end == ent->d_name || *end != '\0') continue;
            if (fd >= 3 && fd != dir_fd && fd <= INT_MAX) {
                (void)close((int)fd);
            }
        }
        closedir(dir);
        return 0;
    }
    struct rlimit rl;
    long max_fd = 4096;
    if (getrlimit(RLIMIT_NOFILE, &rl) == 0 && rl.rlim_cur > 3) {
        max_fd = rl.rlim_cur > 65536 ? 65536 : (long)rl.rlim_cur;
    }
    for (long fd = 3; fd < max_fd; fd++) {
        (void)close((int)fd);
    }
    return 0;
}

// Run before Go initializes its own poll descriptors. Plain exec preserves
// deliberately non-CLOEXEC descriptors; closing later would also close Go's.
static int raw_parser_fds_closed = 0;
static int raw_parser_fd_bootstrap_completed(void) { return raw_parser_fds_closed; }

__attribute__((constructor)) static void raw_parser_close_inherited_fds(void) {
    const char *mode = getenv("AGENTSVIEW_RAW_PARSER_CHILD");
    if (mode == NULL || strcmp(mode, "1") != 0) return;
    if (syscall(SYS_close_range, 3U, UINT_MAX, 0U) != 0) {
        if (errno != ENOSYS || raw_parser_close_fds_fallback() != 0) _exit(78);
    }
    raw_parser_fds_closed = 1;
}
*/
import "C"

const parserFDBootstrapAvailable = true

func parserFDBootstrapCompleted() bool { return C.raw_parser_fd_bootstrap_completed() == 1 }
