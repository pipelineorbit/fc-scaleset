# Documentation

The documentation is published at
<https://pipelineorbit.github.io/fc-scaleset/>. Its sources are here:

| Path | Contains |
|---|---|
| [guide/](guide/introduction.md) | Using fc-scaleset |
| [design/](design/index.md) | The Architecture section: how the controller and agents work |
| [diagrams/](diagrams/src/README.md) | Hand-drawn SVG diagrams, generated from code in `diagrams/src` |
| [.vitepress/](.vitepress/config.mts) | The site's configuration and theme ([VitePress](https://vitepress.dev)) |

To preview the site (Node.js 20 or newer):

```sh
cd docs
npm ci
npm run dev          # http://localhost:5173/fc-scaleset/
npm run build        # what CI checks, dead links included
npm run diagrams     # rebuild the diagrams after changing their sources
```
