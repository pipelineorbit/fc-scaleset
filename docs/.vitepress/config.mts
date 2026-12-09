import { defineConfig } from 'vitepress'
import path from 'node:path'

const repo = 'https://github.com/pipelineorbit/fc-scaleset'

// Links from a page to a file outside docs/ (the README, host/, the code)
// point at the file on GitHub, so pages read the same on GitHub and on the site.
function linkOutsideDocs(md: any) {
  md.core.ruler.push('fcs-outside-links', (state: any) => {
    const page: string = state.env.relativePath ?? ''
    for (const token of state.tokens) {
      for (const child of token.children ?? []) {
        if (child.type !== 'link_open') continue
        const href: string = child.attrGet('href') ?? ''
        if (!href || /^[a-z]+:/i.test(href) || href.startsWith('#') || href.startsWith('/')) continue
        const [file, hash] = href.split('#')
        const target = path.posix.normalize(path.posix.join(path.posix.dirname(page), file))
        let repoPath: string
        if (target.startsWith('../')) repoPath = target.slice(3)
        else if (target.startsWith('diagrams/src')) repoPath = `docs/${target}`
        else continue
        const kind = repoPath.endsWith('/') || !path.posix.extname(repoPath) ? 'tree' : 'blob'
        child.attrSet('href', `${repo}/${kind}/main/${repoPath}${hash ? `#${hash}` : ''}`)
        child.attrSet('target', '_blank')
        child.attrSet('rel', 'noreferrer')
      }
    }
  })
}

const design = [
  { text: 'Overview', link: '/design/01-overview' },
  { text: 'Controller', link: '/design/02-controller' },
  { text: 'Agent', link: '/design/03-agent' },
  { text: 'Agent protocol', link: '/design/04-agent-protocol' },
  { text: 'Storage', link: '/design/05-storage' },
  { text: 'Web UI and metrics', link: '/design/06-web-ui' },
  { text: 'Failures', link: '/design/07-failures' },
  { text: 'Security', link: '/design/08-security' },
  { text: 'Runner images', link: '/design/09-runner-images' },
  { text: 'GHE.com and GHES', link: '/design/10-github-enterprise' },
  { text: 'Migration and plan', link: '/design/11-migration-and-plan' },
]

export default defineConfig({
  title: 'fc-scaleset',
  description: 'Ephemeral GitHub Actions runners in Firecracker microVMs, on servers you run.',
  base: '/fc-scaleset/',
  lang: 'en-US',
  cleanUrls: true,
  lastUpdated: true,
  srcExclude: ['README.md', 'diagrams/src/**', 'node_modules/**'],
  head: [['link', { rel: 'icon', type: 'image/svg+xml', href: '/fc-scaleset/logo.svg' }]],
  markdown: {
    config: linkOutsideDocs,
  },
  themeConfig: {
    logo: '/logo.svg',
    nav: [
      { text: 'Quickstart', link: '/guide/quickstart' },
      { text: 'Guide', link: '/guide/introduction', activeMatch: '/guide/(?!quickstart)' },
      { text: 'Design', link: '/design/', activeMatch: '/design/' },
      { text: 'Contributing', link: `${repo}/blob/main/CONTRIBUTING.md` },
    ],
    sidebar: {
      '/guide/': [
        {
          text: 'Getting started',
          items: [
            { text: 'Introduction', link: '/guide/introduction' },
            { text: 'Quickstart', link: '/guide/quickstart' },
            { text: 'Concepts', link: '/guide/concepts' },
          ],
        },
        {
          text: 'Running it',
          items: [
            { text: 'Installing', link: '/guide/install' },
            { text: 'Operating', link: '/guide/operating' },
          ],
        },
        {
          text: 'Using it',
          items: [
            { text: 'Runner images', link: '/guide/images' },
            { text: 'The controller', link: '/guide/controller' },
            { text: 'The agent', link: '/guide/agent' },
            { text: 'Web UI and metrics', link: '/guide/web-ui' },
          ],
        },
        {
          text: 'Project',
          items: [
            { text: 'Status and roadmap', link: '/guide/roadmap' },
            { text: 'Security', link: '/guide/security' },
          ],
        },
      ],
      '/design/': [{ text: 'Design', items: [{ text: 'About the design', link: '/design/' }, ...design] }],
    },
    socialLinks: [{ icon: 'github', link: repo }],
    editLink: {
      pattern: `${repo}/edit/main/docs/:path`,
      text: 'Edit this page on GitHub',
    },
    search: { provider: 'local' },
    outline: { level: [2, 3] },
    footer: {
      message: 'Released under the Apache License 2.0.',
    },
  },
})
