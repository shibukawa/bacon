import { BdfFormatError } from "./bytes.js";
import { NoopSink, UseLimits, walk } from "./object.js";
/** MARK kinds (docs/spec.md §7.8). */
export const Mark = {
    PARAGRAPH: 0, LINE: 1, CELL: 2, BOX: 3, ALT_TEXT: 4, WRAP: 5,
    HEADING: 6, LIST: 7, LIST_ITEM: 8, TABLE: 9, FIGURE: 10, END: 11, LANG: 12, BARCODE: 13, DATA: 14,
};
/** Separators between consecutive runs (docs/spec.md §7.9). */
export const Sep = { NONE: 0, SPACE: 1, BREAK: 2 };
/** Read the words of a PARAGRAPH, BOX or LIST payload (spec §7.8); unknown words are ignored. */
export function payloadWords(payload) {
    const out = {};
    for (const w of payload.split(/\s+/)) {
        if (w === "code")
            out.code = true;
        else if (w === "quote")
            out.quote = (out.quote ?? 0) + 1;
        else if (w === "bullet" || w === "ordered")
            out.list = w;
    }
    return out;
}
/** Parse a CELL payload: an A1 reference or range, optionally followed by " col" or " row". */
export function parseCellRef(payload) {
    const m = /^\s*([A-Za-z]+)(\d+)(?::([A-Za-z]+)(\d+))?(?:\s+(col|row))?\s*$/.exec(payload);
    if (!m)
        return undefined;
    const colOf = (s) => [...s.toUpperCase()].reduce((a, ch) => a * 26 + ch.charCodeAt(0) - 64, 0) - 1;
    const row = Number(m[2]) - 1, col = colOf(m[1]);
    if (row < 0)
        return undefined;
    const row2 = m[4] ? Number(m[4]) - 1 : row, col2 = m[3] ? colOf(m[3]) : col;
    const ref = { row, col, rows: Math.max(1, row2 - row + 1), cols: Math.max(1, col2 - col + 1) };
    if (m[5])
        ref.scope = m[5];
    return ref;
}
function mul(m, n) {
    return [
        m[0] * n[0] + m[2] * n[1],
        m[1] * n[0] + m[3] * n[1],
        m[0] * n[2] + m[2] * n[3],
        m[1] * n[2] + m[3] * n[3],
        m[0] * n[4] + m[2] * n[5] + m[4],
        m[1] * n[4] + m[3] * n[5] + m[5],
    ];
}
/** Bounding box of a rectangle moved by m. */
function boxOf(m, x, y, w, h) {
    let x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
    for (const [px, py] of [[x, y], [x + w, y], [x, y + h], [x + w, y + h]]) {
        const tx = m[0] * px + m[2] * py + m[4], ty = m[1] * px + m[3] * py + m[5];
        x0 = Math.min(x0, tx);
        y0 = Math.min(y0, ty);
        x1 = Math.max(x1, tx);
        y1 = Math.max(y1, ty);
    }
    return { x: x0, y: y0, w: x1 - x0, h: y1 - y0 };
}
function intersect(a, b) {
    if (!b)
        return a;
    const x0 = Math.max(a.x, b.x), y0 = Math.max(a.y, b.y);
    const x1 = Math.min(a.x + a.w, b.x + b.w), y1 = Math.min(a.y + a.h, b.y + b.h);
    return x1 >= x0 && y1 >= y0 ? { x: x0, y: y0, w: x1 - x0, h: y1 - y0 } : undefined;
}
function union(a, b) {
    if (!a)
        return b;
    const x0 = Math.min(a.x, b.x), y0 = Math.min(a.y, b.y);
    return { x: x0, y: y0, w: Math.max(a.x + a.w, b.x + b.w) - x0, h: Math.max(a.y + a.h, b.y + b.h) - y0 };
}
/** Bounding box of the control points of a path (arcs and ellipses by their extent). */
function pathBox(p) {
    let x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
    const add = (x, y) => { x0 = Math.min(x0, x); y0 = Math.min(y0, y); x1 = Math.max(x1, x); y1 = Math.max(y1, y); };
    const a = p.args;
    let i = 0;
    for (const v of p.verbs) {
        switch (v) {
            case 0:
            case 1:
                add(a[i], a[i + 1]);
                i += 2;
                break; // MOVE, LINE
            case 2:
                add(a[i], a[i + 1]);
                add(a[i + 2], a[i + 3]);
                i += 4;
                break; // QUAD
            case 3:
                add(a[i], a[i + 1]);
                add(a[i + 2], a[i + 3]);
                add(a[i + 4], a[i + 5]);
                i += 6;
                break; // CUBIC
            case 4: break; // CLOSE
            case 5:
                add(a[i], a[i + 1]);
                add(a[i] + a[i + 2], a[i + 1] + a[i + 3]);
                i += 4;
                break; // RECT
            case 6: {
                const r = Math.max(Math.abs(a[i + 2]), Math.abs(a[i + 3]));
                add(a[i] - r, a[i + 1] - r);
                add(a[i] + r, a[i + 1] + r);
                i += 8;
                break;
            } // ELLIPSE
            case 7:
                add(a[i], a[i + 1]);
                add(a[i + 2], a[i + 3]);
                i += 5;
                break; // ARC_TO
            case 8:
                add(a[i], a[i + 1]);
                add(a[i] + a[i + 2], a[i + 1] + a[i + 3]);
                i += 5;
                break; // ROUND_RECT
        }
    }
    return x1 >= x0 ? { x: x0, y: y0, w: x1 - x0, h: y1 - y0 } : undefined;
}
/**
 * Shared run list and MARK state across nested objects: separators, the
 * pending ALT_TEXT, and the structure (open containers, the current leaf,
 * the language), which run on through USE in walk order (spec §7.8).
 */
