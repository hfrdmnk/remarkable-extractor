// extractor pulls yellow/pink reMarkable highlights out of an annotated PDF
// and writes the underlying text to a markdown file, grouped by page.
//
// Approach:
//   1. Render each page to an image with go-fitz (MuPDF).
//   2. Find connected pink / yellow regions; these are the highlight strokes.
//   3. Convert each region's bounding box from pixel space to PDF point space.
//   4. Parse positioned glyphs from MuPDF's SVG output. Each <use data-text="…"
//      transform="matrix(s,0,0,-s,x,y)"/> entry gives the character and its
//      baseline position in PDF points.
//   5. For each highlight box, collect glyphs whose anchor falls inside and
//      reconstruct the text in reading order.
//
// Highlights win over OCR because the source PDF has selectable text, and
// SVG-level glyphs beat HTML lines because reMarkable highlights can start or
// end mid-line.
package main

import (
	"flag"
	"fmt"
	"html"
	"image"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/gen2brain/go-fitz"
)

const renderDPI = 150.0
const ptPerInch = 72.0

type rect struct {
	x1, y1, x2, y2 float64 // in PDF points
	color          string  // "pink" or "yellow"
}

type glyph struct {
	char string
	x, y float64 // baseline position, PDF points
	size float64 // font size in points
}

// classify decides if a pixel is part of a reMarkable highlight.
//
// reMarkable uses pastel colours: high lightness, moderate saturation.
//   Yellow ≈ (255, 237, 117) — R≈G high, B clearly lower.
//   Pink   ≈ (228, 190, 205) / (220, 157, 158) — R high, G/B noticeably lower,
//           never bluish.
//
// We avoid full HSV conversion: the bands are well separated and the cheap RGB
// thresholds work cleanly on the rendered output.
func classify(r, g, b uint8) string {
	R, G, B := int(r), int(g), int(b)
	if R > 240 && G > 240 && B > 240 {
		return ""
	}
	if R < 80 && G < 80 && B < 80 {
		return ""
	}
	if R > 200 && G > 180 && B < 200 && R-B > 40 && G-B > 30 && abs(R-G) < 40 {
		return "yellow"
	}
	if R > 200 && G < R-25 && B < R-10 && B > 100 && G > 100 && abs(G-B) < 60 {
		return "pink"
	}
	return ""
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// findHighlightBoxes walks the page image, groups connected highlighted pixels
// into bounding boxes, and returns them in PDF point coordinates.
//
// Connectivity is 4-neighbour BFS. Boxes smaller than minPx pixels on a side
// are dropped to filter out specks from icons, antialiasing, etc.
func findHighlightBoxes(img *image.RGBA, dpi float64) []rect {
	// At 150 DPI a single highlighted word is ~50-80 px wide. Allow that,
	// but require enough total filled area to rule out section markers and
	// antialiasing specks.
	const minWidthPx = 35
	const minHeightPx = 8
	const minAreaPx = 500

	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	// kind[i] == 0 nothing, 1 pink, 2 yellow, 3 visited
	kind := make([]uint8, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := img.RGBAAt(x+b.Min.X, y+b.Min.Y)
			switch classify(c.R, c.G, c.B) {
			case "pink":
				kind[y*w+x] = 1
			case "yellow":
				kind[y*w+x] = 2
			}
		}
	}

	var boxes []rect
	queue := make([][2]int, 0, 1024)

	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			start := kind[y*w+x]
			if start == 0 || start == 3 {
				continue
			}
			// BFS over same-colour neighbours.
			queue = queue[:0]
			queue = append(queue, [2]int{x, y})
			kind[y*w+x] = 3
			minX, minY, maxX, maxY := x, y, x, y
			area := 0
			for len(queue) > 0 {
				p := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				px, py := p[0], p[1]
				area++
				if px < minX {
					minX = px
				}
				if py < minY {
					minY = py
				}
				if px > maxX {
					maxX = px
				}
				if py > maxY {
					maxY = py
				}
				for _, d := range [4][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}} {
					nx, ny := px+d[0], py+d[1]
					if nx < 0 || ny < 0 || nx >= w || ny >= h {
						continue
					}
					if kind[ny*w+nx] == start {
						kind[ny*w+nx] = 3
						queue = append(queue, [2]int{nx, ny})
					}
				}
			}

			if maxX-minX < minWidthPx || maxY-minY < minHeightPx || area < minAreaPx {
				continue
			}

			colour := "pink"
			if start == 2 {
				colour = "yellow"
			}
			scale := ptPerInch / dpi
			boxes = append(boxes, rect{
				x1:    float64(minX) * scale,
				y1:    float64(minY) * scale,
				x2:    float64(maxX) * scale,
				y2:    float64(maxY) * scale,
				color: colour,
			})
		}
	}
	return boxes
}

// SVG parsing -- MuPDF emits one <use> element per rendered glyph:
//
//   <use data-text="A" xlink:href="#font_2_36"
//        transform="matrix(10,0,0,-10,74.031497,187.79053)" fill="#6e6e73"/>
//
// The matrix carries (font-size, 0, 0, -font-size, baseline-x, baseline-y) in
// PDF point coordinates.
var glyphRe = regexp.MustCompile(
	`<use\s+data-text="([^"]*)"[^>]*?transform="matrix\(([\d.]+),0,0,-[\d.]+,([\d.\-]+),([\d.\-]+)\)"`,
)

