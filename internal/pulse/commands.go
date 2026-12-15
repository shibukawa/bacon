package pulse

import (
	"github.com/shibukawa/bacon/internal/audio"
)

// minVersion is the oldest client protocol understood (PulseAudio 1.0).
const minVersion = 23

var handlers map[uint32]func(c *conn, tag uint32, r *reader)

func init() {
	ok := func(c *conn, tag uint32, r *reader) { c.ack(tag) }
	handlers = map[uint32]func(c *conn, tag uint32, r *reader){
		cmdAuth:                   (*conn).auth,
		cmdSetClientName:          (*conn).setClientName,
		cmdCreatePlaybackStream:   (*conn).createPlayback,
		cmdDeletePlaybackStream:   (*conn).deletePlayback,
		cmdCreateRecordStream:     (*conn).createRecord,
		cmdDeleteRecordStream:     (*conn).deleteRecord,
		cmdLookupSink:             func(c *conn, tag uint32, r *reader) { c.lookup(tag, r, true) },
		cmdLookupSource:           func(c *conn, tag uint32, r *reader) { c.lookup(tag, r, false) },
		cmdDrainPlaybackStream:    (*conn).drain,
		cmdStat:                   func(c *conn, tag uint32, r *reader) { c.send(reply(tag).u32(0).u32(0).u32(0).u32(0).u32(0)) },
		cmdGetPlaybackLatency:     (*conn).playbackLatency,
		cmdGetRecordLatency:       (*conn).recordLatency,
		cmdGetServerInfo:          (*conn).serverInfo,
		cmdGetSinkInfo:            (*conn).sinkInfo,
		cmdGetSinkInfoList:        func(c *conn, tag uint32, r *reader) { w := reply(tag); c.s.putSink(w); c.send(w) },
		cmdGetSourceInfo:          (*conn).sourceInfo,
		cmdGetSourceInfoList:      (*conn).sourceInfoList,
		cmdGetModuleInfoList:      ok, // an empty list
		cmdGetSampleInfoList:      ok,
		cmdGetCardInfoList:        ok,
		cmdGetModuleInfo:          notFound,
		cmdGetSampleInfo:          notFound,
		cmdGetCardInfo:            notFound,
		cmdGetClientInfo:          (*conn).clientInfo,
		cmdGetClientInfoList:      (*conn).clientInfoList,
		cmdGetSinkInputInfo:       (*conn).sinkInputInfo,
		cmdGetSinkInputInfoList:   (*conn).sinkInputInfoList,
		cmdGetSourceOutputInfo:    (*conn).sourceOutputInfo,
		cmdGetSourceOutputList:    (*conn).sourceOutputInfoList,
		cmdSubscribe:              (*conn).subscribe,
		cmdSetSinkVolume:          func(c *conn, tag uint32, r *reader) { c.setDeviceLevel(tag, r, true, false) },
		cmdSetSinkMute:            func(c *conn, tag uint32, r *reader) { c.setDeviceLevel(tag, r, true, true) },
		cmdSetSourceVolume:        func(c *conn, tag uint32, r *reader) { c.setDeviceLevel(tag, r, false, false) },
		cmdSetSourceMute:          func(c *conn, tag uint32, r *reader) { c.setDeviceLevel(tag, r, false, true) },
		cmdSetSinkInputVolume:     func(c *conn, tag uint32, r *reader) { c.setStreamLevel(tag, r, true, false) },
		cmdSetSinkInputMute:       func(c *conn, tag uint32, r *reader) { c.setStreamLevel(tag, r, true, true) },
		cmdSetSourceOutputVolume:  func(c *conn, tag uint32, r *reader) { c.setStreamLevel(tag, r, false, false) },
		cmdSetSourceOutputMute:    func(c *conn, tag uint32, r *reader) { c.setStreamLevel(tag, r, false, true) },
		cmdCorkPlaybackStream:     (*conn).corkPlayback,
		cmdCorkRecordStream:       (*conn).corkRecord,
		cmdFlushPlaybackStream:    (*conn).flushPlayback,
		cmdFlushRecordStream:      (*conn).flushRecord,
		cmdTriggerPlaybackStream:  func(c *conn, tag uint32, r *reader) { c.setPrebuffering(tag, r, false) },
		cmdPrebufPlaybackStream:   func(c *conn, tag uint32, r *reader) { c.setPrebuffering(tag, r, true) },
		cmdSetDefaultSink:         func(c *conn, tag uint32, r *reader) { c.setDefault(tag, r, true) },
		cmdSetDefaultSource:       func(c *conn, tag uint32, r *reader) { c.setDefault(tag, r, false) },
		cmdSetPlaybackStreamName:  func(c *conn, tag uint32, r *reader) { c.setName(tag, r, true) },
		cmdSetRecordStreamName:    func(c *conn, tag uint32, r *reader) { c.setName(tag, r, false) },
		cmdKillSinkInput:          (*conn).killSinkInput,
		cmdKillSourceOutput:       (*conn).killSourceOutput,
		cmdMoveSinkInput:          func(c *conn, tag uint32, r *reader) { c.move(tag, r, true) },
		cmdMoveSourceOutput:       func(c *conn, tag uint32, r *reader) { c.move(tag, r, false) },
		cmdSuspendSink:            ok,
		cmdSuspendSource:          ok,
		cmdSetPlaybackBufferAttr:  (*conn).setPlaybackAttr,
		cmdSetRecordBufferAttr:    (*conn).setRecordAttr,
		cmdUpdatePlaybackRate:     (*conn).setPlaybackRate,
		cmdUpdateRecordRate:       (*conn).setRecordRate,
		cmdUpdatePlaybackProplist: func(c *conn, tag uint32, r *reader) { c.updateProps(tag, r, c.playbackProps(r.u32())) },
		cmdUpdateRecordProplist:   func(c *conn, tag uint32, r *reader) { c.updateProps(tag, r, c.recordProps(r.u32())) },
		cmdUpdateClientProplist:   func(c *conn, tag uint32, r *reader) { c.updateProps(tag, r, &c.props) },
		cmdRemovePlaybackProplist: func(c *conn, tag uint32, r *reader) { c.removeProps(tag, r, c.playbackProps(r.u32())) },
		cmdRemoveRecordProplist:   func(c *conn, tag uint32, r *reader) { c.removeProps(tag, r, c.recordProps(r.u32())) },
		cmdRemoveClientProplist:   func(c *conn, tag uint32, r *reader) { c.removeProps(tag, r, &c.props) },
		cmdExtension:              func(c *conn, tag uint32, r *reader) { c.fail(tag, errNoExtension) },
	}
}

