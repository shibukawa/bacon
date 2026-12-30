import { basePath } from '@/lib/shared';

/**
 * A recording of the monitor (public/media/NAME-light.webm and -dark.webm,
 * made by scripts/record-monitor.mjs), shown in the colours of the page.
 * `still` shows the screenshot (NAME-light.png, -dark.png) instead.
 */
export function Media({ name, alt, still = false }: { name: string; alt: string; still?: boolean }) {
  const src = (theme: string, ext: string) => `${basePath}/media/${name}-${theme}.${ext}`;
  const cls = 'w-full rounded-xl border bg-fd-card';
  if (still) {
    return (
      <>
        {/* eslint-disable-next-line @next/next/no-img-element */}
        <img src={src('light', 'png')} alt={alt} className={`${cls} dark:hidden`} />
        {/* eslint-disable-next-line @next/next/no-img-element */}
        <img src={src('dark', 'png')} alt={alt} className={`${cls} hidden dark:block`} />
      </>
    );
  }
  return (
    <>
      {(['light', 'dark'] as const).map((theme) => (
        <video
          key={theme}
          className={`${cls} ${theme === 'light' ? 'dark:hidden' : 'hidden dark:block'}`}
          autoPlay
          muted
          loop
          playsInline
          poster={src(theme, 'png')}
          aria-label={alt}
        >
          <source src={src(theme, 'webm')} type="video/webm" />
        </video>
      ))}
    </>
  );
}

/**
 * Screenshots of Android in bacon (public/media/android/NAME.webp, taken
 * with screencap), side by side, each with its caption.
 */
export function Screens({ items }: { items: { name: string; alt: string; caption?: string }[] }) {
  return (
    <div className="not-prose my-6 grid grid-cols-2 gap-4 sm:grid-cols-4">
      {items.map((it) => (
        <figure key={it.name} className="m-0">
          {/* eslint-disable-next-line @next/next/no-img-element */}
          <img
            src={`${basePath}/media/android/${it.name}.webp`}
            alt={it.alt}
            width={540}
            height={1200}
            loading="lazy"
            className="w-full rounded-xl border bg-fd-card"
          />
          {it.caption && (
            <figcaption className="mt-2 text-center text-sm text-fd-muted-foreground">{it.caption}</figcaption>
          )}
        </figure>
      ))}
    </div>
  );
}