func parseGlyphs(svg string) []glyph {
	matches := glyphRe.FindAllStringSubmatch(svg, -1)
	glyphs := make([]glyph, 0, len(matches))
	for _, m := range matches {
		ch := html.UnescapeString(m[1])
		size, _ := strconv.ParseFloat(m[2], 64)
		x, _ := strconv.ParseFloat(m[3], 64)
		y, _ := strconv.ParseFloat(m[4], 64)
		if ch == "" {
			continue
		}
		glyphs = append(glyphs, glyph{char: ch, x: x, y: y, size: size})
	}
	return glyphs
}

type passage struct {
	color string
	text  string
}

// buildPassages selects glyphs that fall inside any highlight rectangle,
// extends each per-line selection to word boundaries, and reconstructs the
// underlying text, joining adjacent rectangles into a single passage when
// their text flows naturally line-to-line.
//
// A glyph is "inside" a rect when its baseline x and visual midline y lie
// within the rectangle (with small tolerance for end-of-line slack).
func buildPassages(glyphs []glyph, rects []rect) []passage {
	if len(glyphs) == 0 || len(rects) == 0 {
		return nil
	}

	// Group all glyphs into lines, keyed by rounded baseline y, sorted by x.
	// This is the page's reading-order index, used both for selection and for
	// extending selections out to word boundaries.
	pageLines := groupByLine(glyphs)

	type hit struct {
		g     glyph
		color string
	}
	var hits []hit

	// For each line, find the contiguous range of selected glyphs (those
	// falling inside any rect), then widen the range to cover the surrounding
	// word — so a stroke that physically ends mid-word still yields a
	// readable token.
	for _, ln := range pageLines {
		firstIn, lastIn := -1, -1
		var hitColor string
		for i, g := range ln {
			midY := g.y - g.size*0.4
			for _, r := range rects {
				// Tight x containment: the glyph's anchor must sit inside the
				// painted stroke, with only 2pt slack for antialiasing edges.
				if g.x < r.x1-2 || g.x > r.x2-2 {
					continue
				}
				if midY < r.y1-2 || midY > r.y2+2 {
					continue
				}
				if firstIn == -1 {
					firstIn = i
					hitColor = r.color
				}
				lastIn = i
				break
			}
		}
		if firstIn == -1 {
			continue
		}
		// Extend left across alphanumerics until a separator.
		for firstIn > 0 && isWordChar(ln[firstIn-1].char) {
			firstIn--
		}
		// Extend right across alphanumerics and a trailing soft hyphen.
		for lastIn+1 < len(ln) {
			c := ln[lastIn+1].char
			if !isWordChar(c) && c != "‐" && c != "-" {
				break
			}
			lastIn++
			// Stop one past the soft hyphen — it's a line-end continuation marker.
			if c == "‐" || c == "-" {
				break
			}
		}
		for k := firstIn; k <= lastIn; k++ {
			hits = append(hits, hit{g: ln[k], color: hitColor})
		}
	}

	if len(hits) == 0 {
		return nil
	}

	// Sort hits by line (baseline y) then x.
	sort.Slice(hits, func(i, j int) bool {
		yi := int(hits[i].g.y + 0.5)
		yj := int(hits[j].g.y + 0.5)
		if yi != yj {
			return yi < yj
		}
		return hits[i].g.x < hits[j].g.x
	})

	var runs []lineRun
	cur := lineRun{color: hits[0].color, y: hits[0].g.y, size: hits[0].g.size}
	var sb strings.Builder
	for i, h := range hits {
		if i > 0 && int(h.g.y+0.5) != int(hits[i-1].g.y+0.5) {
			cur.text = sb.String()
			runs = append(runs, cur)
			sb.Reset()
			cur = lineRun{color: h.color, y: h.g.y, size: h.g.size}
		}
		sb.WriteString(h.g.char)
	}
	cur.text = sb.String()
	runs = append(runs, cur)

	// If a run ends with a soft hyphen and the next physical line on the
	// page is NOT itself selected, pull in that line's leading word fragment
	// so hyphenated words are completed ("Lim‐" → "Limiting"). When the next
	// run IS the immediate next physical line, the existing joinRuns
	// hyphen-join already handles it, so we skip here.
	for ri := range runs {
		if !strings.HasSuffix(runs[ri].text, "‐") && !strings.HasSuffix(runs[ri].text, "-") {
			continue
		}
		nextSelected := ri+1 < len(runs) &&
			runs[ri+1].y-runs[ri].y <= runs[ri].size*1.8
		if nextSelected {
			continue
		}
		frag := leadingWord(pageLines, runs[ri].y)
		if frag == "" {
			continue
		}
		runs[ri].text = strings.TrimRight(runs[ri].text, "‐-") + frag
	}

	// Merge consecutive lines whose vertical gap is small (next baseline is
	// roughly one line below) into a single passage.
	var passages []passage
	i := 0
	for i < len(runs) {
		start := i
		color := runs[i].color
		for i+1 < len(runs) {
			gap := runs[i+1].y - runs[i].y
			if gap > runs[i].size*1.8 || gap < 0 {
				break
			}
			i++
		}
		passages = append(passages, passage{
			color: color,
			text:  joinRuns(runs[start : i+1]),
		})
		i++
	}
	return passages
}

