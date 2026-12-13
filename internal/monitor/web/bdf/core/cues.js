import { ByteReader, BdfFormatError } from "./bytes.js";
/** uint32 of Go: ticks, pages and system numbers wrap as the encoder's do. */
const u32 = (v) => v % 0x100000000;
/** Parse a cue index part (docs/spec.md §4.4), as bdf.DecodeCues does. */
export function decodeCues(bytes) {
    if (bytes.length < 4 || bytes[0] !== 0x42 || bytes[1] !== 0x43 || bytes[2] !== 0x55 || bytes[3] !== 0x45)
        throw new BdfFormatError("not a cue index part");
    const r = new ByteReader(bytes);
    r.pos = 4;
    const version = r.u16();
    if (version > 1)
        throw new BdfFormatError(`unsupported cue index version ${version}`);
    let n = r.varuint();
    if (n > bytes.length)
        throw new BdfFormatError("bad system count");
    const systems = [];
    for (let i = 0; i < n; i++)
        systems.push({ page: u32(r.varuint()), x: r.f32(), y: r.f32(), w: r.f32(), h: r.f32() });
    n = r.varuint();
    if (n > bytes.length)
        throw new BdfFormatError("bad cue count");
    const cues = [];
    let t = 0;
    for (let i = 0; i < n; i++) {
        t = u32(t + u32(r.varuint()));
        const q = { tick: t, system: u32(r.varuint()), x: r.f32() };
        if (q.system >= systems.length)
            throw new BdfFormatError("cue refers to a missing system");
        cues.push(q);
    }
    return { systems, cues };
}
