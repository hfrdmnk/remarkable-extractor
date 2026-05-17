# remarkable-extractor

Extracts yellow and pink highlights from a reMarkable-annotated PDF and writes
them to a markdown file, grouped by page.

Inspired by [karismas/ReMarkableHighlightExtractor][upstream], which is
Python-based, supports pink only, and uses OCR. This is a Go rewrite that
supports both colours and reads the underlying selectable text directly — no
Tesseract needed, no encoding loss.

[upstream]: https://github.com/karismas/ReMarkableHighlightExtractor

## Install

```sh
go install github.com/hfrdmnk/remarkable-extractor@latest
```

Or clone and build:

```sh
git clone https://github.com/hfrdmnk/remarkable-extractor
cd remarkable-extractor
go build
```

The only dependency is [`go-fitz`](https://github.com/gen2brain/go-fitz)
(MuPDF bindings via [`purego`](https://github.com/ebitengine/purego)). No CGO,
no Tesseract, no system libraries required on macOS/Linux.

## Usage

```sh
remarkable-extractor path/to/annotated.pdf
```

Writes `annotated.md` next to the input. Use `-o` to pick a different output
path:

```sh
remarkable-extractor -o highlights.md path/to/annotated.pdf
```

Output looks like:

```md
# Highlights: annotated.pdf

## Page 4

- [yellow] This is a highlight.

## Page 7

- [yellow] This is anothe rhighlight.
```

## How it works

1. Render each page to an image at 150 DPI with MuPDF.
2. Find connected pink/yellow regions; these are the highlight strokes.
3. Convert each region's bounding box from pixel space to PDF point space.
4. Parse positioned glyphs from MuPDF's SVG output. Each `<use data-text="…"
   transform="matrix(s,0,0,-s,x,y)"/>` entry gives the character and its
   baseline position in PDF points.
5. For each highlight box, collect glyphs whose anchor falls inside, complete
   word boundaries (so a stroke ending mid-word still yields a readable
   token), and reconstruct the text in reading order.
6. Group consecutive highlighted lines into single bullets, joining
   soft-hyphenated line breaks (`ex‐\nample` → `example`).

## Limitations

- Requires that the source PDF has selectable text. Scanned PDFs without an
  OCR layer won't work — fall back to the upstream script in that case.
- The colour classifier is tuned for reMarkable's pastel pink and yellow as
  rendered by MuPDF. Other annotation tools or unusual rendering may need the
  thresholds in `classify()` adjusted.

## License

MIT.
