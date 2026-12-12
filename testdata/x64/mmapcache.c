// File contents seen through mmap must follow write(2), truncation and
// replacement of the file. Usage: mmapcache [DIR]   (default /tmp)
#define _GNU_SOURCE
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/wait.h>
#include <unistd.h>

static int failed;
static char path[256];

static void check(const char *what, const char *got, const char *want, size_t n) {
    int ok = !memcmp(got, want, n);
    printf("%s %s", ok ? "ok  " : "FAIL", what);
    if (!ok) { printf(" (got \"%.*s\", want \"%.*s\")", (int)n, got, (int)n, want); failed = 1; }
    printf("\n");
}

static char *map(int prot, int flags) {
    int fd = open(path, O_RDONLY);
    char *m = mmap(0, 8192, prot, flags, fd, 0);
    if (fd < 0 || m == MAP_FAILED) { perror("map"); exit(1); }
    close(fd);
    return m;
}

static void put(int flags, const char *s, off_t off) {
    int fd = open(path, O_CREAT | O_RDWR | flags, 0755);
    if (fd < 0 || pwrite(fd, s, strlen(s), off) != (ssize_t)strlen(s)) { perror("put"); exit(1); }
    close(fd);
}

static void expect(const char *what, const char *want, size_t n) {
    char *m = map(PROT_READ, MAP_PRIVATE);
    check(what, m, want, n);
    munmap(m, 8192);
}

int main(int argc, char **argv) {
    snprintf(path, sizeof path, "%s/mmapcache.tmp", argc > 1 ? argv[1] : "/tmp");
    unlink(path);
    put(0, "old content", 0);
    expect("first read", "old content", 12);
    put(0, "new", 0);
    expect("overwrite in place", "new content", 12);

    put(O_TRUNC, "abc", 0);
    expect("O_TRUNC and rewrite", "abc\0\0\0\0\0\0\0\0", 12);
    put(0, "abcdefgh", 0);
    expect("longer rewrite", "abcdefgh", 9);
    if (truncate(path, 2)) perror("truncate");
    expect("truncate", "ab\0\0\0\0\0\0", 8);
    if (truncate(path, 8)) perror("truncate");
    expect("extend after truncate", "ab\0\0\0\0\0\0", 8);

    // A mapping created before the write faults its page in afterwards.
    char *early = map(PROT_READ, MAP_PRIVATE);
    put(0, "late", 0);
    check("first touch after write", early, "late", 4);
    expect("new mapping after that", "late", 4);
    munmap(early, 8192);

    // Stores through a shared mapping.
    int fd = open(path, O_RDWR);
    char *s = mmap(0, 4096, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
    memcpy(s, "SHARED", 6);
    expect("store through MAP_SHARED", "SHARED", 6);
    memcpy(s, "AGAIN!", 6);
    expect("second store", "AGAIN!", 6);
    if (ftruncate(fd, 2) || ftruncate(fd, 8)) perror("ftruncate");
    check("shared mapping after truncate", s, "AG\0\0\0\0\0\0", 8);
    expect("private mapping after truncate", "AG\0\0\0\0\0\0", 8);
    char b[8] = {1, 1, 1, 1, 1, 1, 1, 1};
    if (pread(fd, b, 8, 0) != 8) perror("pread");
    check("read after truncate", b, "AG\0\0\0\0\0\0", 8);
    munmap(s, 4096);
    close(fd);
    unlink(path);

    // Executing a file that was overwritten in place.
    put(O_TRUNC, "#!/bin/sh\nexit 1\n", 0);
    if (WEXITSTATUS(system(path)) != 1) { printf("FAIL script 1\n"); failed = 1; }
    for (int i = 0; argc > 3 && i < 2; i++) { // argv[2], argv[3]: two programs
        char cmd[600];
        snprintf(cmd, sizeof cmd, "cat %s > %s && %s", argv[2 + i], path, path);
        int st = WEXITSTATUS(system(cmd));
        printf("%s program %d after overwrite (exit %d)\n", st == 10 + i ? "ok  " : "FAIL", i, st);
        if (st != 10 + i) failed = 1;
    }
    unlink(path);
    printf(failed ? "FAILED\n" : "all ok\n");
    return failed;
}