func notFound(c *conn, tag uint32, r *reader) { c.fail(tag, errNoEntity) }

// ---- connection ----

func (c *conn) auth(tag uint32, r *reader) {
	version := r.u32() & 0xffff
	r.arbitrary() // the cookie: whoever can reach the socket may use it
	if r.err != nil {
		return
	}
	if version < minVersion {
		c.fail(tag, errVersion)
		return
	}
	c.authorized = true
	c.send(reply(tag).u32(protocolVersion))
}

func (c *conn) setClientName(tag uint32, r *reader) {
	p := r.props()
	if r.err != nil {
		return
	}
	c.s.mu.Lock()
	c.props = p
	c.s.mu.Unlock()
	c.send(reply(tag).u32(c.index))
	c.s.event(facClient|evNew, c.index)
}

func (c *conn) subscribe(tag uint32, r *reader) {
	mask := r.u32()
	c.s.mu.Lock()
	c.mask = mask
	c.s.mu.Unlock()
	c.ack(tag)
}

func (c *conn) lookup(tag uint32, r *reader, sink bool) {
	name, ok := r.str()
	if r.err != nil {
		return
	}
	if i, found := c.s.device(invalidIndex, name, ok, sink); found {
		c.send(reply(tag).u32(i))
	} else {
		c.fail(tag, errNoEntity)
	}
}

func (c *conn) setDefault(tag uint32, r *reader, sink bool) {
	name, ok := r.str()
	if i, found := c.s.device(invalidIndex, name, ok, sink); !found || !sink && i != sourceIndex {
		c.fail(tag, errNotSupported) // the defaults are fixed
		return
	}
	c.ack(tag)
}

