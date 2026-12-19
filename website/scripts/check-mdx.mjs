// Compiles MDX files to catch syntax errors without a full build:
//   node scripts/check-mdx.mjs content/docs/guide/docker.mdx ...
import { compile } from '@mdx-js/mdx';
import remarkGfm from 'remark-gfm';
import fs from 'node:fs';

let failed = false;
for (const f of process.argv.slice(2)) {
  try {
    await compile(fs.readFileSync(f, 'utf8').replace(/^---\n[\s\S]*?\n---\n/, ''), { remarkPlugins: [remarkGfm] });
    console.log(`ok   ${f}`);
  } catch (e) {
    failed = true;
    console.log(`FAIL ${f}: ${e.message}`);
  }
}
process.exit(failed ? 1 : 0);
