import { ByteReader, BdfFormatError } from "./bytes.js";
import { Op, OPSET_VERSION, PaintKind, FontKind, VERB_ARGS } from "./opcodes.js";
const PAINT_COORDS = [4, 6, 3];
export function decodePath(r) {
    const n = r.varuint();
    const verbs = new Uint8Array(r.bytesN(n));
    let total = 0;
    for (const v of verbs) {
        if (v >= VERB_ARGS.length)
            throw new BdfFormatError(`unknown path verb ${v}`);
        total += VERB_ARGS[v];
    }
    return { verbs, args: r.f32array(total) };
}
export function decodePathCollection(bytes) {
    const r = new ByteReader(bytes);
    const n = r.varuint();
    const out = [];
    for (let i = 0; i < n; i++)
        out.push(decodePath(r));
    return out;
}
function decodePaint(r) {
    const kind = r.u8();
    if (kind === PaintKind.PATTERN) {
        const image = r.varuint();
        const repeat = r.u8();
        return { kind, coords: new Float32Array(0), stops: [], image, repeat, matrix: r.f32array(6) };
    }
    if (kind >= PAINT_COORDS.length)
        throw new BdfFormatError(`unknown paint kind ${kind}`);
    const coords = r.f32array(PAINT_COORDS[kind]);
    const n = r.varuint();
    const stops = [];
    for (let i = 0; i < n; i++)
        stops.push({ offset: r.f32(), color: r.u32() });
    return { kind, coords, stops, image: 0, repeat: 0, matrix: new Float32Array(0) };
}
function decodeFont(r) {
    const kind = r.u8();
    const hash = kind === FontKind.EMBEDDED ? r.hash() : undefined;
    const family = r.str();
    const weight = r.u16();
    const style = r.u8();
    return { kind, hash, family, weight, style };
}
/** Parse an Object part. */
export function decodeObject(bytes) {
    const r = new ByteReader(bytes);
    const magic = r.bytesN(4);
    if (magic[0] !== 0x42 || magic[1] !== 0x4f || magic[2] !== 0x42 || magic[3] !== 0x4a) {
        throw new BdfFormatError("not an object part");
    }
    const opset = r.u16();
    if (opset !== OPSET_VERSION)
        throw new BdfFormatError(`unsupported opset ${opset}`);
    const flags = r.u16();
    if (flags !== 0)
        throw new BdfFormatError(`unsupported object flags ${flags}`);
    const bbox = { x: r.f32(), y: r.f32(), w: r.f32(), h: r.f32() };
    const strings = [];
    for (let i = 0, n = r.varuint(); i < n; i++)
        strings.push(r.str());
    const paths = [];
    for (let i = 0, n = r.varuint(); i < n; i++) {
        if (r.u8() === 0)
            paths.push({ inline: decodePath(r) });
        else {
            const hash = r.hash();
            paths.push({ hash, index: r.varuint() });
        }
    }
    const paints = [];
    for (let i = 0, n = r.varuint(); i < n; i++)
        paints.push(decodePaint(r));
    const fonts = [];
    for (let i = 0, n = r.varuint(); i < n; i++)
        fonts.push(decodeFont(r));
    const images = [];
    for (let i = 0, n = r.varuint(); i < n; i++)
        images.push(r.hash());
    const objects = [];
    for (let i = 0, n = r.varuint(); i < n; i++)
        objects.push(r.hash());
    const ops = r.bytesN(r.varuint());
    return { opset, bbox, strings, paths, paints, fonts, images, objects, ops };
}
/** Hashes of parts an object depends on directly. */
export function objectDeps(o) {
    const out = [];
    for (const f of o.fonts)
        if (f.hash)
            out.push(f.hash);
    for (const h of o.images)
        out.push(h);
    for (const p of o.paths)
        if ("hash" in p)
            out.push(p.hash);
    for (const h of o.objects)
        out.push(h);
    return out;
}
// Limits of walking the objects an object draws with USE. A document decides
// how deep objects draw objects and how often, so a small one could otherwise
// keep a reader busy without end (ten objects that each draw the next one ten
// times draw the last one 10^10 times). The Go reader has the same limits.
/** How deep objects draw objects. */
export const MAX_USE_DEPTH = 64;
/**
 * The instructions read from objects that were walked before. What is read
 * once is bounded by the size of the document; this bounds what a document
 * adds by drawing it again.
 */