// device finds a sink or source by index or name; neither means the default.
func (s *Server) device(index uint32, name string, named, sink bool) (uint32, bool) {
	if sink {
		return sinkIndex, index == sinkIndex || index == invalidIndex && (!named || name == sinkName || name == "@DEFAULT_SINK@")
	}
	if !s.Record {
		return 0, false
	}
	if index != invalidIndex {
		return index, index == monitorIndex || index == sourceIndex
	}
	switch {
	case !named, name == sourceName, name == "@DEFAULT_SOURCE@":
		return sourceIndex, true
	case name == monitorName, name == "@DEFAULT_MONITOR@":
		return monitorIndex, true
	}
	return 0, false
}

// ---- streams ----

func (c *conn) getPlayback(tag, index uint32) *playback {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	p := c.playback[index]
	if p == nil {
		c.fail(tag, errNoEntity)
	}
	return p
}

func (c *conn) getRecord(tag, index uint32) *record {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	p := c.record[index]
	if p == nil {
		c.fail(tag, errNoEntity)
	}
	return p
}

func (c *conn) createPlayback(tag uint32, r *reader) {
	p := &playback{}
	p.c = c
	p.spec, p.cmap = r.spec(), r.chmap()
	index := r.u32()
	name, named := r.str()
	a := bufferAttr{maxlength: r.u32()}
	p.corked = r.boolean()
	a.tlength, a.prebuf, a.minreq = r.u32(), r.u32(), r.u32()
	r.u32() // sync id
	vol := r.cvolume()
	for i := 0; i < 7; i++ { // no remap/remix, fix format/rate/channels, don't move, variable rate
		r.boolean()
	}
	muted, adjust := r.boolean(), r.boolean()
	p.props = r.props()
	volumeSet := r.boolean()
	r.boolean() // early requests
	mutedSet := r.boolean()
	for i := 0; i < 4; i++ { // don't inhibit suspend, fail on suspend, relative volume, passthrough
		r.boolean()
	}
	formats := make([]formatInfo, r.u8())
	for i := range formats {
		formats[i] = r.format()
	}
	if r.err != nil {
		return
	}
	if len(formats) > 0 && !negotiate(formats, &p.spec, &p.cmap) {
		c.fail(tag, errNotSupported)
		return
	}
	if !p.spec.valid() || len(p.cmap) != int(p.spec.channels) {
		c.fail(tag, errInvalid)
		return
	}
	if _, ok := c.s.device(index, name, named, true); !ok {
		c.fail(tag, errNoEntity)
		return
	}
	p.level = fullLevel(int(p.spec.channels))
	if volumeSet && len(vol) > 0 {
		p.level.vol = vol
	}
	p.level.muted = muted && mutedSet
	p.index, p.device = c.s.index(), c.s.index()
	p.fixAttr(a, adjust)
	p.prebuffering = p.attr.prebuf > 0
	p.idle = true
	missing := p.request()
	c.s.mu.Lock()
	c.playback[p.index] = p
	c.s.mu.Unlock()
	c.send(reply(tag).u32(p.index).u32(p.device).u32(missing).
		u32(p.attr.maxlength).u32(p.attr.tlength).u32(p.attr.prebuf).u32(p.attr.minreq).
		spec(p.spec).chmap(p.cmap).u32(sinkIndex).str(sinkName).boolean(false).
		usec(uint64(deviceTime.Microseconds())).format(p.formatInfo()))
	p.open()
	c.s.event(facSinkInput|evNew, p.device)
}

func (c *conn) deletePlayback(tag uint32, r *reader) {
	p := c.getPlayback(tag, r.u32())
	if p == nil {
		return
	}
	c.s.mu.Lock()
	delete(c.playback, p.index)
	c.s.mu.Unlock()
	p.close()
	c.ack(tag)
}

