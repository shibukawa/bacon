import { basePath } from '@/lib/shared';

// A static export has no proxy to choose the language: this page sends the
// browser to /ja when it prefers Japanese, and to /en otherwise.
const script = `location.replace(${JSON.stringify(basePath)} + (/^ja\\b/i.test(navigator.language) ? '/ja/' : '/en/'))`;

export default function Page() {
  return (
    <>
      <script dangerouslySetInnerHTML={{ __html: script }} />
      <noscript>
        <meta httpEquiv="refresh" content={`0; url=${basePath}/en/`} />
      </noscript>
      <p>
        <a href={`${basePath}/en/`}>English</a> · <a href={`${basePath}/ja/`}>日本語</a>
      </p>
    </>
  );
}
