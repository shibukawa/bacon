export { ResourceCache, ImageHold, DEFAULT_IMAGE_BUDGET, DEFAULT_MAX_IMAGE_PIXELS, DEFAULT_HOLD_LIMIT, imageSize, buildPath2D, fontString, embeddedFamily } from "./resources.js";
export { CanvasRenderer, cssColor, resetState, filterAllowed, MAX_GROUP_DEPTH } from "./canvas.js";
export { PageRenderer, tilesIn } from "./page.js";
export { concat, within } from "./content.js";
export { BdfWorkerClient, BdfWorkerError } from "./client.js";
import { BdfWorkerClient } from "./client.js";
/** Create the rendering Worker from this package's bundled asset. */
export function createRenderWorker() {
    return new BdfWorkerClient(new Worker(new URL("./worker.js", import.meta.url), { type: "module" }));
}
export { MusicPlayer, cursorAtTick, tickAt } from "./player.js";
export { AudioPlayer, lineAtTime, timeOfLine } from "./audio.js";
export { VectorImage, domSvgRasterizer, isSvg, svgSize } from "./svg.js";
export { DocumentSearch, runRect, hasExtent } from "./search.js";
export { findKey, FindHits, FindBar, FIND_LIMIT } from "./find.js";
export { buildTextLayer, linkHref, internalLink, selectedRuns, selectionText, selectionCells, joinRuns, installCopyHandler, TEXT_LAYER_CSS, RUN_ATTR } from "./textlayer.js";
export { tableCells, cellClipboard, MAX_CLIPBOARD_CELLS } from "./cells.js";
