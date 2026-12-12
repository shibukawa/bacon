// epoll semantics that nginx relies on: closing the last descriptor removes
// the file from the epoll set and really closes the socket.
#include <stdio.h>
#include <sys/epoll.h>
#include <sys/socket.h>
#include <unistd.h>
static int failed;
#define CHECK(n, c) do { int k = (c); printf("%-28s %s\n", n, k ? "ok" : "FAIL"); failed += !k; } while (0)
int main(void) {
  int ep = epoll_create1(0), s[2], d, n;
  struct epoll_event ev = { .events = EPOLLIN | EPOLLRDHUP, .data.u64 = 0x1122334455667788 }, out[4];
  socketpair(AF_UNIX, SOCK_STREAM, 0, s);
  epoll_ctl(ep, EPOLL_CTL_ADD, s[0], &ev);
  write(s[1], "x", 1);
  n = epoll_wait(ep, out, 4, 1000);
  CHECK("event delivered", n == 1 && out[0].data.u64 == ev.data.u64);
  d = dup(s[0]); close(s[0]);
  CHECK("dup keeps registration", epoll_wait(ep, out, 4, 0) == 1);
  close(d);
  CHECK("last close unregisters", epoll_wait(ep, out, 4, 100) == 0);
  char c;
  CHECK("peer sees close", read(s[1], &c, 1) <= 0);
  close(s[1]);
  // Two events at once use the packed 12-byte layout.
  int a[2], b[2]; pipe(a); pipe(b); write(a[1], "a", 1); write(b[1], "b", 1);
  ev.events = EPOLLIN; ev.data.u64 = 1ull << 40 | 1; epoll_ctl(ep, EPOLL_CTL_ADD, a[0], &ev);
  ev.data.u64 = 2ull << 40 | 2; epoll_ctl(ep, EPOLL_CTL_ADD, b[0], &ev);
  n = epoll_wait(ep, out, 4, 1000);
  CHECK("two events", n == 2 && (out[0].data.u64 ^ out[1].data.u64) == (3ull << 40 | 3));
  CHECK("ctl_del", !epoll_ctl(ep, EPOLL_CTL_DEL, a[0], 0) && epoll_wait(ep, out, 4, 0) == 1);
  printf("%d failed\n", failed);
  return failed != 0;
}
