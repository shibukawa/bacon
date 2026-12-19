import { source } from '@/lib/source';
import { createFromSource } from 'fumadocs-core/search/server';

export const revalidate = false;

// One index per language. The default tokenizer splits words by Unicode
// rules, which also covers Japanese.
export const { staticGET: GET } = createFromSource(source);
