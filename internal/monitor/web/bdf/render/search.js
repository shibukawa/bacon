import { TextSearch, extractText, tileSize } from "../core/index.js";
import { fontString } from "./resources.js";
/**
 * Search inside a document's views and locate hits as rectangles.
 * Hit location needs the object that drew the text, so it is lazy.
 *
 * prepare loads an object with what measuring its text needs: its fonts,
 * where measure measures with the fonts a renderer loads
 * (ResourceCache.prepareText). By default the objects alone are loaded, and
 * text in embedded fonts that nothing has loaded is measured in another font.
 */
export class DocumentSearch {
    doc;
    measure;
    indexes = new Map();
    runs = new Map();
    prepare;
    constructor(doc, measure, prepare) {
        this.doc = doc;
        this.measure = measure;
        this.prepare = prepare ?? ((hash) => doc.ensure(hash));
    }
    index(view) {
        let p = this.indexes.get(view.id);
        if (!p) {
            p = this.doc.textIndex(view).then((runs) => new TextSearch(runs));
            this.indexes.set(view.id, p);
        }
        return p;
    }
    /** Drop the index of a view whose pages changed; the next search builds it again. */
    forget(view) {
        this.indexes.delete(view.id);
    }
    async search(view, query, opts) {
        return (await this.index(view)).search(query, opts);
    }
    /** The searchable plain text of a view. */
    async text(view) {
        return (await this.index(view)).text;
    }
    objectFor(view, a, b) {
        if (view.kind === "sheet")
            return view.tiles?.[`${a},${b}`];
        return view.pages?.[a]?.layers[b]?.obj;
    }
    async runsOf(hash) {
        let runs = this.runs.get(hash);
        if (!runs) {
            const obj = await this.prepare(hash);
            runs = extractText(obj, (h) => this.doc.objectSync(h));
            this.runs.set(hash, runs);
        }
        return runs;
    }
    /** Rectangles covering a hit, in page coordinates (or sheet coordinates for sheets). */
    async locate(view, hit) {
        const out = [];
        const tile = tileSize(view);
        for (const seg of hit.segments) {
            const hash = this.objectFor(view, seg.a, seg.b);
            if (!hash)
                continue;
            const run = (await this.runsOf(hash))[seg.ordinal];
            if (!run || !hasExtent(run))
                continue;
            const r = runRect(run, seg.start, seg.end, this.measure);
            if (!r)
                continue;
            if (view.kind === "sheet") {
                r.x += seg.a * tile;
                r.y += seg.b * tile;
            }
            out.push({ ...r, a: seg.a, b: seg.b });
        }
        return out;
    }
}
/**
 * Whether the extent of a run's text is known: text drawn with a font, or an
 * ALT_TEXT that stands for such a drawing (a ligature). An ALT_TEXT for paths
 * or a child object has only an anchor; the font state it carries did not
 * draw it.
 */
export function hasExtent(run) {
    return run.font !== undefined && (!run.altText || run.advance > 0);
}
/** Bounding box of text[start:end] of a run, in the run's coordinate space. */
export function runRect(run, start, end, measure) {
    if (!run.font)
        return undefined;
    const font = fontString(run.font, run.size);
    const full = measure(font, run.text);
    const width = run.advance > 0 ? run.advance : full;
    const scale = run.advance > 0 && full > 0 ? run.advance / full : 1;
    const w1 = measure(font, run.text.slice(0, start)) * scale;
    const w2 = measure(font, run.text.slice(0, end)) * scale;
    const anchor = run.align === 1 ? -width : run.align === 2 ? -width / 2 : 0;
    const m = run.matrix;
    // Local offsets relative to the anchor, before the run's transform.
    const xs = [anchor + w1, anchor + w2];
    const ys = [-run.size * 0.8, run.size * 0.2];
    let x0 = Infinity, y0 = Infinity, x1 = -Infinity, y1 = -Infinity;
    for (const dx of xs)
        for (const dy of ys) {
            const px = m[0] * dx + m[2] * dy + run.x;
            const py = m[1] * dx + m[3] * dy + run.y;
            x0 = Math.min(x0, px);
            y0 = Math.min(y0, py);
            x1 = Math.max(x1, px);
            y1 = Math.max(y1, py);
        }
    return { x: x0, y: y0, w: x1 - x0, h: y1 - y0 };
}
