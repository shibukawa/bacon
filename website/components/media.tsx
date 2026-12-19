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
