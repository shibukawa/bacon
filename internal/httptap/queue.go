// Package httptap reads what goes through the HTTP connections of a container,
// without taking part in them, and keeps the files in it for the monitor.
package httptap

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"
)

// maxQueue is how much of a connection may wait to be read. The container does
// not wait, so a connection with more than that is given up.
const maxQueue = 32 << 20

var errGivenUp = errors.New("the connection is not followed any more")

// queue passes on one direction of a connection.
type queue struct {
	held   *atomic.Int64 // of the Store
	mu     sync.Mutex
	wake   *sync.Cond
	chunks []chunk
	size   int
	err    error     // after the chunks
	at     time.Time // of the chunk that was read last
}

type chunk struct {
	at time.Time
	b  []byte
}

func newQueue(held *atomic.Int64) *queue {
	q := &queue{held: held}
	q.wake = sync.NewCond(&q.mu)
	return q
}

// add does not block. It returns false if nobody reads the queue any more.
func (q *queue) add(b []byte) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return false
	}
	if q.size+len(b) > maxQueue || q.held.Load() > maxHeld {
		q.err = errGivenUp
		q.drop()
		q.wake.Broadcast()
		return false
	}
	q.chunks = append(q.chunks, chunk{time.Now(), append([]byte(nil), b...)})
	q.size += len(b)
	q.held.Add(int64(len(b)))
	q.wake.Broadcast()
	return true
}

func (q *queue) drop() {
	q.held.Add(-int64(q.size))
	q.chunks, q.size = nil, 0
}

// end makes Read return err after what is in the queue.
func (q *queue) end(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err != io.EOF {
		q.drop()
	}
	if q.err == nil || err != io.EOF {
		q.err = err
	}
	q.wake.Broadcast()
}

func (q *queue) Read(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.chunks) == 0 {
		if q.err != nil {
			return 0, q.err
		}
		q.wake.Wait()
	}
	c := &q.chunks[0]
	q.at = c.at
	n := copy(p, c.b)
	q.size -= n
	q.held.Add(-int64(n))
	if c.b = c.b[n:]; len(c.b) == 0 {
		q.chunks[0] = chunk{}
		q.chunks = q.chunks[1:]
	}
	return n, nil
}

// last returns when the data arrived that was read last.
func (q *queue) last() time.Time {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.at
}
