import { domSvgRasterizer } from "./svg.js";
/** An error from the worker; code says when the document needs a password. */
export class BdfWorkerError extends Error {
    code;
    constructor(message, code) {
        super(message);
        this.code = code;
        this.name = "BdfWorkerError";
    }
}
/**
 * Main-thread handle to a rendering worker. It also draws the SVG images
 * the worker asks for, which workers cannot decode.
 */
export class BdfWorkerClient {
    worker;
    next = 1;
    pending = new Map();
    svg = domSvgRasterizer();
    constructor(worker) {
        this.worker = worker;
        worker.onmessage = (ev) => {
            if ("type" in ev.data && ev.data.type === "rasterize") {
                this.rasterize(ev.data);
                return;
            }
            const res = ev.data;
            const p = this.pending.get(res.id);
            if (!p)
                return;
            this.pending.delete(res.id);
            if (res.ok)
                p.resolve(res.result);
            else
                p.reject(new BdfWorkerError(res.error, res.code));
        };
    }
    async rasterize(req) {
        let res;
        try {
            if (!this.svg)
                throw new Error("no DOM to draw SVG images with");
            res = { rid: req.rid, ok: true, bitmap: await this.svg(req.hash, req.data, req.width, req.height) };
        }
        catch (e) {
            res = { rid: req.rid, ok: false, error: e instanceof Error ? e.message : String(e) };
        }
        this.worker.postMessage(res, res.ok ? [res.bitmap] : []);
    }
    call(req, transfer = []) {
        const id = this.next++;
        return new Promise((resolve, reject) => {
            this.pending.set(id, { resolve: resolve, reject });
            this.worker.postMessage({ id, ...req }, transfer);
        });
    }
    /**
     * Open a document. An encrypted one rejects with a BdfWorkerError whose
     * code is "password-required" (no password given) or "wrong-password";
     * the worker keeps it, so unlock() can try other passwords.
     */
    open(source, password, options) {
        return this.call({ type: "open", source, password, options }, source.kind === "buffer" ? [source.buffer] : []);
    }
    /** Try a password on the encrypted document the last open() left locked. */
    unlock(password) {
        return this.call({ type: "unlock", password });
    }
    /**
     * Put a page that a streamed conversion returned (a single-file bdf whose
     * only page is that page, with the parts it brings) in place of page
     * index of a view of the open document. The buffer is transferred.
     */
    addPage(view, page, buffer) {
        return this.call({ type: "addPage", view, page, buffer }, [buffer]);
    }
    /**
     * Swap in another document with the same views and pages, such as the
     * finished conversion of a streamed document; requests already running
     * finish on the old one.
     */
    replace(source) {
        return this.call({ type: "replace", source }, source.kind === "buffer" ? [source.buffer] : []);
    }
    page(view, page, scale, roles) {
        return this.call({ type: "page", view, page, scale, roles });
    }
    continuous(view, viewport, scale) {
        return this.call({ type: "continuous", view, viewport, scale });
    }
    sheet(view, viewport, scale) {
        return this.call({ type: "sheet", view, viewport, scale });
    }
    /** Text runs of a page in page units; advances are measured with the embedded fonts. */
    text(view, page) {
        return this.call({ type: "text", view, page });
    }
    /** Text runs of the continuous layout inside viewport, in viewport coordinates. */
    continuousText(view, viewport) {
        return this.call({ type: "continuousText", view, viewport });
    }
    /** Runs of a page with its structure and links (for accessible text layers), in page units. */
    content(view, page) {
        return this.call({ type: "content", view, page });
    }
    /** Content of the continuous layout inside viewport, in viewport coordinates. */
    continuousContent(view, viewport) {
        return this.call({ type: "continuousContent", view, viewport });
    }
    /**
     * Content of the sheet tiles that intersect viewport (or any of several
     * rectangles: the frozen panes and the scrolled region), in sheet
     * coordinates.
     */
    sheetContent(view, viewport) {
        return this.call({ type: "sheetContent", view, viewport });
    }
    search(view, query, options) {
        return this.call({ type: "search", view, query, options });
    }
    /** Rectangles for each hit, in page or sheet coordinates. */
    locate(view, hits) {
        return this.call({ type: "locate", view, hits });
    }
    /**
     * The music of a view (spec §4.4): its Standard MIDI File (for
     * MusicPlayer) and its cues; null when the view plays nothing.
     */
    play(view) {
        return this.call({ type: "play", view });
    }
    /**
     * The recording of a view (spec §4.4): the audio file as a blob (for
     * AudioPlayer) and its cues; null when the view plays none.
     */
    audio(view) {
        return this.call({ type: "audio", view });
    }
    close() {
        return this.call({ type: "close" });
    }
    terminate() {
        this.worker.terminate();
    }
}
