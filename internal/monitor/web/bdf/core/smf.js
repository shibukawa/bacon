import { BdfFormatError } from "./bytes.js";
/** At most this many events are read: the rest of a larger (or hostile) file is dropped. */
export const MAX_MIDI_EVENTS = 1 << 20;
const MAX_TRACKS = 4096;
/** Notes of one key sounding at once: another ends the first (a hostile file must not make pairing slow). */
const MAX_OPEN = 64;
const DEFAULT_TEMPO = 500000;
/**
 * Parse a Standard MIDI File. A file cut short or damaged keeps what comes
 * before the damage in each track; notes left on end with the music.
 */
export function parseSmf(bytes) {
    const b = bytes;
    const u32 = (p) => ((b[p] << 24) | (b[p + 1] << 16) | (b[p + 2] << 8) | b[p + 3]) >>> 0;
    const u16 = (p) => (b[p] << 8) | b[p + 1];
    const id = (p) => String.fromCharCode(b[p], b[p + 1], b[p + 2], b[p + 3]);
    if (b.length < 14 || id(0) !== "MThd")
        throw new BdfFormatError("not a Standard MIDI File");
    const hlen = u32(4);
    if (hlen < 6)
        throw new BdfFormatError("bad MIDI header");
    const format = u16(8);
    const raw = u16(12);
    let division, smpte = false;
    if (raw & 0x8000) {
        // frames per second (a negative byte; 29 is 29.97 drop frame) times ticks per frame
        const fps = 256 - (raw >> 8);
        division = (fps === 29 ? 29.97 : fps) * (raw & 0xff);
        smpte = true;
    }
    else {
        division = raw;
    }
    if (division <= 0)
        throw new BdfFormatError("bad MIDI division");
    const out = [];
    const order = []; // position of each event in the file, which breaks ties of tick and track
    let tracks = 0;
    let offset = 0; // format 2: each track starts where the one before ends
    let end = 0;
    for (let pos = 8 + hlen; pos + 8 <= b.length && tracks < MAX_TRACKS && out.length < MAX_MIDI_EVENTS;) {
        const len = u32(pos + 4);
        const start = pos + 8;
        const stop = Math.min(b.length, start + len);
        if (id(pos) === "MTrk") {
            const last = readTrack(b, start, stop, tracks++, format === 2 ? offset : 0, out, order);
            end = Math.max(end, last);
            if (format === 2)
                offset = last;
        }
        pos = start + len;
    }
    // merge the tracks: a stable sort by tick, then track
    const idx = out.map((_, i) => i);
    idx.sort((i, j) => out[i].tick - out[j].tick || out[i].track - out[j].track || order[i] - order[j]);
    const tempos = [{ tick: 0, time: 0, tempo: DEFAULT_TEMPO }];
    let tp = tempos[0];
    const timeAt = (tick) => (smpte ? tick / division : tp.time + ((tick - tp.tick) * tp.tempo) / 1e6 / division);
    const events = [];
    /** Notes sounding, first on first, by channel * 128 + key, and how many on each channel. */
    const open = new Map();
    const sounding = new Array(16).fill(0);
    const close = (n, tick, time) => {
        n.endTick = tick;
        n.duration = time - n.time;
        sounding[n.channel]--;
    };
    for (const i of idx) {
        const e = out[i];
        e.time = timeAt(e.tick);
        end = Math.max(end, e.tick);
        switch (e.type) {
            case "off": {
                const q = open.get(e.channel * 128 + e.key);
                const n = q?.shift();
                if (n)
                    close(n, e.tick, e.time);
                continue;
            }
            case "note": {
                const k = e.channel * 128 + e.key;
                const q = open.get(k) ?? [];
                if (q.length >= MAX_OPEN)
                    close(q.shift(), e.tick, e.time);
                q.push(e);
                open.set(k, q);
                sounding[e.channel]++;
                break;
            }
            case "tempo":
                if (smpte)
                    break;
                if (tp.tick === e.tick)
                    tp.tempo = e.tempo;
                else
                    tempos.push((tp = { tick: e.tick, time: e.time, tempo: e.tempo }));
                break;
            case "control":
                // all sound off, all notes off
                if ((e.controller === 120 || e.controller === 123) && sounding[e.channel] > 0) {
                    for (let k = e.channel * 128; k < e.channel * 128 + 128; k++) {
                        for (const n of open.get(k) ?? [])
                            close(n, e.tick, e.time);
                        open.delete(k);
                    }
                }
                break;
        }
        events.push(e);
    }
    const duration = timeAt(end);
    for (const q of open.values())
        for (const n of q)
            close(n, end, duration);
    return { format, division, smpte, tracks, events, tempos, ticks: end, duration };
}
/**
 * Read the events of a track into out; returns the tick where it ends (of the
 * last whole event, when the track is cut short or damaged).
 */