func (c *conn) createRecord(tag uint32, r *reader) {
	rec := &record{}
	rec.c = c
	rec.spec, rec.cmap = r.spec(), r.chmap()
	index := r.u32()
	name, named := r.str()
	a := bufferAttr{maxlength: r.u32()}
	rec.corked = r.boolean()
	a.fragsize = r.u32()
	for i := 0; i < 7; i++ {
		r.boolean()
	}
	r.boolean() // peak detect
	adjust := r.boolean()
	rec.props = r.props()
	r.u32()     // one sink input's sound only
	r.boolean() // early requests
	r.boolean() // don't inhibit suspend
	r.boolean() // fail on suspend
	formats := make([]formatInfo, r.u8())
	for i := range formats {
		formats[i] = r.format()
	}
	vol := r.cvolume()
	muted, volumeSet, mutedSet := r.boolean(), r.boolean(), r.boolean()
	r.boolean() // relative volume
	r.boolean() // passthrough
	if r.err != nil {
		return
	}
	if len(formats) > 0 && !negotiate(formats, &rec.spec, &rec.cmap) {
		c.fail(tag, errNotSupported)
		return
	}
	if !rec.spec.valid() || len(rec.cmap) != int(rec.spec.channels) {
		c.fail(tag, errInvalid)
		return
	}
	dev, ok := c.s.device(index, name, named, false)
	if !ok {
		c.fail(tag, errNoEntity)
		return
	}
	rec.monitor = dev == monitorIndex
	rec.level = fullLevel(int(rec.spec.channels))
	if volumeSet && len(vol) > 0 {
		rec.level.vol = vol
	}
	rec.level.muted = muted && mutedSet
	rec.index, rec.device = c.s.index(), c.s.index()
	rec.fixAttr(a, adjust)
	c.s.mu.Lock()
	c.record[rec.index] = rec
	c.s.mu.Unlock()
	c.send(reply(tag).u32(rec.index).u32(rec.device).
		u32(rec.attr.maxlength).u32(rec.attr.fragsize).
		spec(rec.spec).chmap(rec.cmap).u32(dev).str(rec.sourceName()).boolean(false).
		usec(uint64(deviceTime.Microseconds())).format(rec.formatInfo()))
	rec.open()
	c.s.event(facSourceOutput|evNew, rec.device)
}

func (r *record) sourceName() string {
	if r.monitor {
		return monitorName
	}
	return sourceName
}

func (r *record) sourceIndex() uint32 {
	if r.monitor {
		return monitorIndex
	}
	return sourceIndex
}

func (c *conn) deleteRecord(tag uint32, r *reader) {
	rec := c.getRecord(tag, r.u32())
	if rec == nil {
		return
	}
	c.s.mu.Lock()
	delete(c.record, rec.index)
	c.s.mu.Unlock()
	rec.close()
	c.ack(tag)
}

func (c *conn) drain(tag uint32, r *reader) {
	if p := c.getPlayback(tag, r.u32()); p != nil {
		p.mu.Lock()
		p.drains = append(p.drains, tag) // tick answers
		p.mu.Unlock()
	}
}

func (c *conn) playbackLatency(tag uint32, r *reader) {
	index, at := r.u32(), r.time()
	if r.err != nil {
		return
	}
	p := c.getPlayback(tag, index)
	if p == nil {
		return
	}
	p.mu.Lock()
	dev := uint64(p.out.Queued()+p.out.Latency()) * 1e6 / uint64(p.spec.rate)
	w := reply(tag).usec(dev).usec(0).boolean(p.playingFor > 0 && !p.corked).
		time(at).time(now()).s64(p.wrote).s64(p.read).u64(p.underrunFor).u64(p.playingFor)
	p.mu.Unlock()
	c.send(w)
}

func (c *conn) recordLatency(tag uint32, r *reader) {
	index, at := r.u32(), r.time()
	if r.err != nil {
		return
	}
	rec := c.getRecord(tag, index)
	if rec == nil {
		return
	}
	rec.mu.Lock()
	lat := uint64(rec.out.Latency()) * 1e6 / uint64(rec.spec.rate)
	w := reply(tag).usec(0).usec(lat).boolean(!rec.corked).
		time(at).time(now()).s64(rec.wrote).s64(rec.wrote - int64(len(rec.buf)))
	rec.mu.Unlock()
	c.send(w)
}

// setRunning corks or uncorks a stream. Called with the lock held.
func (s *stream) setRunning(run bool) {
	s.corked = !run
	if run {
		s.out.Start()
	} else {
		s.out.Stop()
	}
}

