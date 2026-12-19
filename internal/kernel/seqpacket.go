package kernel

import (
	. "github.com/shibukawa/bacon/internal/linux"
)

// SOCK_SEQPACKET on AF_UNIX: a connection like SOCK_STREAM whose sends are
// records. A record goes to the peer's dgrams whole; a receive takes one
// record and drops what does not fit (MSG_TRUNC). End of file is an empty
// queue after the peer closed or shut down writing (rx.eof).

// sendRecord queues data as one record for peer.
func (t *Thread) sendRecord(s, peer *socket, data []byte, flags int, anc []*File, nonblock bool, dl deadline) (int, error) {
	if len(data) > sockBufSize {
		return 0, EMSGSIZE
	}
	ch := make(chan struct{}, 1)
	peer.q.Subscribe(ch)
	defer peer.q.Unsubscribe(ch)
	for {
		peer.mu.Lock()
		if peer.state == ssClosed || peer.shutRd {
			peer.mu.Unlock()
			if flags&MSG_NOSIGNAL == 0 {
				t.signalThread(SigInfo{Signo: SIGPIPE})
			}
			return 0, EPIPE
		}
		if peer.queuedSpace() >= len(data) || len(peer.dgrams) == 0 {
			d := datagram{data: append([]byte(nil), data...), anc: anc}
			if peer.passCred {
				c := s.cred
				d.cred = &c
			}
			peer.dgrams = append(peer.dgrams, d)
			peer.queued.Add(int64(len(data)))
			peer.mu.Unlock()
			peer.q.Notify()
			return len(data), nil
		}
		peer.mu.Unlock()
		if nonblock {
			return 0, EAGAIN
		}
		if err := t.sockWait(ch, dl); err != nil {
			return 0, err
		}
	}
}

// takeRecord copies a datagram or record into p. With MSG_TRUNC in flags n
// is the whole length, which may be more than was copied.
func takeRecord(p []byte, d datagram, flags int) (n, rf int, anc []rights) {
	n = copy(p, d.data)
	if n < len(d.data) {
		rf |= MSG_TRUNC
		if flags&MSG_TRUNC != 0 {
			n = len(d.data)
		}
	}
	if flags&MSG_PEEK == 0 && (len(d.anc) > 0 || d.cred != nil) {
		anc = []rights{{files: d.anc, cred: d.cred}}
	}
	return n, rf, anc
}
