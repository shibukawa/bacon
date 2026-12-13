import { tileSize } from "../core/index.js";
import { createRenderWorker, FindBar, FindHits, findKey } from "../render/index.js";
/**
 * A document surface: page placement, scrolling and rendering. The host owns
 * its toolbar, file picker, view tabs and lightbox close control.
 */
export class Viewer extends EventTarget {
    host;
    stage;
    surface;
    renderer;
    owned;
    observer;
    resize;
    generation = 0;
    sheetFrame = 0;
    documentSerial = 0;
    activeStream;
    manifest;
    current;
    layout;
    musicMode;
    mode;
    zoom;
    musicRenderer;
    /** The hits of the search shown (they are located as their pages are drawn), and the one shown. */
    found;
    hit = -1;
    /** Bumped by each search: a hit located for an earlier one is not gone to. */
    findTurn = 0;
    /** Pages came (a streamed conversion) since the search: it is run again before it goes on. */
    findStale = false;
    /** The document's pages come as they are read (segments): a search covers those that came. */
    partial = false;
    bar;
    findKeys;
    /** The page frames near the visible area: their hits are drawn. */
    near = new Set();
    sheetMark;
    constructor(host, options = {}) {
        super();
        this.host = host;
        this.mode = options.mode ?? "embedded";
        this.layout = options.layout ?? "single";
        this.musicMode = options.musicMode ?? "score";
        this.zoom = options.zoom ?? 1;
        this.musicRenderer = options.music;
        if (this.musicMode === "piano-roll" && !this.musicRenderer)
            throw new Error("piano roll requires @bdfkit/viewer/music");
        this.renderer = options.renderer ?? createRenderWorker();
        this.owned = !options.renderer;
        this.surface = document.createElement("div");
        this.surface.style.cssText = this.mode === "lightbox"
            ? "position:fixed;inset:0;z-index:2147483647;background:#000b;display:none;padding:3vmin;box-sizing:border-box"
            : "width:100%;height:100%;min-height:0;box-sizing:border-box";
        this.stage = document.createElement("div");
        this.stage.style.cssText = "width:100%;height:100%;overflow:auto;box-sizing:border-box;overscroll-behavior:contain";
        this.stage.setAttribute("role", "region");
        this.stage.setAttribute("aria-label", "Document pages");
        // the keys go to the pages once they are clicked: scrolling, and the find shortcut
        this.stage.tabIndex = 0;
        // what the find bar is placed in: the area of the pages
        const box = document.createElement("div");
        box.style.cssText = "position:relative;width:100%;height:100%;min-height:0";
        box.append(this.stage);
        this.surface.append(box);
        host.append(this.surface);
        const find = options.find ?? (this.mode === "lightbox" ? "page" : "focus");
        if (find) {
            this.bar = new FindBar({
                labels: options.findLabels,
                onFind: (query, step) => { void this.find(query, step).catch((error) => this.fail(error)); },
                onClose: () => {
                    this.dropFind();
                    this.stage.focus({ preventScroll: true });
                },
            });
            box.append(this.bar.element);
            this.findKeys = find === "page" ? document : this.surface;
            this.findKeys.addEventListener("keydown", this.onFindKey);
        }
        this.resize = new ResizeObserver(() => {
            if (this.current?.kind === "sheet")
                this.scheduleSheet();
        });
        this.resize.observe(this.stage);
    }
    /** In lightbox mode, the host decides when to open and close the surface. */
    show() { if (this.mode === "lightbox")
        this.surface.style.display = "block"; }
    hide() { if (this.mode === "lightbox")
        this.surface.style.display = "none"; }
    async open(source, password) {
        ++this.documentSerial;
        this.cancelStream();
        const generation = ++this.generation;
        this.clear();
        this.dropFind();
        this.bar?.reset();
        await this.renderer.close();
        this.partial = source.kind === "segments";
        const manifest = await this.renderer.open(source, password);
        if (generation !== this.generation)
            return manifest;
        this.manifest = manifest;
        this.setView(manifest.views[0]?.id);
        this.dispatchEvent(new CustomEvent("documentchange", { detail: manifest }));
        return manifest;
    }
    /** Show the outline immediately for streaming formats, then fill its pages. */
    async openFile(converter, data, options = {}) {
        const streamed = converter.open && converter.page && converter.finish && converter.close;
        if (!streamed) {
            const result = await converter.convert(data, options);
            return this.open({ kind: "buffer", buffer: toBuffer(result.bdf) });
        }
        const opened = await converter.open(data, options);
        const manifest = await this.open({ kind: "buffer", buffer: toBuffer(opened.bdf) });
        if (opened.pages > 0 && opened.stream !== undefined) {
            const serial = this.documentSerial;
            this.activeStream = { converter, id: opened.stream };
            void this.fillPages(converter, opened.stream, opened.pages, manifest.views[0]?.id, serial);
        }
        return manifest;
    }
    async fillPages(converter, stream, pages, viewId, serial) {
        if (!viewId) {
            this.cancelStream();
            return;
        }
        try {
            for (let index = 0; index < pages; index++) {
                if (serial !== this.documentSerial)
                    return;
                const part = await converter.page(stream, index);
                if (serial !== this.documentSerial)
                    return;
                await this.renderer.addPage(viewId, index, toBuffer(part.bdf));
                // the text of the page came with it
                this.findStale = true;
                const frame = this.stage.querySelector(`[data-bdf-page="${index}"]`);
                const canvas = frame?.querySelector("canvas");
                if (canvas) {
                    canvas.dataset.loaded = "";
                    const area = this.stage.getBoundingClientRect(), rect = frame.getBoundingClientRect();
                    if (this.current?.id === viewId && rect.bottom >= area.top - 600 && rect.top <= area.bottom + 600) {
                        void this.renderPage(this.current, index, canvas, this.generation);
                    }
                }
                this.dispatchEvent(new CustomEvent("conversionprogress", { detail: { page: index, pages } }));
            }
            if (serial !== this.documentSerial)
                return;
            const whole = await converter.finish(stream);
            if (serial !== this.documentSerial)
                return;
            const manifest = await this.renderer.replace({ kind: "buffer", buffer: toBuffer(whole.bdf) });
            if (serial === this.documentSerial) {
                this.manifest = manifest;
                this.current = manifest.views.find((view) => view.id === this.current?.id);
                this.dispatchEvent(new CustomEvent("conversiondone", { detail: manifest }));
                // a search that ran meanwhile covered the pages converted by then: its count and marks follow, the pages stay where they are
                if (this.found?.query && this.findStale)
                    void this.runFind(this.found.query, 0, false).catch((error) => this.fail(error));
            }
        }
        catch (error) {
            if (serial === this.documentSerial)
                this.fail(error);
        }
        finally {
            if (this.activeStream?.id === stream)
                this.activeStream = undefined;
            void converter.close(stream).catch(() => { });
        }
    }
    cancelStream() {
        if (!this.activeStream)
            return;
        const { converter, id } = this.activeStream;
        this.activeStream = undefined;
        void converter.close?.(id)?.catch(() => { });
    }
    get document() { return this.manifest; }
    get view() { return this.current; }
    get pageLayout() { return this.layout; }
    setView(id) {
        const view = this.manifest?.views.find((item) => item.id === id);
        const other = view?.id !== this.current?.id;
        if (other)
            this.dropFind();
        if (!view) {
            this.clear();
            this.current = undefined;
            return;
        }
        this.current = view;
        this.draw();
        this.dispatchEvent(new CustomEvent("viewchange", { detail: view }));
        // the find bar goes on with its query in the view that came
        if (other && this.bar?.shown && this.bar.query)
            void this.find(this.bar.query, 0).catch((error) => this.fail(error));
    }
    setLayout(layout) { this.layout = layout; this.draw(); }
    setMusicMode(mode) {
        if (mode === "piano-roll" && !this.musicRenderer)
            throw new Error("piano roll requires @bdfkit/viewer/music");
        this.musicMode = mode;
        if (this.current && !this.searchable(this.current))
            this.clearFind();
        this.draw();
    }
    setZoom(zoom) {
        if (!Number.isFinite(zoom) || zoom <= 0 || zoom > 8)
            throw new RangeError("zoom must be in (0, 8]");
        this.zoom = zoom;
        this.draw();
    }
    scrollToPage(index) {
        this.stage.querySelector(`[data-bdf-page="${index}"]`)?.scrollIntoView({ block: "start" });
    }
    /**
     * Search the text of the view shown, all of it, and show a match: of
     * another query, the first one on the page being read or after it (step
     * -1: the last one before it); of the same query again, the next one
     * (step -1: the one before; 0: the same one). The matches are marked on
     * the pages and the one shown is scrolled to. An empty query clears the
     * search. A "findchange" event carries what was found, as the result does.
     */
    find(query, step = 1) {
        return this.runFind(query, step, true);
    }
    async runFind(query, step, reveal) {
        const view = this.current;
        if (!view || !this.searchable(view))
            return { query, index: -1, total: 0, more: false };
        const turn = ++this.findTurn;
        let found = this.found;
        // a document whose pages come as they are read is searched anew each time: more of them may have come
        if (!found || query !== found.query || this.findStale || this.partial) {
            // the same query over more pages goes on from the match it was at
            const at = found?.query === query ? found.hits[this.hit]?.segments[0] : undefined;
            this.findStale = false;
            found = await FindHits.search(this.renderer, view, query);
            // another search, view or document came meanwhile
            if (turn !== this.findTurn)
                return this.findState(found, -1);
            this.found = found;
            const n = found.length, start = found.from(this.reading());
            const same = at ? found.hits.findIndex(({ segments: [s] }) => s.a === at.a && s.b === at.b && s.ordinal === at.ordinal && s.start === at.start) : -1;
            this.hit = !n ? -1 : same >= 0 ? (same + step + n) % n : step < 0 ? (start - 1 + n) % n : start;
        }
        else if (found.length) {
            this.hit = (this.hit + step + found.length) % found.length;
        }
        const state = this.findState(found, this.hit);
        const hit = found.hits[this.hit];
        this.bar?.result(query.trim() ? {
            ...state,
            detail: hit && `${view.kind === "sheet" || view.kind === "scroll" ? "" : `page ${hit.segments[0].a + 1}: `}${hit.context.replace(/ ⏎ /g, " ")}`,
        } : undefined);
        this.markHits();
        this.dispatchEvent(new CustomEvent("findchange", { detail: state }));
        // where the match is on its page is known once the page is read
        const rect = this.hit < 0 || !reveal ? undefined : (await found.locateHit(this.hit))[0];
        if (turn !== this.findTurn || !rect)
            return state;
        this.markHits();
        this.reveal(view, rect);
        return state;
    }
    /** Show the find bar, as the find shortcut does (nothing with find: false, or when there is no text to search). */
    openFind() {
        const bar = this.bar;
        if (!bar || !this.current || !this.searchable(this.current))
            return;
        bar.open();
        // the bar opens with the query it had: its matches are shown again
        if (bar.query && !this.found)
            void this.find(bar.query, 0).catch((error) => this.fail(error));
    }
    /** End the search: the matches are no longer marked, and the find bar closes. */
    clearFind() {
        this.dropFind();
        this.bar?.reset();
    }
    findState(found, index) {
        return { query: found.query, index, total: found.length, more: found.more };
    }
    /** Pages have text to search; a piano roll (see draw) has none. */
    searchable(view) {
        return !(this.musicMode === "piano-roll" && view.play?.seq && this.musicRenderer);
    }
    /**
     * A failure outside a call the host awaits (a page that does not draw or
     * convert): the "error" event. It goes to the console too, so that a
     * host that does not listen is not left with a blank page and no word
     * of it, unless a listener calls preventDefault().
     */
    fail(error) {
        if (this.dispatchEvent(new CustomEvent("error", { detail: error, cancelable: true })))
            console.error("bdf viewer:", error);
    }
    /** Forget the search and its marks, and tell the host when there was one; the find bar stays as it is. */
    dropFind() {
        const searched = !!this.found?.query;
        ++this.findTurn;
        this.found = undefined;
        this.hit = -1;
        this.findStale = false;
        this.bar?.result();
        this.markHits();
        if (searched)
            this.dispatchEvent(new CustomEvent("findchange", { detail: { query: "", index: -1, total: 0, more: false } }));
    }
    /** The find shortcuts: the bar opens, and while it is shown the next and previous match keys are its own. */
    onFindKey = (e) => {
        const bar = this.bar, key = findKey(e);
        if (!bar || !key || e.defaultPrevented || !this.current || !this.searchable(this.current))
            return;
        // a lightbox that is not shown has no part in the page
        if (this.mode === "lightbox" && this.surface.style.display === "none")
            return;
        if (key === "open") {
            // pressed again in the field, the shortcut is the browser's: its own search stays at hand
            if (bar.shown && bar.focused)
                return;
            e.preventDefault();
            this.openFind();
        }
        else if (bar.shown && bar.query) {
            e.preventDefault();
            void this.find(bar.query, key === "next" ? 1 : -1).catch((error) => this.fail(error));
        }
    };
    /** Where a search starts: the first page that reaches into the visible area. */
    reading() {
        const top = this.stage.getBoundingClientRect().top;
        let page = Infinity;
        for (const frame of this.near) {
            if (frame.getBoundingClientRect().bottom > top)
                page = Math.min(page, Number(frame.dataset.bdfPage));
        }
        return Number.isFinite(page) ? page : 0;
    }
    /** Mark the matches anew on the pages near the visible area, or on the sheet. */
    markHits() {
        for (const frame of this.near)
            this.markFrame(frame);
        this.sheetMark?.();
    }
    hitBox(rect, current) {
        const box = document.createElement("div");
        box.style.cssText = `position:absolute;left:${rect.x * this.zoom}px;top:${rect.y * this.zoom}px;width:${rect.w * this.zoom}px;height:${rect.h * this.zoom}px;border-radius:2px;`
            + (current ? "background:rgba(255,120,0,.5);outline:1px solid #c04000" : "background:rgba(255,210,0,.45);outline:1px solid rgba(200,140,0,.8)");
        return box;
    }
    /** A layer of marks over a page or a sheet; the colors stay as they are in forced colors, where a background would hide the text. */
    hitLayer() {
        const layer = document.createElement("div");
        layer.dataset.bdfHits = "";
        layer.style.cssText = "position:absolute;left:0;top:0;width:100%;height:100%;pointer-events:none;forced-color-adjust:none";
        return layer;
    }
    /** Mark the matches on a page; those not located yet are marked once they are. */
    markFrame(frame) {
        frame.querySelector("[data-bdf-hits]")?.remove();
        const found = this.found;
        if (!found?.length)
            return;
        const page = Number(frame.dataset.bdfPage);
        const layer = this.hitLayer();
        found.each((rect, i) => { if (rect.a === page)
            layer.append(this.hitBox(rect, i === this.hit)); });
        if (layer.childElementCount)
            frame.append(layer);
        found.locate([page]).then((some) => {
            if (some && found === this.found && this.near.has(frame))
                this.markFrame(frame);
        }).catch((error) => this.fail(error));
    }
    /** Bring a located match into view. */
    reveal(view, rect) {
        const stage = this.stage;
        if (view.kind === "sheet") {
            stage.scrollTo({ left: Math.max(0, rect.x * this.zoom - stage.clientWidth / 2), top: Math.max(0, rect.y * this.zoom - stage.clientHeight / 2) });
            return;
        }
        const frame = stage.querySelector(`[data-bdf-page="${rect.a}"]`);
        if (!frame)
            return;
        const area = stage.getBoundingClientRect(), at = frame.getBoundingClientRect();
        const x = at.left - area.left + rect.x * this.zoom, y = at.top - area.top + rect.y * this.zoom;
        // sideways only when the match is out of sight (a page wider than the viewer)
        const aside = x < 0 || x + rect.w * this.zoom > stage.clientWidth;
        stage.scrollTo({
            top: Math.max(0, stage.scrollTop + y - stage.clientHeight / 3),
            left: aside ? Math.max(0, stage.scrollLeft + x - stage.clientWidth / 2) : stage.scrollLeft,
        });
    }
    clear() {
        this.observer?.disconnect();
        this.observer = undefined;
        cancelAnimationFrame(this.sheetFrame);
        this.stage.onscroll = null;
        this.sheetDraw = undefined;
        this.sheetMark = undefined;
        this.near.clear();
        this.stage.replaceChildren();
    }
    draw() {
        this.clear();
        const view = this.current;
        if (!view)
            return;
        const generation = ++this.generation;
        if (view.kind === "sheet")
            this.drawSheet(view, generation);
        else if (this.musicMode === "piano-roll" && view.play?.seq && this.musicRenderer) {
            void this.musicRenderer({ stage: this.stage, renderer: this.renderer, view, zoom: this.zoom, isCurrent: () => generation === this.generation })
                .catch((error) => this.fail(error));
        }
        else
            this.drawPages(view, generation);
    }
    drawPages(view, generation) {
        const pages = view.pages ?? [];
        const spread = this.layout === "spread" && view.kind !== "scroll";
        const gap = this.layout === "continuous" || view.kind === "scroll" ? 0 : 16;
        this.stage.style.background = "#e8e8e8";
        this.observer = new IntersectionObserver((entries) => {
            for (const entry of entries) {
                const canvas = entry.target.querySelector("canvas");
                const frame = entry.target;
                const index = Number(frame.dataset.bdfPage);
                if (entry.isIntersecting) {
                    void this.renderPage(view, index, canvas, generation);
                    if (!this.near.has(frame)) {
                        this.near.add(frame);
                        this.markFrame(frame);
                    }
                }
                else {
                    if (canvas.width) {
                        canvas.width = canvas.height = 0;
                        canvas.dataset.loaded = "";
                    }
                    this.near.delete(frame);
                    frame.querySelector("[data-bdf-hits]")?.remove();
                }
            }
        }, { root: this.stage, rootMargin: "600px" });
        let row;
        pages.forEach((page, index) => {
            if (!spread || index % 2 === 0) {
                row = document.createElement("div");
                // as wide as its pages when they are wider than the viewer: centered pages that overflow could not be scrolled to on the left
                row.style.cssText = `display:flex;justify-content:center;align-items:flex-start;gap:${gap}px;margin-bottom:${gap}px;width:max-content;min-width:100%;`;
                if (spread && view.direction === "rtl")
                    row.style.flexDirection = "row-reverse";
                this.stage.append(row);
            }
            const frame = document.createElement("div");
            frame.dataset.bdfPage = String(index);
            frame.style.cssText = `position:relative;flex:none;width:${page.w * this.zoom}px;height:${page.h * this.zoom}px;background:white;`;
            const canvas = document.createElement("canvas");
            canvas.style.cssText = "display:block;width:100%;height:100%";
            frame.append(canvas);
            row.append(frame);
            this.observer.observe(frame);
        });
    }
    async renderPage(view, index, canvas, generation) {
        if (canvas.dataset.loaded)
            return;
        canvas.dataset.loaded = "loading";
        const request = String(Number(canvas.dataset.renderRequest ?? "0") + 1);
        canvas.dataset.renderRequest = request;
        try {
            const bitmap = await this.renderer.page(view.id, index, this.zoom * devicePixelRatio);
            if (generation !== this.generation || !canvas.isConnected || canvas.dataset.renderRequest !== request) {
                bitmap.close();
                return;
            }
            canvas.width = bitmap.width;
            canvas.height = bitmap.height;
            canvas.getContext("2d").drawImage(bitmap, 0, 0);
            bitmap.close();
            canvas.dataset.loaded = "ready";
        }
        catch (error) {
            canvas.dataset.loaded = "";
            this.fail(error);
        }
    }
    drawSheet(view, generation) {
        this.stage.style.background = "white";
        const extent = (runs = []) => runs.reduce((sum, [count, size]) => sum + count * size, 0);
        const spacer = document.createElement("div");
        spacer.style.cssText = `position:relative;width:${Math.max(this.stage.clientWidth, extent(view.cols) * this.zoom)}px;height:${Math.max(this.stage.clientHeight, extent(view.rows) * this.zoom)}px;`;
        const canvas = document.createElement("canvas");
        canvas.style.cssText = "position:sticky;left:0;top:0;display:block";
        spacer.append(canvas);
        this.stage.append(spacer);
        this.stage.onscroll = () => this.scheduleSheet();
        // the matches of the sheet, over its cells; those of the tiles in view are located as they are scrolled to
        const mark = () => {
            spacer.querySelector("[data-bdf-hits]")?.remove();
            const found = this.found;
            if (!found?.length)
                return;
            const layer = this.hitLayer();
            found.each((rect, i) => layer.append(this.hitBox(rect, i === this.hit)));
            if (layer.childElementCount)
                spacer.append(layer);
        };
        const locate = () => {
            const found = this.found;
            if (!found?.length)
                return;
            const tile = tileSize(view), tiles = [];
            const x0 = this.stage.scrollLeft / this.zoom, y0 = this.stage.scrollTop / this.zoom;
            const x1 = x0 + this.stage.clientWidth / this.zoom, y1 = y0 + this.stage.clientHeight / this.zoom;
            for (let ty = Math.floor(y0 / tile); ty * tile < y1; ty++) {
                for (let tx = Math.floor(x0 / tile); tx * tile < x1; tx++)
                    tiles.push(`${tx},${ty}`);
            }
            found.locate(tiles).then((some) => {
                if (some && found === this.found && generation === this.generation)
                    mark();
            }).catch((error) => this.fail(error));
        };
        this.sheetMark = () => { mark(); locate(); };
        let lastRequest = 0;
        const draw = async () => {
            locate();
            const request = ++lastRequest;
            const width = this.stage.clientWidth, height = this.stage.clientHeight;
            if (width <= 0 || height <= 0)
                return;
            const viewport = { x: this.stage.scrollLeft / this.zoom, y: this.stage.scrollTop / this.zoom, w: width / this.zoom, h: height / this.zoom };
            try {
                const bitmap = await this.renderer.sheet(view.id, viewport, this.zoom * devicePixelRatio);
                if (generation !== this.generation || request !== lastRequest) {
                    bitmap.close();
                    return;
                }
                canvas.width = bitmap.width;
                canvas.height = bitmap.height;
                canvas.style.width = `${width}px`;
                canvas.style.height = `${height}px`;
                canvas.getContext("2d").drawImage(bitmap, 0, 0);
                bitmap.close();
            }
            catch (error) {
                this.fail(error);
            }
        };
        this.sheetDraw = draw;
        mark();
        this.scheduleSheet();
    }
    sheetDraw;
    scheduleSheet() {
        if (this.sheetFrame || !this.sheetDraw)
            return;
        this.sheetFrame = requestAnimationFrame(() => { this.sheetFrame = 0; void this.sheetDraw?.(); });
    }
    destroy() {
        ++this.documentSerial;
        this.cancelStream();
        ++this.generation;
        this.clear();
        this.resize?.disconnect();
        this.findKeys?.removeEventListener("keydown", this.onFindKey);
        this.surface.remove();
        if (this.owned)
            this.renderer.terminate();
    }
}
function toBuffer(bytes) {
    return bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength);
}