export const MAX_REUSED_INSTRUCTIONS = 1 << 27;
/** The text runs of a walk, which are kept in memory. */
export const MAX_TEXT_RUNS = 1 << 22;
/**
 * Counts a walk of objects against the limits: one for the top-level
 * objects that are walked together (the layers of a render, the objects of a
 * view's text index).
 */
export class UseLimits {
    maxReused;
    maxRuns;
    seen = new Set();
    reused = 0;
    /** The limits are the constants above, unless a test asks for smaller ones. */
    constructor(maxReused = MAX_REUSED_INSTRUCTIONS, maxRuns = MAX_TEXT_RUNS) {
        this.maxReused = maxReused;
        this.maxRuns = maxRuns;
    }
    /** Note that a child object is walked; true when it was walked before, and its instructions count as read again. */
    enter(h) {
        if (this.seen.has(h))
            return true;
        this.seen.add(h);
        return false;
    }
    /** Whether an object at depth (0: a top-level one) may draw another; throws when not. */
    descend(depth) {
        if (depth >= MAX_USE_DEPTH)
            throw new BdfFormatError("objects draw objects too deep");
    }
    /** Count an instruction read from an object walked before (the third argument of walk). */
    count = () => {
        if (++this.reused > this.maxReused)
            throw new BdfFormatError("objects are drawn too many times");
    };
}
/**
 * Execute the op stream of an object against a sink. each, when given, is
 * called before every instruction (UseLimits.count, for an object that is
 * walked again).
 */