function readTrack(b, start, stop, track, tick, out, order) {
    let pos = start;
    let running = 0;
    // a variable-length quantity of at most 4 bytes; -1 when damaged or cut short
    const vlq = () => {
        let v = 0;
        for (let i = 0; i < 4 && pos < stop; i++) {
            const c = b[pos++];
            v = v * 128 + (c & 0x7f);
            if (!(c & 0x80))
                return v;
        }
        return -1;
    };
    const push = (e) => {
        order.push(pos);
        out.push(e);
    };
    while (pos < stop && out.length < MAX_MIDI_EVENTS) {
        const delta = vlq();
        if (delta < 0 || pos >= stop)
            break;
        const now = tick + delta;
        let status = b[pos];
        if (status & 0x80)
            pos++;
        else if (running)
            status = running; // running status: the data bytes follow at once
        else
            break;
        const at = { tick: now, time: 0, track };
        if (status === 0xff) {
            if (pos >= stop)
                break;
            const type = b[pos++];
            const len = vlq();
            if (len < 0 || pos + len > stop)
                break;
            const d = pos;
            pos += len;
            tick = now;
            if (type === 0x2f)
                return tick; // end of track
            if (type === 0x51 && len >= 3) {
                const tempo = (b[d] << 16) | (b[d + 1] << 8) | b[d + 2];
                if (tempo > 0)
                    push({ ...at, type: "tempo", tempo });
            }
            else if (type === 0x58 && len >= 2) {
                push({ ...at, type: "timeSignature", numerator: b[d], denominator: 2 ** Math.min(b[d + 1], 16) });
            }
            else if (type === 0x59 && len >= 2) {
                push({ ...at, type: "keySignature", key: (b[d] << 24) >> 24, minor: b[d + 1] === 1 });
            }
            continue;
        }
        if (status === 0xf0 || status === 0xf7) {
            // system exclusive: skipped
            const len = vlq();
            if (len < 0 || pos + len > stop)
                break;
            pos += len;
            tick = now;
            continue;
        }
        if (status > 0xf0)
            break; // system common and real time messages have no place in a file
        running = status;
        const kind = status & 0xf0, channel = status & 0x0f;
        const n = kind === 0xc0 || kind === 0xd0 ? 1 : 2;
        if (pos + n > stop)
            break;
        const d1 = b[pos] & 0x7f, d2 = n === 2 ? b[pos + 1] & 0x7f : 0;
        pos += n;
        tick = now;
        switch (kind) {
            case 0x80:
                push({ ...at, type: "off", channel, key: d1 });
                break;
            case 0x90:
                if (d2 === 0)
                    push({ ...at, type: "off", channel, key: d1 });
                else
                    push({ ...at, type: "note", channel, key: d1, velocity: d2, duration: 0, endTick: tick });
                break;
            case 0xb0:
                push({ ...at, type: "control", channel, controller: d1, value: d2 });
                break;
            case 0xc0:
                push({ ...at, type: "program", channel, program: d1 });
                break;
            case 0xe0:
                push({ ...at, type: "bend", channel, value: ((d2 << 7) | d1) - 8192 });
                break;
            // key pressure and channel pressure are not played
        }
    }
    return tick;
}
/** The last tempo point at or before a tick (or a time, with byTime). */
function pointAt(points, v, byTime) {
    let lo = 0, hi = points.length - 1;
    while (lo < hi) {
        const mid = (lo + hi + 1) >> 1;
        if ((byTime ? points[mid].time : points[mid].tick) <= v)
            lo = mid;
        else
            hi = mid - 1;
    }
    return points[lo];
}
/** The seconds at a tick of a sequence (fractional ticks too). */
export function tickToSeconds(seq, tick) {
    if (seq.smpte)
        return tick / seq.division;
    const p = pointAt(seq.tempos, tick, false);
    return p.time + ((tick - p.tick) * p.tempo) / 1e6 / seq.division;
}
/** The tick (fractional) at a time of a sequence, in seconds. */
export function secondsToTick(seq, seconds) {
    if (seq.smpte)
        return seconds * seq.division;
    const p = pointAt(seq.tempos, seconds, true);
    return p.tick + ((seconds - p.time) * 1e6 * seq.division) / p.tempo;
}
