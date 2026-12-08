# Diagrams

The SVGs in [docs/diagrams](..) are drawn by code, so they look alike and
change in a pull request like any other file. Each `diagrams/<name>.mjs`
draws `../<name>.svg`.

## Changing a diagram

Edit `diagrams/<name>.mjs`, then rebuild (Node 20 or newer):

```sh
cd docs
npm ci
npm run diagrams                    # every diagram
node diagrams/src/build.mjs agent   # only agent.svg
```

The build fails when text doesn't fit the shape it's in. Commit the `.mjs`
and the `.svg` together.

## How it works

- [sketch.mjs](sketch.mjs) draws boxes, clouds, cylinders, notes, arrows and
  sequence diagrams with [Rough.js](https://roughjs.com), the library behind
  Excalidraw's hand-drawn look. Every shape takes its seed from what it is and
  where, so rebuilding an unchanged diagram gives the same SVG, and moving one
  shape doesn't redraw the others.
- Text is set in Patrick Hand. GitHub shows SVGs as images, which can't load
  outside fonts, so each SVG embeds a WOFF2 subset of the font with only the
  characters it uses, made with
  [subset-font](https://github.com/papandreou/subset-font). The subset keeps
  the font's copyright and license entries.
- [opentype.js](https://opentype.js.org) measures text with the same font, which
  is how the build catches text that overflows.
- Every SVG has a title and description for screen readers, and its own light
  background, so it reads the same in GitHub's dark mode.

## The font

[fonts/PatrickHand-Regular.latin.ttf](fonts/PatrickHand-Regular.latin.ttf) is
Patrick Hand by Patrick Wagesreiter, from
[Google Fonts](https://github.com/google/fonts/tree/main/ofl/patrickhand),
cut down to Latin characters with fontTools:

```sh
pyftsubset PatrickHand-Regular.ttf \
  --unicodes="U+0020-007E,U+00A0-00FF,U+2010-2027,U+2032-2033,U+2039-203A,U+20AC,U+2122,U+2212" \
  --name-IDs="0,1,2,3,4,5,6,13,14" --layout-features=kern --no-hinting \
  --output-file=PatrickHand-Regular.latin.ttf
```

It's under the [SIL Open Font License 1.1](fonts/OFL.txt). It has no arrow
characters, so the diagrams draw arrows as shapes; keep `→` and similar out
of diagram text.
