// More threads than virtual processors: blocked threads must lend theirs, and
// spinning threads must take turns.
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <sys/wait.h>
#include <unistd.h>
static int failed;
#define CHECK(n, c) do { int k = (c); printf("%-28s %s\n", n, k ? "ok" : "FAIL"); fflush(stdout); failed += !k; } while (0)
static pthread_mutex_t mu = PTHREAD_MUTEX_INITIALIZER;
static pthread_cond_t cv = PTHREAD_COND_INITIALIZER;
static int go_; static atomic_int up, spin_done, release_;
static void *sleeper(void *a) { pthread_mutex_lock(&mu); up++; while (!go_) pthread_cond_wait(&cv, &mu); pthread_mutex_unlock(&mu); return 0; }
static void *spinner(void *a) { volatile double d = 1.0 + (long)a; up++; while (!release_) d = d * 1.0000001; spin_done++; return d > 0 ? a : 0; }
int main(void) {
  pthread_t t[300]; int bad = 0;
  for (long i = 0; i < 300; i++) bad += pthread_create(&t[i], 0, sleeper, (void *)i) != 0;
  for (int i = 0; i < 200 && up < 300; i++) usleep(20000);
  CHECK("300 blocked threads", !bad && up == 300);
  pid_t p = fork(); if (!p) { execl("/bin/true", "true", (char *)0); _exit(9); }
  int st = -1; waitpid(p, &st, 0); CHECK("fork/exec meanwhile", st == 0);
  pthread_mutex_lock(&mu); go_ = 1; pthread_cond_broadcast(&cv); pthread_mutex_unlock(&mu);
  for (int i = 0; i < 300; i++) pthread_join(t[i], 0);
  CHECK("all woke up", 1);
  up = 0;
  for (long i = 0; i < 100; i++) pthread_create(&t[i], 0, spinner, (void *)i);
  for (int i = 0; i < 500 && up < 100; i++) usleep(20000);
  CHECK("100 spinning threads", up == 100);
  release_ = 1; int wrong = 0; void *r;
  for (long i = 0; i < 100; i++) { pthread_join(t[i], &r); wrong += r != (void *)i; }
  CHECK("registers kept", !wrong && spin_done == 100);
  printf("%d failed\n", failed); return failed != 0;
}
