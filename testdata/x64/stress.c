// x86-64 checks for bacon: run inside a container, e.g.
//   bacon run --rm -v <repo>\testdata\x64:/t alpine sh -c "apk add gcc musl-dev && gcc -O2 -pthread /t/stress.c -o /tmp/s && /tmp/s"
#define _GNU_SOURCE
#include <cpuid.h>
#include <errno.h>
#include <math.h>
#include <pthread.h>
#include <setjmp.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/wait.h>
#include <ucontext.h>
#include <unistd.h>

static int failed;
#define CHECK(name, c) do { int ok_ = (c); printf("%-28s %s\n", name, ok_ ? "ok" : "FAIL"); fflush(stdout); if (!ok_) failed++; } while (0)

static sigjmp_buf jb;
static volatile sig_atomic_t got_sig, got_code, on_alt;
static volatile uintptr_t got_addr;
static volatile long got_trapno, got_err;
static char alt[65536];
static void onfault(int s, siginfo_t *si, void *u) {
  ucontext_t *uc = u;
  char c;
  got_sig = s; got_code = si->si_code; got_addr = (uintptr_t)si->si_addr;
  got_trapno = uc->uc_mcontext.gregs[REG_TRAPNO];
  got_err = uc->uc_mcontext.gregs[REG_ERR];
  on_alt = &c >= alt && &c < alt + sizeof alt;
  siglongjmp(jb, 1);
}