func (c *conn) corkPlayback(tag uint32, r *reader) {
	index, cork := r.u32(), r.boolean()
	if p := c.getPlayback(tag, index); p != nil {
		p.mu.Lock()
		p.setRunning(!cork)
		p.mu.Unlock()
		c.ack(tag)
		p.sendRequest()
		c.s.event(facSinkInput|evChange, p.device)
	}
}

func (c *conn) corkRecord(tag uint32, r *reader) {
	index, cork := r.u32(), r.boolean()
	if rec := c.getRecord(tag, index); rec != nil {
		rec.mu.Lock()
		rec.setRunning(!cork)
		rec.mu.Unlock()
		c.ack(tag)
		c.s.event(facSourceOutput|evChange, rec.device)
	}
}

func (c *conn) flushPlayback(tag uint32, r *reader) {
	if p := c.getPlayback(tag, r.u32()); p != nil {
		p.mu.Lock()
		p.flush()
		p.mu.Unlock()
		c.ack(tag)
		p.sendRequest()
	}
}

func (c *conn) flushRecord(tag uint32, r *reader) {
	if rec := c.getRecord(tag, r.u32()); rec != nil {
		rec.mu.Lock()
		rec.buf = nil
		rec.mu.Unlock()
		c.ack(tag)
	}
}

func (c *conn) setPrebuffering(tag uint32, r *reader, on bool) {
	if p := c.getPlayback(tag, r.u32()); p != nil {
		p.mu.Lock()
		p.prebuffering = on && p.attr.prebuf > 0
		p.mu.Unlock()
		c.ack(tag)
	}
}

func (c *conn) setPlaybackAttr(tag uint32, r *reader) {
	index := r.u32()
	a := bufferAttr{maxlength: r.u32(), tlength: r.u32(), prebuf: r.u32(), minreq: r.u32()}
	adjust := r.boolean()
	r.boolean()
	if r.err != nil {
		return
	}
	if p := c.getPlayback(tag, index); p != nil {
		p.mu.Lock()
		p.fixAttr(a, adjust)
		a = p.attr
		p.mu.Unlock()
		c.send(reply(tag).u32(a.maxlength).u32(a.tlength).u32(a.prebuf).u32(a.minreq).usec(uint64(deviceTime.Microseconds())))
		p.sendRequest()
	}
}

func (c *conn) setRecordAttr(tag uint32, r *reader) {
	index := r.u32()
	a := bufferAttr{maxlength: r.u32(), fragsize: r.u32()}
	adjust := r.boolean()
	r.boolean()
	if r.err != nil {
		return
	}
	if rec := c.getRecord(tag, index); rec != nil {
		rec.mu.Lock()
		rec.fixAttr(a, adjust)
		a = rec.attr
		rec.mu.Unlock()
		c.send(reply(tag).u32(a.maxlength).u32(a.fragsize).usec(uint64(deviceTime.Microseconds())))
	}
}

func (c *conn) setPlaybackRate(tag uint32, r *reader) {
	index, rate := r.u32(), r.u32()
	p := c.getPlayback(tag, index)
	if p == nil {
		return
	}
	if !c.setRate(tag, &p.stream, rate) {
		return
	}
	p.open()
	c.ack(tag)
}

func (c *conn) setRecordRate(tag uint32, r *reader) {
	index, rate := r.u32(), r.u32()
	rec := c.getRecord(tag, index)
	if rec == nil {
		return
	}
	if !c.setRate(tag, &rec.stream, rate) {
		return
	}
	rec.open()
	c.ack(tag)
}

// setRate closes the device stream so that it can be opened at another rate.
func (c *conn) setRate(tag uint32, s *stream, rate uint32) bool {
	spec := s.spec
	spec.rate = rate
	if !spec.valid() {
		c.fail(tag, errInvalid)
		return false
	}
	s.out.Close()
	s.mu.Lock()
	s.spec = spec
	s.mu.Unlock()
	return true
}

func (c *conn) move(tag uint32, r *reader, sink bool) {
	stream, index := r.u32(), r.u32()
	name, named := r.str()
	if r.err != nil {
		return
	}
	dev, ok := c.s.device(index, name, named, sink)
	if !ok {
		c.fail(tag, errNoEntity)
		return
	}
	if !sink {
		if rec := c.s.findRecord(stream); rec == nil {
			c.fail(tag, errNoEntity)
			return
		} else if rec.sourceIndex() != dev {
			c.fail(tag, errNotSupported)
			return
		}
	}
	c.ack(tag)
}

