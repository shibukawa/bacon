package kernel

// Tap follows a connection from the start of a request on. Its methods must
// not block and must not keep the data. After Received or Sent returned false
// the Tap is not used any more.
type Tap interface {
	Received(b []byte) bool
	Sent(b []byte) bool // before the peer gets it
	// EndReceived and EndSent are called when no more data comes.
	EndReceived()
	EndSent()
}

func (s *socket) tapReceived(b []byte) {
	if t := s.tap.Load(); t != nil {
		if !(*t).Received(b) {
			s.tap.CompareAndSwap(t, nil)
		}
		return
	}
	if !startsRequest(b) {
		return
	}
	if t := s.k.NewTap(s.remote.ap.Addr().Unmap()); t != nil && t.Received(b) {
		s.tap.Store(&t)
	}
}

func (s *socket) tapSent(b []byte) {
	if t := s.tap.Load(); t != nil && !(*t).Sent(b) {
		s.tap.CompareAndSwap(t, nil)
	}
}
