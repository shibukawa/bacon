// AVX state checks for bacon: run inside a container, e.g.
//   bacon run --rm -v <repo>\testdata\x64:/t alpine sh -c "apk add gcc musl-dev && gcc -O2 -pthread /t/avx.c -o /tmp/a && /tmp/a"
// With BACON_VCPUS=2 the threads also take turns on the virtual processors.
#define _GNU_SOURCE
#include <cpuid.h>
#include <immintrin.h>
#include <pthread.h>
#include <signal.h>
#include <stdatomic.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/wait.h>
#include <ucontext.h>
#include <unistd.h>

static int failed;
#define CHECK(name, c) do { int ok_ = (c); printf("%-28s %s\n", name, ok_ ? "ok" : "FAIL"); fflush(stdout); if (!ok_) failed++; } while (0)
#define AVX2 __attribute__((target("avx2"), noinline))

static atomic_int signals, badframe, bad, stop;

// The handler uses all YMM registers, and checks the frame.
AVX2 static void onsig(int s, siginfo_t *si, void *u) {
  ucontext_t *uc = u;
  unsigned char *fp = (unsigned char *)uc->uc_mcontext.fpregs;
  uint32_t m1, ext, m2 = 0;
  memcpy(&m1, fp + 464, 4); memcpy(&ext, fp + 468, 4);
  if (m1 == 0x46505853) memcpy(&m2, fp + ext - 4, 4);
  if (!(uc->uc_flags & 1) || m2 != 0x46505845 || ((uintptr_t)fp & 63)) badframe++;
  __asm__ volatile("vpcmpeqd %%ymm0,%%ymm0,%%ymm0; vmovdqa %%ymm0,%%ymm1; vmovdqa %%ymm0,%%ymm2; vmovdqa %%ymm0,%%ymm7; vmovdqa %%ymm0,%%ymm15" ::: "xmm0", "xmm1", "xmm2", "xmm7", "xmm15");
  signals++;
}

// Keeps values in YMM registers for a while, optionally over a system call,
// and returns 1 if they changed.
AVX2 static int hold(uint64_t seed, int loops, int sys) {
  uint64_t in[4] = {seed, ~seed, seed * 3, seed * 5}, out[3][4];
  long nr = 24; // sched_yield
  __asm__ volatile(
      "vmovdqu %[in], %%ymm1; vpaddq %%ymm1, %%ymm1, %%ymm2; vmovdqa %%ymm1, %%ymm15\n"
      "1: test %[sys], %[sys]; jz 2f; mov %[nr], %%rax; syscall\n"
      "2: pause; dec %[n]; jnz 1b\n"
      "vmovdqu %%ymm1, %[o0]; vmovdqu %%ymm2, %[o1]; vmovdqu %%ymm15, %[o2]; vzeroupper"
      : [n] "+r"(loops), [o0] "=m"(out[0]), [o1] "=m"(out[1]), [o2] "=m"(out[2])
      : [in] "m"(in), [sys] "r"(sys), [nr] "r"(nr)
      : "rax", "rcx", "r11", "xmm1", "xmm2", "xmm15", "cc", "memory");
  for (int i = 0; i < 4; i++)
    if (out[0][i] != in[i] || out[1][i] != in[i] * 2 || out[2][i] != in[i]) return 1;
  return 0;
}

static void *worker(void *a) {
  uint64_t s = (uint64_t)(uintptr_t)a * 0x9E3779B97F4A7C15ull;
  for (int i = 0; i < 300; i++) bad += hold(s + i, 2000, i % 8 == 0);
  return 0;
}

static void *ticker(void *a) {
  pthread_t m = *(pthread_t *)a;
  while (!stop) { pthread_kill(m, SIGUSR1); usleep(200); }
  return 0;
}

// A child must start with its parent's YMM registers.
AVX2 static int fork_keeps(void) {
  uint64_t in[4] = {1, 2, 3, 4}, out[4];
  long r = 57; // fork
  __asm__ volatile("vmovdqu %[in], %%ymm9; syscall; vmovdqu %%ymm9, %[out]; vzeroupper"
                   : "+a"(r), [out] "=m"(out) : [in] "m"(in) : "rcx", "r11", "xmm9", "memory");
  int same = !memcmp(in, out, sizeof in);
  if (r == 0) _exit(same ? 0 : 1);
  int st;
  return same && waitpid(r, &st, 0) == r && st == 0;
}

int main(void) {
  unsigned a, b, c, d;
  __cpuid(1, a, b, c, d);
  int avx = !!(c & bit_AVX), osx = !!(c & bit_OSXSAVE);
  __cpuid_count(7, 0, a, b, c, d);
  printf("  cpuid: osxsave=%d avx=%d avx2=%d avx512f=%d\n", osx, avx, !!(b & bit_AVX2), !!(b & bit_AVX512F));
  CHECK("cpuid: avx needs osxsave", osx == avx && (avx || !(b & bit_AVX2)) && !(b & bit_AVX512F));
  if (!(b & bit_AVX2)) { puts("no AVX2 here"); return failed != 0; }

  struct sigaction sa = { .sa_sigaction = onsig, .sa_flags = SA_SIGINFO };
  sigaction(SIGUSR1, &sa, 0);
  pthread_t self = pthread_self(), tk, th[8];
  pthread_create(&tk, 0, ticker, &self);
  for (int i = 0; i < 4000 || (signals < 100 && i < 100000); i++) bad += hold(i + 1, 2000, 0);
  stop = 1;
  pthread_join(tk, 0);
  printf("  (%d signals)\n", signals);
  CHECK("ymm across signals", !bad && signals > 10);
  CHECK("xsave signal frame", !badframe);

  bad = 0;
  for (long i = 0; i < 8; i++) pthread_create(&th[i], 0, worker, (void *)(i + 1));
  for (int i = 0; i < 8; i++) pthread_join(th[i], 0);
  CHECK("ymm in 8 threads", !bad);

  int ok = 1;
  for (int i = 0; i < 50; i++) ok &= fork_keeps();
  CHECK("ymm across fork x50", ok);
  printf("%d failed\n", failed);
  return failed != 0;
}
