/** The values of a Dublin Core element as an array (empty when the element is absent). */
export function dcValues(v) {
    if (v === undefined)
        return [];
    return typeof v === "string" ? [v] : v;
}