export function walk(o, sink, each) {
    const r = new ByteReader(o.ops);
    const S = o.strings;
    const str = () => {
        const i = r.varuint();
        if (i >= S.length)
            throw new BdfFormatError("bad string ref");
        return S[i];
    };
    while (!r.eof) {
        each?.();
        const code = r.u8();
        switch (code) {
            case Op.SAVE:
                sink.save();
                break;
            case Op.RESTORE:
                sink.restore();
                break;
            case Op.TRANSFORM:
                sink.transform(r.f32(), r.f32(), r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.TRANSLATE:
                sink.translate(r.f32(), r.f32());
                break;
            case Op.SCALE:
                sink.scale(r.f32(), r.f32());
                break;
            case Op.CLIP_PATH:
                sink.clipPath(r.varuint(), r.u8());
                break;
            case Op.CLIP_RECT:
                sink.clipRect(r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.FILL_COLOR:
                sink.fillColor(r.u32());
                break;
            case Op.FILL_PAINT:
                sink.fillPaint(r.varuint());
                break;
            case Op.STROKE_COLOR:
                sink.strokeColor(r.u32());
                break;
            case Op.STROKE_PAINT:
                sink.strokePaint(r.varuint());
                break;
            case Op.LINE:
                sink.line(r.f32(), r.u8(), r.u8(), r.f32());
                break;
            case Op.DASH: {
                const n = r.varuint();
                const segs = r.f32array(n);
                sink.dash(segs, r.f32());
                break;
            }
            case Op.ALPHA:
                sink.alpha(r.f32());
                break;
            case Op.BLEND:
                sink.blend(r.u8());
                break;
            case Op.SHADOW:
                sink.shadow(r.u32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.FILTER:
                sink.filter(str());
                break;
            case Op.FONT:
                sink.font(r.varuint(), r.f32());
                break;
            case Op.TEXT_STYLE:
                sink.textStyle(r.u8(), r.u8(), r.u8(), r.f32());
                break;
            case Op.FILL_RECT:
                sink.fillRect(r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.STROKE_RECT:
                sink.strokeRect(r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.FILL_PATH:
                sink.fillPath(r.varuint(), r.u8());
                break;
            case Op.STROKE_PATH:
                sink.strokePath(r.varuint());
                break;
            case Op.FILL_PATH_AT:
                sink.fillPathAt(r.varuint(), r.u8(), r.f32(), r.f32());
                break;
            case Op.FILL_PATH_RUN: {
                const rule = r.u8();
                const n = r.varuint();
                // Every glyph needs a path reference and two floats. Refuse a
                // truncated run before its count can allocate a large array.
                r.need(n * 9);
                const glyphs = new Array(n);
                for (let i = 0; i < n; i++)
                    glyphs[i] = { path: r.varuint(), x: r.f32(), y: r.f32() };
                sink.fillPathRun(rule, glyphs);
                break;
            }
            case Op.CLEAR_RECT:
                sink.clearRect(r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.FILL_TEXT:
                sink.fillText(str(), r.f32(), r.f32(), r.f32());
                break;
            case Op.STROKE_TEXT:
                sink.strokeText(str(), r.f32(), r.f32(), r.f32());
                break;
            case Op.IMAGE:
                sink.image(r.varuint(), r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.IMAGE_SUB:
                sink.imageSub(r.varuint(), r.f32(), r.f32(), r.f32(), r.f32(), r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.SMOOTHING:
                sink.smoothing(r.u8() !== 0, r.u8());
                break;
            case Op.USE:
                sink.use(r.varuint());
                break;
            case Op.USE_AT:
                sink.useAt(r.varuint(), r.f32(), r.f32());
                break;
            case Op.GROUP_BEGIN:
                sink.groupBegin(r.f32(), r.u8(), r.f32(), r.f32(), r.f32(), r.f32());
                break;
            case Op.GROUP_END:
                sink.groupEnd();
                break;
            case Op.MASK_BEGIN:
                sink.maskBegin(r.u8(), r.u32(), r.bytesN(r.varuint()));
                break;
            case Op.MASK_END:
                sink.maskEnd();
                break;
            case Op.LINK:
                sink.link(r.f32(), r.f32(), r.f32(), r.f32(), str());
                break;
            case Op.MARK:
                sink.mark(r.u8(), str());
                break;
            case Op.EXT:
                sink.ext(r.bytesN(r.u32()));
                break;
            default:
                throw new BdfFormatError(`unknown opcode 0x${code.toString(16)} at ${r.pos - 1}`);
        }
    }
}
/** A sink that ignores everything; extend it and override what you need. */
export class NoopSink {
    save() { }
    restore() { }
    transform(_a, _b, _c, _d, _e, _f) { }
    translate(_x, _y) { }
    scale(_x, _y) { }
    clipPath(_path, _rule) { }
    clipRect(_x, _y, _w, _h) { }
    fillColor(_rgba) { }
    fillPaint(_paint) { }
    strokeColor(_rgba) { }
    strokePaint(_paint) { }
    line(_width, _cap, _join, _miter) { }
    dash(_segments, _offset) { }
    alpha(_a) { }
    blend(_mode) { }
    shadow(_rgba, _blur, _dx, _dy) { }
    filter(_css) { }
    font(_font, _size) { }
    textStyle(_align, _baseline, _dir, _letterSpacing) { }
    fillRect(_x, _y, _w, _h) { }
    strokeRect(_x, _y, _w, _h) { }
    fillPath(_path, _rule) { }
    strokePath(_path) { }
    fillPathAt(_path, _rule, _x, _y) { }
    fillPathRun(_rule, _glyphs) { }
    clearRect(_x, _y, _w, _h) { }
    fillText(_text, _x, _y, _advance) { }
    strokeText(_text, _x, _y, _advance) { }
    image(_img, _x, _y, _w, _h) { }
    imageSub(_img, _sx, _sy, _sw, _sh, _dx, _dy, _dw, _dh) { }
    smoothing(_enabled, _quality) { }
    use(_obj) { }
    useAt(_obj, _x, _y) { }
    groupBegin(_alpha, _blend, _x, _y, _w, _h) { }
    groupEnd() { }
    maskBegin(_kind, _backdrop, _transfer) { }
    maskEnd() { }
    link(_x, _y, _w, _h, _url) { }
    mark(_kind, _payload) { }
    ext(_payload) { }
}
/** Counts instructions by opcode name; useful for tests and tooling. */
export function opHistogram(o) {
    const counts = {};
    const sink = new Proxy(new NoopSink(), {
        get(_target, prop) {
            return (..._args) => {
                const name = String(prop);
                counts[name] = (counts[name] ?? 0) + 1;
            };
        },
    });
    walk(o, sink);
    return counts;
}