// --- TLB shootdown: readers hit a page that another thread keeps replacing.
static _Atomic(uint32_t *) page;
static atomic_int stop, stale;
static void *reader(void *a) {
  while (!stop) { uint32_t v = *atomic_load(&page); if (v == 0xDEAD) stale++; }
  return 0;
}
static int iters = 3000;
static void tlb_remap(void) {
  uint32_t *p = mmap(0, 4096, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
  *p = 1; page = p;
  pthread_t th[4];
  for (int i = 0; i < 4; i++) pthread_create(&th[i], 0, reader, 0);
  int bad = 0;
  for (int i = 0; i < iters; i++) {
    // Atomically replace the mapping; the old frame is freed and reused.
    if (mmap(p, 4096, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_FIXED, -1, 0) != p) bad++;
    uint32_t *q = mmap(0, 4096, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    *q = 0xDEAD; // likely lands in the freed frame
    munmap(q, 4096);
  }
  stop = 1;
  for (int i = 0; i < 4; i++) pthread_join(th[i], 0);
  CHECK("tlb: mmap over live page", !bad && !stale);
}

// --- malloc/free + locks from many threads.
static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
static long counter;
static atomic_int corrupt;
static void *churn(void *a) {
  unsigned s = (unsigned)(uintptr_t)a;
  for (int i = 0; i < iters; i++) {
    size_t n = rand_r(&s) % 300000 + 16; unsigned char *b = malloc(n);
    b[0] = b[n - 1] = (unsigned char)i; b[n / 2] = 7;
    if (b[0] != (unsigned char)i || b[n - 1] != (unsigned char)i) corrupt++;
    free(b);
    pthread_mutex_lock(&mu); counter++; pthread_mutex_unlock(&mu);
  }
  return 0;
}

// --- registers across asynchronous signals.
static atomic_int ticks;
static void ontick(int s) { volatile double d = 1.5; d *= ticks; ticks++; }
static atomic_int stop2;
static void *ticker(void *a) { pthread_t m = *(pthread_t *)a; while (!stop2) { pthread_kill(m, SIGUSR1); usleep(200); } return 0; }

int main(int argc, char **argv) {
  if (argc > 1) iters = atoi(argv[1]);
  stack_t ss = { .ss_sp = alt, .ss_size = sizeof alt };
  sigaltstack(&ss, 0);
  struct sigaction sa = { .sa_sigaction = onfault, .sa_flags = SA_SIGINFO | SA_ONSTACK | SA_NODEFER };
  int sigs[] = { SIGSEGV, SIGFPE, SIGILL, SIGTRAP, SIGBUS };
  for (int i = 0; i < 5; i++) sigaction(sigs[i], &sa, 0);

  if (!sigsetjmp(jb, 1)) { *(volatile int *)0x1234 = 1; }
  CHECK("segv: maperr, addr", got_sig == SIGSEGV && got_code == SEGV_MAPERR && got_addr == 0x1234);
  CHECK("segv: altstack", on_alt);
  CHECK("segv: trapno/err", got_trapno == 14 && (got_err & 6) == 6);
  char *ro = mmap(0, 4096, PROT_READ, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
  if (!sigsetjmp(jb, 1)) { *(volatile char *)ro = 1; }
  CHECK("segv: accerr", got_sig == SIGSEGV && got_code == SEGV_ACCERR && got_addr == (uintptr_t)ro);
  got_sig = 0;
  if (!sigsetjmp(jb, 1)) { *(volatile int *)0x8000000000000000ull = 1; }
  CHECK("segv: non-canonical", got_sig == SIGSEGV && got_code == SI_KERNEL);
  got_sig = 0;
  if (!sigsetjmp(jb, 1)) { int r; __asm__ volatile("xor %%edx,%%edx; mov $1,%%eax; xor %%ecx,%%ecx; idiv %%ecx" : "=a"(r)::"ecx", "edx"); }
  CHECK("fpe: integer divide", got_sig == SIGFPE && got_code == FPE_INTDIV);
  got_sig = 0;
  if (!sigsetjmp(jb, 1)) { __asm__ volatile("ud2"); }
  CHECK("ill: ud2", got_sig == SIGILL);
  got_sig = 0;
  if (!sigsetjmp(jb, 1)) { __asm__ volatile("int3"); }
  CHECK("trap: int3", got_sig == SIGTRAP);

  long r; unsigned long rcx, r11;
  __asm__ volatile("syscall" : "=a"(r), "=c"(rcx), "=r"(r11) : "a"(39L) : "r11", "memory");
  CHECK("syscall returns pid", r == getpid());

  tlb_remap();

  pthread_t th[8];
  for (long i = 0; i < 8; i++) pthread_create(&th[i], 0, churn, (void *)(i + 1));
  for (int i = 0; i < 8; i++) pthread_join(th[i], 0);
  CHECK("malloc/mutex 8 threads", counter == 8L * iters && !corrupt);

  signal(SIGUSR1, ontick);
  pthread_t self = pthread_self(), tk;
  pthread_create(&tk, 0, ticker, &self);
  int badfp = 0;
  long double x87 = 1.0L / 3.0L;
  for (int i = 0; i < 300 || (ticks <= 100 && i < 20000); i++) {
    double s = 0; long double l = 0;
    for (int j = 1; j < 20000; j++) { s += 1.0 / j; l += x87; }
    static double ref; static long double lref;
    if (!i) { ref = s; lref = l; } else if (s != ref || l != lref) badfp++;
  }
  stop2 = 1; pthread_join(tk, 0);
  printf("  (%d signals, %d corrupted results)\n", ticks, badfp);
  CHECK("sse/x87 across signals", !badfp && ticks > 10);

  int bad = 0;
  for (int i = 0; i < 200; i++) { pid_t p = fork(); if (!p) _exit(i & 127); int st; if (waitpid(p, &st, 0) != p || WEXITSTATUS(st) != (i & 127)) bad++; }
  CHECK("fork/wait x200", !bad);

  unsigned a, b, c, d;
  __cpuid(1, a, b, c, d);
  printf("  cpuid: osxsave=%d avx=%d sse4.2=%d\n", !!(c & bit_OSXSAVE), !!(c & bit_AVX), !!(c & bit_SSE4_2));
  CHECK("cpuid: avx needs osxsave", !(c & bit_AVX) || (c & bit_OSXSAVE));
  printf("%d failed\n", failed);
  return failed != 0;
}