// joinRuns concatenates per-line runs into one string, handling soft hyphens
// across line breaks ("ex‐\nample" → "example") and collapsing whitespace.
func joinRuns(runs []lineRun) string {
	var out strings.Builder
	for i, r := range runs {
		t := strings.TrimSpace(r.text)
		if i == 0 {
			out.WriteString(t)
			continue
		}
		s := out.String()
		switch {
		case strings.HasSuffix(s, "‐"):
			out.Reset()
			out.WriteString(strings.TrimSuffix(s, "‐"))
			out.WriteString(t)
		case strings.HasSuffix(s, "-") && !strings.HasSuffix(s, " -"):
			out.Reset()
			out.WriteString(strings.TrimSuffix(s, "-"))
			out.WriteString(t)
		default:
			out.WriteString(" ")
			out.WriteString(t)
		}
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

type lineRun struct {
	color string
	y     float64
	size  float64
	text  string
}

// groupByLine bins glyphs by their rounded baseline y, then sorts each bin by
// x. The result is the page's reading-order index.
func groupByLine(glyphs []glyph) [][]glyph {
	buckets := map[int][]glyph{}
	for _, g := range glyphs {
		key := int(g.y + 0.5)
		buckets[key] = append(buckets[key], g)
	}
	keys := make([]int, 0, len(buckets))
	for k := range buckets {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	out := make([][]glyph, 0, len(keys))
	for _, k := range keys {
		ln := buckets[k]
		sort.Slice(ln, func(i, j int) bool { return ln[i].x < ln[j].x })
		out = append(out, ln)
	}
	return out
}

// leadingWord returns the leading word characters from the line of glyphs
// that sits immediately below the given baseline y. Used to complete a
// soft-hyphenated word whose continuation falls outside the highlight.
func leadingWord(pageLines [][]glyph, afterY float64) string {
	for _, ln := range pageLines {
		if len(ln) == 0 {
			continue
		}
		y := ln[0].y
		gap := y - afterY
		if gap <= 0 {
			continue
		}
		if gap > ln[0].size*1.8 {
			return ""
		}
		var sb strings.Builder
		for _, g := range ln {
			if !isWordChar(g.char) {
				break
			}
			sb.WriteString(g.char)
		}
		return sb.String()
	}
	return ""
}

// isWordChar reports whether a glyph belongs inside a "word" — letters,
// digits, and combining marks. Punctuation, spaces, and dashes are word
// boundaries.
func isWordChar(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r >= '0' && r <= '9' {
			continue
		}
		if r >= 'a' && r <= 'z' {
			continue
		}
		if r >= 'A' && r <= 'Z' {
			continue
		}
		if r >= 0x00C0 && r <= 0x024F { // Latin Extended A/B
			continue
		}
		if r == '\'' || r == '’' {
			continue
		}
		return false
	}
	return true
}

func main() {
	out := flag.String("o", "", "output markdown file (default: <input>.md)")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: extractor [-o out.md] highlighted.pdf")
		os.Exit(2)
	}
	in := flag.Arg(0)
	outPath := *out
	if outPath == "" {
		base := strings.TrimSuffix(filepath.Base(in), filepath.Ext(in))
		outPath = base + ".md"
	}

	doc, err := fitz.New(in)
	if err != nil {
		log.Fatalf("open pdf: %v", err)
	}
	defer doc.Close()

	var md strings.Builder
	fmt.Fprintf(&md, "# Highlights: %s\n\n", filepath.Base(in))

	totalHits := 0
	for p := 0; p < doc.NumPage(); p++ {
		img, err := doc.ImageDPI(p, renderDPI)
		if err != nil {
			log.Printf("page %d render: %v", p+1, err)
			continue
		}
		boxes := findHighlightBoxes(img, renderDPI)
		if len(boxes) == 0 {
			continue
		}

		svg, err := doc.SVG(p)
		if err != nil {
			log.Printf("page %d svg: %v", p+1, err)
			continue
		}
		glyphs := parseGlyphs(svg)
		passages := buildPassages(glyphs, boxes)
		if len(passages) == 0 {
			continue
		}

		fmt.Fprintf(&md, "## Page %d\n\n", p+1)
		for _, pg := range passages {
			fmt.Fprintf(&md, "- [%s] %s\n", pg.color, pg.text)
			totalHits++
		}
		md.WriteString("\n")
		fmt.Fprintf(os.Stderr, "page %d: %d highlight(s)\n", p+1, len(passages))
	}

	if err := os.WriteFile(outPath, []byte(md.String()), 0644); err != nil {
		log.Fatalf("write: %v", err)
	}
	fmt.Fprintf(os.Stderr, "wrote %d highlight(s) to %s\n", totalHits, outPath)
}