func (c *conn) killSinkInput(tag uint32, r *reader) {
	p := c.s.findPlayback(r.u32())
	if p == nil {
		c.fail(tag, errNoEntity)
		return
	}
	c.s.mu.Lock()
	_, live := p.c.playback[p.index]
	delete(p.c.playback, p.index)
	c.s.mu.Unlock()
	if live {
		p.c.send(message(cmdPlaybackStreamKilled, invalidIndex).u32(p.index))
		p.close()
	}
	c.ack(tag)
}

func (c *conn) killSourceOutput(tag uint32, r *reader) {
	rec := c.s.findRecord(r.u32())
	if rec == nil {
		c.fail(tag, errNoEntity)
		return
	}
	c.s.mu.Lock()
	_, live := rec.c.record[rec.index]
	delete(rec.c.record, rec.index)
	c.s.mu.Unlock()
	if live {
		rec.c.send(message(cmdRecordStreamKilled, invalidIndex).u32(rec.index))
		rec.close()
	}
	c.ack(tag)
}

// ---- properties ----

func (c *conn) playbackProps(index uint32) *proplist {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	if p := c.playback[index]; p != nil {
		return &p.props
	}
	return nil
}

func (c *conn) recordProps(index uint32) *proplist {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	if r := c.record[index]; r != nil {
		return &r.props
	}
	return nil
}

// The property lists are replaced, not modified, so that readers only need
// the lock to get hold of one.
func (c *conn) updateProps(tag uint32, r *reader, dst *proplist) {
	const (
		set     = 0
		merge   = 1
		replace = 2
	)
	mode, in := r.u32(), r.props()
	if r.err != nil {
		return
	}
	if dst == nil {
		c.fail(tag, errNoEntity)
		return
	}
	c.s.mu.Lock()
	out := proplist{}
	if mode != set {
		for k, v := range *dst {
			out[k] = v
		}
	}
	for k, v := range in {
		if _, have := out[k]; !have || mode == replace {
			out[k] = v
		}
	}
	*dst = out
	c.s.mu.Unlock()
	c.ack(tag)
}

func (c *conn) removeProps(tag uint32, r *reader, dst *proplist) {
	var keys []string
	for r.err == nil {
		k, ok := r.str()
		if !ok {
			break
		}
		keys = append(keys, k)
	}
	if r.err != nil {
		return
	}
	if dst == nil {
		c.fail(tag, errNoEntity)
		return
	}
	c.s.mu.Lock()
	out := proplist{}
	for k, v := range *dst {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	*dst = out
	c.s.mu.Unlock()
	c.ack(tag)
}

func (c *conn) setName(tag uint32, r *reader, sink bool) {
	index := r.u32()
	name, ok := r.str()
	if r.err != nil {
		return
	}
	dst := c.recordProps(index)
	if sink {
		dst = c.playbackProps(index)
	}
	if dst == nil {
		c.fail(tag, errNoEntity)
		return
	}
	if ok {
		c.s.mu.Lock()
		out := proplist{}
		for k, v := range *dst {
			out[k] = v
		}
		out["media.name"] = name
		*dst = out
		c.s.mu.Unlock()
	}
	c.ack(tag)
}

// ---- volume ----

func (l *level) with(r *reader, mute bool) *level {
	n := *l
	if mute {
		n.muted = r.boolean()
	} else {
		n.vol = r.cvolume()
	}
	return &n
}

func (c *conn) setDeviceLevel(tag uint32, r *reader, sink, mute bool) {
	index := r.u32()
	name, named := r.str()
	if r.err != nil {
		return
	}
	dev, ok := c.s.device(index, name, named, sink)
	if !ok {
		c.fail(tag, errNoEntity)
		return
	}
	dst, ev := &c.s.sink, uint32(facSink)
	if !sink {
		dst, ev = &c.s.source, facSource
		if dev == monitorIndex {
			dst = &c.s.monitor
		}
	}
	l := dst.Load().with(r, mute)
	if r.err != nil {
		return
	}
	dst.Store(l)
	c.ack(tag)
	c.s.event(ev|evChange, dev)
}

func (c *conn) setStreamLevel(tag uint32, r *reader, sink, mute bool) {
	index := r.u32()
	var s *stream
	ev := uint32(facSinkInput)
	if sink {
		if p := c.s.findPlayback(index); p != nil {
			s = &p.stream
		}
	} else {
		ev = facSourceOutput
		if rec := c.s.findRecord(index); rec != nil {
			s = &rec.stream
		}
	}
	if s == nil {
		c.fail(tag, errNoEntity)
		return
	}
	s.mu.Lock()
	l := s.level.with(r, mute)
	if r.err == nil {
		s.level = l
	}
	s.mu.Unlock()
	if r.err != nil {
		return
	}
	c.ack(tag)
	c.s.event(ev|evChange, index)
}

// ---- introspection ----

// snapshot returns the clients and streams there are.
func (s *Server) snapshot() (cs []*conn, ps []*playback, rs []*record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		if c.authorized {
			cs = append(cs, c)
		}
		for _, p := range c.playback {
			ps = append(ps, p)
		}
		for _, r := range c.record {
			rs = append(rs, r)
		}
	}
	return
}