class Extraction {
    resolve;
    limits;
    runs = [];
    pending = Sep.NONE;
    hasMark = false;
    /** ALT_TEXT waiting for the drawing op it describes. */
    alt;
    nodes = [];
    links = [];
    /** Open containers, outermost first. */
    open = [];
    /** Leaf the next run joins (-1: start a new one). */
    leaf = -1;
    /** Leaf kind reserved by a leaf MARK for the next run. */
    reserved;
    lang = "";
    /** Open figures (their bounds grow with what is drawn). */
    figures = [];
    /** Where each open figure started, for figures that draw nothing. */
    origins = new Map();
    constructor(resolve, limits) {
        this.resolve = resolve;
        this.limits = limits;
    }
    mark(sep) {
        if (!this.hasMark || sep > this.pending)
            this.pending = sep;
        this.hasMark = true;
    }
    /** Emit an ALT_TEXT that no drawing op consumed, without a position. */
    flushAlt(st) {
        if (this.alt !== undefined) {
            const t = this.alt;
            this.alt = undefined;
            this.emit(t, 0, 0, 0, st, true);
        }
    }
    emit(text, x, y, advance, st, altText) {
        if (this.runs.length >= this.limits.maxRuns)
            throw new BdfFormatError("too many text runs");
        const m = st.m;
        const run = {
            text, advance, size: st.size, font: st.font, align: st.align, matrix: m, altText,
            x: m[0] * x + m[2] * y + m[4], y: m[1] * x + m[3] * y + m[5],
            sep: Sep.NONE, ordinal: this.runs.length,
        };
        if (this.hasMark)
            run.sep = this.pending;
        else if (this.runs.length)
            run.sep = guessSep(this.runs[this.runs.length - 1], run);
        this.pending = Sep.NONE;
        this.hasMark = false;
        run.node = this.leafNode();
        if (this.lang)
            run.lang = this.lang;
        if (this.figures.length) {
            const w = advance > 0 ? advance : st.size * text.length * 0.5;
            const anchor = st.align === 1 ? -w : st.align === 2 ? -w / 2 : 0;
            this.grow(boxOf(m, x + anchor, y - st.size * 0.8, w, st.size), st.clip);
        }
        this.runs.push(run);
    }
    top() { return this.open.length ? this.open[this.open.length - 1] : -1; }
    topKind() { const t = this.top(); return t >= 0 ? this.nodes[t].kind : undefined; }
    add(n) {
        this.nodes.push(n);
        return this.nodes.length - 1;
    }
    /** The leaf of the next run, created from the reserved kind or implicitly. */
    leafNode() {
        if (this.leaf >= 0 && !this.reserved)
            return this.leaf;
        const r = this.reserved;
        this.reserved = undefined;
        // runs directly in a list form an implicit item, in a table its caption
        if (this.topKind() === "list")
            this.openNode({ kind: "item" });
        const parent = this.top();
        if (this.topKind() === "table")
            this.leaf = this.add({ kind: "caption", parent });
        else
            this.leaf = this.add({ ...(r ?? { kind: "paragraph" }), parent });
        return this.leaf;
    }
    openNode(t, st) {
        const i = this.add({ ...t, parent: this.top() });
        this.open.push(i);
        this.leaf = -1;
        this.reserved = undefined;
        if (t.kind === "figure") {
            this.figures.push(i);
            this.origins.set(i, { x: st?.m[4] ?? 0, y: st?.m[5] ?? 0, w: 0, h: 0 });
        }
        return i;
    }
    closeTop() {
        const i = this.open.pop();
        this.leaf = -1;
        this.reserved = undefined;
        if (i === undefined || this.nodes[i].kind !== "figure")
            return;
        this.figures = this.figures.filter((f) => f !== i);
        this.nodes[i].bounds ??= this.origins.get(i);
        this.origins.delete(i);
    }
    closeAll() { while (this.open.length)
        this.closeTop(); }
    /** Apply a structure MARK (spec §7.8). */
    structure(kind, payload, st) {
        switch (kind) {
            case Mark.PARAGRAPH:
            case Mark.BOX:
                this.reserved = { kind: "paragraph", ...payloadWords(payload) };
                break;
            case Mark.HEADING: {
                const level = Number(payload.trim().split(/\s+/)[0]);
                this.reserved = Number.isInteger(level) && level >= 1 && level <= 6 ? { kind: "heading", level } : { kind: "heading" };
                break;
            }
            case Mark.LIST:
                this.openNode({ kind: "list", ...payloadWords(payload) });
                break;
            case Mark.LIST_ITEM:
                if (this.topKind() === "item")
                    this.closeTop();
                if (this.topKind() === "list")
                    this.openNode({ kind: "item" });
                else
                    this.reserved = { kind: "paragraph" };
                break;
            case Mark.TABLE:
                this.openNode({ kind: "table" });
                break;
            case Mark.CELL: {
                const ref = parseCellRef(payload);
                if (this.topKind() === "cell")
                    this.closeTop();
                if (this.topKind() === "table")
                    this.openNode({ kind: "cell", ...ref });
                else
                    this.reserved = { kind: "cell", ...ref };
                break;
            }
            case Mark.FIGURE:
                this.openNode({ kind: "figure", alt: payload }, st);
                break;
            case Mark.END: {
                const k = this.topKind();
                if (k === "item" || k === "cell")
                    this.closeTop();
                if (this.open.length)
                    this.closeTop();
                break;
            }
        }
    }
    /** Add a drawn area to the open figures. */
    grow(box, clip) {
        const b = box && intersect(box, clip);
        if (!b)
            return;
        for (const f of this.figures)
            this.nodes[f].bounds = union(this.nodes[f].bounds, b);
    }
    /** Name the table of the innermost open figure. */
    data(id) {
        const f = this.figures[this.figures.length - 1];
        if (f !== undefined)
            this.nodes[f].data = id;
    }
    link(x, y, w, h, url, m) {
        this.links.push({ ...boxOf(m, x, y, w, h), url, after: this.runs.length - 1, node: this.leaf >= 0 ? this.leaf : this.top() });
    }
}
/** Estimate the separator between runs that carry no MARK information. */
export function guessSep(prev, cur) {
    const size = prev.size > 0 ? prev.size : 10;
    if (Math.abs(cur.y - prev.y) > size * 0.5)
        return Sep.SPACE;
    const end = prev.x + prev.advance;
    if (prev.advance === 0 || cur.x - end > Math.fround(0.2) * size)
        return Sep.SPACE;
    return Sep.NONE;
}
class TextSink extends NoopSink {
    ex;
    obj;
    depth;
    reused;
    stack = [];
    st;
    masking = 0; // inside MASK_BEGIN … MASK_END: a soft mask, not content
    /** depth: of the object in the objects that draw it (0: a top-level one); reused: its instructions are read again. */
    constructor(ex, obj, m, clip, depth = 0, reused = false) {
        super();
        this.ex = ex;
        this.obj = obj;
        this.depth = depth;
        this.reused = reused;
        this.st = { m, font: undefined, size: 10, align: 0, clip };
    }
    save() { this.stack.push({ ...this.st }); }
    restore() { this.st = this.stack.pop() ?? this.st; }
    transform(a, b, c, d, e, f) { this.st.m = mul(this.st.m, [a, b, c, d, e, f]); }
    translate(x, y) { this.transform(1, 0, 0, 1, x, y); }
    scale(x, y) { this.transform(x, 0, 0, y, 0, 0); }
    font(font, size) { this.st.font = this.obj.fonts[font]; this.st.size = size; }
    textStyle(align) { this.st.align = align; }
    maskBegin() { this.save(); this.masking++; }
    maskEnd() { if (this.masking) {
        this.masking--;
        this.restore();
    } }
    mark(kind, payload) {
        if (this.masking)
            return;
        switch (kind) {
            case Mark.LINE:
                this.ex.flushAlt(this.st);
                this.ex.mark(Sep.SPACE);
                break;
            case Mark.PARAGRAPH:
            case Mark.CELL:
            case Mark.BOX:
            case Mark.HEADING:
            case Mark.LIST:
            case Mark.LIST_ITEM:
            case Mark.TABLE:
            case Mark.FIGURE:
            case Mark.END:
                this.ex.flushAlt(this.st);
                this.ex.mark(Sep.BREAK);
                this.ex.structure(kind, payload, this.st);
                break;
            case Mark.ALT_TEXT:
                this.ex.flushAlt(this.st);
                this.ex.alt = payload;
                break;
            case Mark.WRAP:
                this.ex.flushAlt(this.st);
                this.ex.mark(Sep.NONE);
                break;
            // no separator, and a pending ALT_TEXT still belongs to the next drawing op
            case Mark.LANG:
                this.ex.lang = payload;
                break;
            case Mark.DATA:
                this.ex.data(payload);
                break;
        }
    }
    link(x, y, w, h, url) { if (!this.masking)
        this.ex.link(x, y, w, h, url, this.st.m); }
    // --- figure bounds: only computed while a figure is open ---
    path(i) {
        const p = this.obj.paths[i];
        return p && "inline" in p ? p.inline : undefined;
    }
    grow(x, y, w, h) {
        if (this.ex.figures.length && !this.masking)
            this.ex.grow(boxOf(this.st.m, x, y, w, h), this.st.clip);
    }
    growPath(i, dx = 0, dy = 0) {
        if (!this.ex.figures.length)
            return;
        const b = this.path(i) && pathBox(this.path(i));
        if (b)
            this.grow(b.x + dx, b.y + dy, b.w, b.h);
    }
    clipRect(x, y, w, h) { this.st.clip = intersect(boxOf(this.st.m, x, y, w, h), this.st.clip) ?? { x: 0, y: 0, w: 0, h: 0 }; }
    clipPath(path) {
        const b = this.path(path) && pathBox(this.path(path));
        if (b)
            this.st.clip = intersect(boxOf(this.st.m, b.x, b.y, b.w, b.h), this.st.clip) ?? { x: 0, y: 0, w: 0, h: 0 };
    }
    fillRect(x, y, w, h) { this.grow(x, y, w, h); }
    strokeRect(x, y, w, h) { this.grow(x, y, w, h); }
    fillPath(path) { this.growPath(path); }
    strokePath(path) { this.growPath(path); }
    image(_img, x, y, w, h) { this.grow(x, y, w, h); }
    imageSub(_img, _sx, _sy, _sw, _sh, dx, dy, dw, dh) { this.grow(dx, dy, dw, dh); }
    /** The drawing op right after ALT_TEXT renders that text; returns true when consumed. */
    takeAlt(x, y, advance) {
        if (this.ex.alt === undefined || this.masking)
            return false;
        const t = this.ex.alt;
        this.ex.alt = undefined;
        this.ex.emit(t, x, y, advance, this.st, true);
        return true;
    }
    fillText(text, x, y, advance) { if (!this.masking && !this.takeAlt(x, y, advance))
        this.ex.emit(text, x, y, advance, this.st, false); }
    strokeText(text, x, y, advance) { if (!this.masking && !this.takeAlt(x, y, advance))
        this.ex.emit(text, x, y, advance, this.st, false); }
    fillPathAt(path, _rule, x, y) {
        this.growPath(path, x, y);
        this.takeAlt(x, y, 0);
    }
    fillPathRun(_rule, glyphs) {
        for (const g of glyphs)
            this.growPath(g.path, g.x, g.y);
        this.takeAlt(glyphs[0]?.x ?? 0, glyphs[0]?.y ?? 0, 0);
    }
    use(obj) { this.useAt(obj, 0, 0); }
    useAt(obj, x, y) {
        if (this.masking)
            return;
        const hash = this.obj.objects[obj];
        const child = this.ex.resolve(hash);
        // a child counts as walked from here on, whatever is made of it (as in the Go reader)
        const again = child !== undefined && this.ex.limits.enter(hash);
        if (this.ex.alt !== undefined) {
            // text drawn by the child: it spans the child's bbox along the
            // baseline, and its extent still counts for a figure
            if (child && this.ex.figures.length)
                this.grow(child.bbox.x + x, child.bbox.y + y, child.bbox.w, child.bbox.h);
            this.takeAlt(x + (child?.bbox.x ?? 0), y, child?.bbox.w ?? 0);
            return;
        }
        if (!child)
            return;
        this.ex.limits.descend(this.depth);
        const reused = this.reused || again;
        const sink = new TextSink(this.ex, child, mul(this.st.m, [1, 0, 0, 1, x, y]), this.st.clip, this.depth + 1, reused);
        walk(child, sink, reused ? this.ex.limits.count : undefined);
    }
}
function extract(obj, resolve, matrix, limits = new UseLimits()) {
    const ex = new Extraction(resolve, limits);
    walk(obj, new TextSink(ex, obj, matrix));
    ex.flushAlt({ m: matrix, font: undefined, size: 10, align: 0 });
    ex.closeAll();
    return ex;
}
/**
 * Extract text runs from an object (and the objects it USEs) in the space
 * defined by matrix. resolve must return already-loaded child objects.
 * The order and ordinals match the Go extractor and the text index part.
 *
 * The objects may not draw each other deeper than MAX_USE_DEPTH, nor read
 * more than MAX_REUSED_INSTRUCTIONS from objects that are drawn again, nor
 * hold more than MAX_TEXT_RUNS runs: BdfFormatError is thrown. limits counts
 * across the top-level objects it is given for (default: this one alone).
 */
export function extractText(obj, resolve, matrix = [1, 0, 0, 1, 0, 0], limits) {
    return extract(obj, resolve, matrix, limits).runs;
}
/**
 * Extract the runs of an object together with its structure (headings,
 * lists, tables, figures; MARK kinds of spec §7.8) and its links, for
 * accessible text layers. The runs are the same as extractText's, and so
 * are the limits.
 */
export function extractContent(obj, resolve, matrix = [1, 0, 0, 1, 0, 0], limits) {
    const ex = extract(obj, resolve, matrix, limits);
    return { runs: ex.runs, nodes: ex.nodes, links: ex.links };
}
