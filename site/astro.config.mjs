// The bunk site: a landing page at / and the documentation under /docs/. The address and the repository are in
// site.config.mjs; colours and type come from the design system (design/tokens.json).
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';
import { base, repo, site } from './site.config.mjs';
import { codeThemes } from './src/code-themes.mjs';

export default defineConfig({
  site,
  base,
  integrations: [
    starlight({
      title: 'bunk',
      description: 'VMs, microVMs and containers on one host.',
      logo: { light: './src/assets/bunk-logo.svg', dark: './src/assets/bunk-logo-dark.svg', alt: 'bunk', replacesTitle: true },
      favicon: '/favicon.svg',
      social: [{ icon: 'github', label: 'GitHub', href: repo }],
      customCss: [
        '@fontsource-variable/inter',
        '@fontsource-variable/jetbrains-mono',
        './src/styles/bunk-tokens.css',
        './src/styles/theme.css',
      ],
      expressiveCode: {
        themes: codeThemes,
        styleOverrides: { borderRadius: '3px', borderColor: 'var(--line)', codeFontFamily: 'var(--font-mono)' },
      },
      components: { ThemeSelect: './src/components/ThemeSelect.astro' },
      lastUpdated: false,
      pagination: true,
      sidebar: [
        { label: 'Start', items: [{ slug: 'docs/install' }, { slug: 'docs/usage' }] },
        { label: 'Reference', items: [{ slug: 'docs/cli-design' }, { slug: 'docs/host-testing' }, { slug: 'docs/dependencies' }] },
        { label: 'Design', items: [{ slug: 'docs/design' }, { slug: 'docs/podman-api' }, { slug: 'docs/user-mode' }, { slug: 'docs/requirements' }, { slug: 'docs/spikes/microvm' }] },
      ],
    }),
  ],
});