func (s *Server) findPlayback(device uint32) *playback {
	_, ps, _ := s.snapshot()
	for _, p := range ps {
		if p.device == device {
			return p
		}
	}
	return nil
}

func (s *Server) findRecord(device uint32) *record {
	_, _, rs := s.snapshot()
	for _, r := range rs {
		if r.device == device {
			return r
		}
	}
	return nil
}

var deviceSpec = sampleSpec{format: 5, channels: 2, rate: 48000}

func (c *conn) serverInfo(tag uint32, r *reader) {
	w := reply(tag).str("pulseaudio").str("16.1 (bacon)").str("root").str(c.s.Hostname).
		spec(deviceSpec).str(sinkName)
	if c.s.Record {
		w.str(sourceName)
	} else {
		w.null()
	}
	c.send(w.u32(1).chmap(defaultMap(2)))
}

func putDevice(w *writer, index uint32, name, desc string, l *level, monitorOf uint32, monitorName string, flags, state uint32) {
	w.u32(index).str(name).str(desc).spec(deviceSpec).chmap(defaultMap(2)).u32(invalidIndex).
		cvolume(l.vol).boolean(l.muted).u32(monitorOf)
	if monitorName == "" {
		w.null()
	} else {
		w.str(monitorName)
	}
	w.usec(uint64(deviceTime.Microseconds())).str("bacon").u32(flags).
		props(proplist{"device.description": desc, "device.class": "sound"}).usec(uint64(deviceTime.Microseconds())).
		volume(volumeNorm).u32(state).u32(volumeNorm + 1).u32(invalidIndex).
		u32(0).null(). // ports
		u8(1).format(formatInfo{encodingPCM, proplist{}})
}

const (
	deviceFlags  = 0x2 | 0x20 // latency, decibel volume
	stateRunning = 0
	stateIdle    = 1
)

func (s *Server) putSink(w *writer) {
	state := uint32(stateIdle)
	if _, ps, _ := s.snapshot(); len(ps) > 0 {
		state = stateRunning
	}
	if s.Record {
		putDevice(w, sinkIndex, sinkName, audio.SystemName+" output", s.sink.Load(), monitorIndex, monitorName, deviceFlags, state)
	} else {
		putDevice(w, sinkIndex, sinkName, audio.SystemName+" output", s.sink.Load(), invalidIndex, "", deviceFlags, state)
	}
}

func (s *Server) putSource(w *writer, index uint32) {
	if index == monitorIndex {
		putDevice(w, monitorIndex, monitorName, "Monitor of "+audio.SystemName+" output", s.monitor.Load(), sinkIndex, sinkName, deviceFlags, stateIdle)
	} else {
		putDevice(w, sourceIndex, sourceName, audio.SystemName+" input", s.source.Load(), invalidIndex, "", deviceFlags, stateIdle)
	}
}

