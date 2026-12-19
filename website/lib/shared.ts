export const appName = 'bacon';
export const docsRoute = '/docs';

// The site is served below /bacon on GitHub Pages (set by the workflow).
export const basePath = process.env.NEXT_PUBLIC_BASE_PATH ?? '';

export const gitConfig = {
  user: 'shibukawa',
  repo: 'bacon',
  branch: 'main',
};

export const repoUrl = `https://github.com/${gitConfig.user}/${gitConfig.repo}`;