func (c *conn) sinkInfo(tag uint32, r *reader) {
	index := r.u32()
	name, named := r.str()
	if _, ok := c.s.device(index, name, named, true); !ok {
		c.fail(tag, errNoEntity)
		return
	}
	w := reply(tag)
	c.s.putSink(w)
	c.send(w)
}

func (c *conn) sourceInfo(tag uint32, r *reader) {
	index := r.u32()
	name, named := r.str()
	dev, ok := c.s.device(index, name, named, false)
	if !ok {
		c.fail(tag, errNoEntity)
		return
	}
	w := reply(tag)
	c.s.putSource(w, dev)
	c.send(w)
}

func (c *conn) sourceInfoList(tag uint32, r *reader) {
	w := reply(tag)
	if c.s.Record {
		c.s.putSource(w, monitorIndex)
		c.s.putSource(w, sourceIndex)
	}
	c.send(w)
}

// getProps reads a property list that updateProps may replace.
func (s *Server) getProps(p *proplist) proplist {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *p
}

func (s *Server) putClient(w *writer, c *conn) {
	p := s.getProps(&c.props)
	w.u32(c.index).str(p["application.name"]).u32(invalidIndex).str("bacon").props(p)
}

func (c *conn) clientInfo(tag uint32, r *reader) {
	index := r.u32()
	cs, _, _ := c.s.snapshot()
	for _, x := range cs {
		if x.index == index {
			w := reply(tag)
			c.s.putClient(w, x)
			c.send(w)
			return
		}
	}
	c.fail(tag, errNoEntity)
}

func (c *conn) clientInfoList(tag uint32, r *reader) {
	w := reply(tag)
	cs, _, _ := c.s.snapshot()
	for _, x := range cs {
		c.s.putClient(w, x)
	}
	c.send(w)
}

// putStream writes the fields both kinds of streams start with.
func (s *Server) putStream(w *writer, st *stream, device uint32) proplist {
	p := s.getProps(&st.props)
	w.u32(st.device).str(p["media.name"]).u32(invalidIndex).u32(st.c.index).u32(device).
		spec(st.spec).chmap(st.cmap)
	return p
}

func (s *Server) putPlayback(w *writer, p *playback) {
	props := s.putStream(w, &p.stream, sinkIndex)
	p.mu.Lock()
	defer p.mu.Unlock()
	w.cvolume(p.level.vol).usec(p.spec.usec(int64(len(p.q)))).usec(uint64(deviceTime.Microseconds())).
		str("windows").str("bacon").boolean(p.level.muted).props(props).boolean(p.corked).
		boolean(true).boolean(true).format(p.formatInfo())
}

func (s *Server) putRecord(w *writer, r *record) {
	props := s.putStream(w, &r.stream, r.sourceIndex())
	r.mu.Lock()
	defer r.mu.Unlock()
	w.usec(r.spec.usec(int64(len(r.buf)))).usec(uint64(deviceTime.Microseconds())).
		str("windows").str("bacon").props(props).boolean(r.corked).
		cvolume(r.level.vol).boolean(r.level.muted).boolean(true).boolean(true).format(r.formatInfo())
}

func (c *conn) sinkInputInfo(tag uint32, r *reader) {
	if p := c.s.findPlayback(r.u32()); p != nil {
		w := reply(tag)
		c.s.putPlayback(w, p)
		c.send(w)
		return
	}
	c.fail(tag, errNoEntity)
}

func (c *conn) sinkInputInfoList(tag uint32, r *reader) {
	w := reply(tag)
	_, ps, _ := c.s.snapshot()
	for _, p := range ps {
		c.s.putPlayback(w, p)
	}
	c.send(w)
}

func (c *conn) sourceOutputInfo(tag uint32, r *reader) {
	if rec := c.s.findRecord(r.u32()); rec != nil {
		w := reply(tag)
		c.s.putRecord(w, rec)
		c.send(w)
		return
	}
	c.fail(tag, errNoEntity)
}

func (c *conn) sourceOutputInfoList(tag uint32, r *reader) {
	w := reply(tag)
	_, _, rs := c.s.snapshot()
	for _, rec := range rs {
		c.s.putRecord(w, rec)
	}
	c.send(w)
}

var _ audio.Backend = (*audio.Host)(nil)
