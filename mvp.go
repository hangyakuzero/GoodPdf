package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type Rect struct {
	X1 float64 `json:"x1"`
	Y1 float64 `json:"y1"`
	X2 float64 `json:"x2"`
	Y2 float64 `json:"y2"`
}

type PageInfo struct {
	Index     int     `json:"index"`
	ObjectRef string  `json:"objectRef"`
	ImagePath string  `json:"imagePath"`
	ImageW    int     `json:"imageWidthPx"`
	ImageH    int     `json:"imageHeightPx"`
	WidthPt   float64 `json:"widthPt"`
	HeightPt  float64 `json:"heightPt"`
	Links     []Link  `json:"links"`
}

type Link struct {
	Rect            Rect    `json:"rect"`
	Type            string  `json:"type"`
	URI             string  `json:"uri,omitempty"`
	TargetPageIndex int     `json:"targetPageIndex,omitempty"`
	TargetX         float64 `json:"targetX,omitempty"`
	TargetY         float64 `json:"targetY,omitempty"`
}

type Outline struct {
	Level     int     `json:"level"`
	Title     string  `json:"title"`
	PageIndex int     `json:"pageIndex"`
	X         float64 `json:"x,omitempty"`
	Y         float64 `json:"y,omitempty"`
}

type Metadata struct {
	InputPDF string     `json:"inputPdf"`
	PageWPt  float64    `json:"pageWidthPt"`
	PageHPt  float64    `json:"pageHeightPt"`
	Pages    []PageInfo `json:"pages"`
	Outlines []Outline  `json:"outlines"`
}

type pdfPage struct {
	pageObj    int
	imageObj   int
	contentObj int
	annotObjs  []int
	info       PageInfo
}

type pdfOutline struct {
	obj int
	val Outline
}

func main() {
	input := flag.String("input", "test.pdf", "input PDF")
	outDir := flag.String("out", "out", "output directory")
	dpi := flag.Int("dpi", 150, "rasterization DPI")
	flag.Parse()

	if err := run(*input, *outDir, *dpi); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(input, outDir string, dpi int) error {
	if _, err := os.Stat(input); err != nil {
		return err
	}

	pagesDir := filepath.Join(outDir, "pages")
	if err := os.MkdirAll(pagesDir, 0o755); err != nil {
		return err
	}

	pageRefs, err := getPageRefs(input)
	if err != nil {
		return err
	}
	if len(pageRefs) == 0 {
		return errors.New("no pages found")
	}

	pageW, pageH, err := findMediaBox(input, pageRefs[0])
	if err != nil {
		return err
	}

	pngPattern := filepath.Join(pagesDir, "page-%04d.png")
	if _, err := command("mutool", "draw", "-q", "-r", strconv.Itoa(dpi), "-F", "png", "-o", pngPattern, input); err != nil {
		return fmt.Errorf("rasterize pages: %w", err)
	}
	if err := convertPagePNGsToJPEGs(pagesDir, len(pageRefs)); err != nil {
		return err
	}

	outlines, err := getOutlines(input)
	if err != nil {
		return err
	}

	linksByPage, err := getLinks(input, pageRefs)
	if err != nil {
		return err
	}

	pages := make([]PageInfo, len(pageRefs))
	for i, ref := range pageRefs {
		imagePath := filepath.Join(pagesDir, fmt.Sprintf("page-%04d.jpg", i+1))
		w, h, err := jpegSize(imagePath)
		if err != nil {
			return fmt.Errorf("read %s: %w", imagePath, err)
		}
		pages[i] = PageInfo{
			Index:     i,
			ObjectRef: ref,
			ImagePath: imagePath,
			ImageW:    w,
			ImageH:    h,
			WidthPt:   pageW,
			HeightPt:  pageH,
			Links:     linksByPage[i],
		}
	}

	meta := Metadata{
		InputPDF: input,
		PageWPt:  pageW,
		PageHPt:  pageH,
		Pages:    pages,
		Outlines: outlines,
	}

	metaBytes, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(outDir, "metadata.json"), append(metaBytes, '\n'), 0o644); err != nil {
		return err
	}

	if err := writeRebuiltPDF(filepath.Join(outDir, "rebuilt.pdf"), pages, outlines); err != nil {
		return err
	}

	fmt.Printf("wrote %d page images\n", len(pages))
	fmt.Printf("wrote %s\n", filepath.Join(outDir, "metadata.json"))
	fmt.Printf("wrote %s\n", filepath.Join(outDir, "rebuilt.pdf"))
	return nil
}

func command(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, string(out))
	}
	return string(out), nil
}

func getPageRefs(input string) ([]string, error) {
	out, err := command("mutool", "show", input, "pages")
	if err != nil {
		return nil, err
	}
	re := regexp.MustCompile(`(?m)^page\s+(\d+)\s+=\s+(\d+)\s+(\d+)\s+R`)
	matches := re.FindAllStringSubmatch(out, -1)
	refs := make([]string, 0, len(matches))
	for _, m := range matches {
		refs = append(refs, m[2]+" "+m[3]+" R")
	}
	return refs, nil
}

func findMediaBox(input, firstPageRef string) (float64, float64, error) {
	seen := map[string]bool{}
	ref := firstPageRef
	for i := 0; i < 16; i++ {
		if seen[ref] {
			break
		}
		seen[ref] = true

		objID := strings.Fields(ref)[0]
		out, err := command("mutool", "show", input, objID)
		if err != nil {
			return 0, 0, err
		}
		if w, h, ok := parseMediaBox(out); ok {
			return w, h, nil
		}
		parent := regexp.MustCompile(`/Parent\s+(\d+)\s+(\d+)\s+R`).FindStringSubmatch(out)
		if parent == nil {
			break
		}
		ref = parent[1] + " " + parent[2] + " R"
	}
	return 0, 0, errors.New("could not find MediaBox")
}

func parseMediaBox(s string) (float64, float64, bool) {
	re := regexp.MustCompile(`/MediaBox\s*\[\s*(` + numPattern + `)\s+(` + numPattern + `)\s+(` + numPattern + `)\s+(` + numPattern + `)\s*\]`)
	m := re.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, false
	}
	x1 := mustFloat(m[1])
	y1 := mustFloat(m[2])
	x2 := mustFloat(m[3])
	y2 := mustFloat(m[4])
	return x2 - x1, y2 - y1, true
}

func getOutlines(input string) ([]Outline, error) {
	out, err := command("mutool", "show", input, "outline")
	if err != nil {
		return nil, err
	}

	re := regexp.MustCompile(`"(.*)"\s+#page=(\d+)&zoom=[^,]*,([^,]+),([^\s]+)`)
	outlines := []Outline{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := re.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		page, _ := strconv.Atoi(m[2])
		level := strings.Count(line, "\t")
		if level == 0 {
			level = 1
		}
		outlines = append(outlines, Outline{
			Level:     level,
			Title:     m[1],
			PageIndex: page - 1,
			X:         parseMaybeFloat(m[3], 0),
			Y:         parseMaybeFloat(m[4], 0),
		})
	}
	return outlines, nil
}

const numPattern = `[+-]?(?:\d+(?:\.\d+)?|\.\d+)`

func getLinks(input string, pageRefs []string) (map[int][]Link, error) {
	refToPage := map[string]int{}
	for i, ref := range pageRefs {
		refToPage[ref] = i
	}

	linksByPage := map[int][]Link{}
	for i, ref := range pageRefs {
		objID := strings.Fields(ref)[0]
		pageObj, err := command("mutool", "show", input, objID)
		if err != nil {
			return nil, err
		}
		annRefs := parseAnnots(pageObj)
		for _, annRef := range annRefs {
			annID := strings.Fields(annRef)[0]
			annObj, err := command("mutool", "show", input, annID)
			if err != nil {
				return nil, err
			}
			link, ok := parseLink(annObj, refToPage)
			if ok {
				linksByPage[i] = append(linksByPage[i], link)
			}
		}
	}
	return linksByPage, nil
}

func parseAnnots(pageObj string) []string {
	re := regexp.MustCompile(`(?s)/Annots\s*\[(.*?)\]`)
	m := re.FindStringSubmatch(pageObj)
	if m == nil {
		return nil
	}
	refRe := regexp.MustCompile(`(\d+)\s+(\d+)\s+R`)
	matches := refRe.FindAllStringSubmatch(m[1], -1)
	refs := make([]string, 0, len(matches))
	for _, match := range matches {
		refs = append(refs, match[1]+" "+match[2]+" R")
	}
	return refs
}

func parseLink(annObj string, refToPage map[string]int) (Link, bool) {
	if !strings.Contains(annObj, "/Subtype/Link") && !strings.Contains(annObj, "/Subtype /Link") {
		return Link{}, false
	}
	rectRe := regexp.MustCompile(`/Rect\s*\[\s*(` + numPattern + `)\s+(` + numPattern + `)\s+(` + numPattern + `)\s+(` + numPattern + `)\s*\]`)
	rectMatch := rectRe.FindStringSubmatch(annObj)
	if rectMatch == nil {
		return Link{}, false
	}
	link := Link{
		Rect: Rect{
			X1: mustFloat(rectMatch[1]),
			Y1: mustFloat(rectMatch[2]),
			X2: mustFloat(rectMatch[3]),
			Y2: mustFloat(rectMatch[4]),
		},
	}

	uriRe := regexp.MustCompile(`/URI\s*\((.*?)\)`) // Good enough for MVP URLs in this sample.
	if uriMatch := uriRe.FindStringSubmatch(annObj); uriMatch != nil {
		link.Type = "external"
		link.URI = unescapePDFLiteral(uriMatch[1])
		return link, true
	}

	destRe := regexp.MustCompile(`/Dest\s*\[\s*(\d+)\s+(\d+)\s+R(?:\s*/XYZ\s+([^\]\s]+)\s+([^\]\s]+)\s+([^\]\s]+))?`)
	if destMatch := destRe.FindStringSubmatch(annObj); destMatch != nil {
		destRef := destMatch[1] + " " + destMatch[2] + " R"
		page, ok := refToPage[destRef]
		if !ok {
			return Link{}, false
		}
		link.Type = "internal"
		link.TargetPageIndex = page
		if len(destMatch) > 4 {
			link.TargetX = parseMaybeFloat(destMatch[3], 0)
			link.TargetY = parseMaybeFloat(destMatch[4], 0)
		}
		return link, true
	}

	return Link{}, false
}

func jpegSize(path string) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	cfg, err := jpeg.DecodeConfig(f)
	if err != nil {
		return 0, 0, err
	}
	return cfg.Width, cfg.Height, nil
}

func convertPagePNGsToJPEGs(pagesDir string, count int) error {
	for i := 1; i <= count; i++ {
		pngPath := filepath.Join(pagesDir, fmt.Sprintf("page-%04d.png", i))
		jpgPath := filepath.Join(pagesDir, fmt.Sprintf("page-%04d.jpg", i))

		in, err := os.Open(pngPath)
		if err != nil {
			return err
		}
		img, err := png.Decode(in)
		closeErr := in.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}

		out, err := os.Create(jpgPath)
		if err != nil {
			return err
		}
		if err := jpeg.Encode(out, image.Image(img), &jpeg.Options{Quality: 88}); err != nil {
			_ = out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
	}
	return nil
}

func writeRebuiltPDF(path string, pages []PageInfo, outlines []Outline) error {
	if len(pages) == 0 {
		return errors.New("no pages to write")
	}

	catalogObj := 1
	pagesObj := 2
	nextObj := 3

	validOutlines := []Outline{}
	for _, outline := range outlines {
		if outline.PageIndex >= 0 && outline.PageIndex < len(pages) {
			validOutlines = append(validOutlines, outline)
		}
	}

	outlinesRootObj := 0
	pdfOutlines := []pdfOutline{}
	if len(validOutlines) > 0 {
		outlinesRootObj = nextObj
		nextObj++
		for _, outline := range validOutlines {
			pdfOutlines = append(pdfOutlines, pdfOutline{obj: nextObj, val: outline})
			nextObj++
		}
	}

	pdfPages := make([]pdfPage, len(pages))
	for i, page := range pages {
		pdfPages[i].pageObj = nextObj
		nextObj++
		pdfPages[i].imageObj = nextObj
		nextObj++
		pdfPages[i].contentObj = nextObj
		nextObj++
		pdfPages[i].info = page
		for range page.Links {
			pdfPages[i].annotObjs = append(pdfPages[i].annotObjs, nextObj)
			nextObj++
		}
	}

	var out bytes.Buffer
	offsets := map[int]int{}
	out.WriteString("%PDF-1.7\n")
	out.WriteString("%\xff\xff\xff\xff\n")

	writeObj := func(id int, body []byte) {
		offsets[id] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n", id)
		out.Write(body)
		if len(body) == 0 || body[len(body)-1] != '\n' {
			out.WriteByte('\n')
		}
		out.WriteString("endobj\n")
	}

	catalog := fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R", pagesObj)
	if outlinesRootObj != 0 {
		catalog += fmt.Sprintf(" /Outlines %d 0 R /PageMode /UseOutlines", outlinesRootObj)
	}
	catalog += " >>\n"
	writeObj(catalogObj, []byte(catalog))

	var kids strings.Builder
	for _, page := range pdfPages {
		fmt.Fprintf(&kids, "%d 0 R ", page.pageObj)
	}
	writeObj(pagesObj, []byte(fmt.Sprintf("<< /Type /Pages /Kids [ %s] /Count %d >>\n", kids.String(), len(pdfPages))))

	if outlinesRootObj != 0 {
		first := pdfOutlines[0].obj
		last := pdfOutlines[len(pdfOutlines)-1].obj
		writeObj(outlinesRootObj, []byte(fmt.Sprintf("<< /Type /Outlines /First %d 0 R /Last %d 0 R /Count %d >>\n", first, last, len(pdfOutlines))))
		for i, outline := range pdfOutlines {
			prev := ""
			next := ""
			if i > 0 {
				prev = fmt.Sprintf(" /Prev %d 0 R", pdfOutlines[i-1].obj)
			}
			if i < len(pdfOutlines)-1 {
				next = fmt.Sprintf(" /Next %d 0 R", pdfOutlines[i+1].obj)
			}
			targetPageObj := pdfPages[outline.val.PageIndex].pageObj
			body := fmt.Sprintf("<< /Title %s /Parent %d 0 R%s%s /Dest [%d 0 R /XYZ %s %s null] >>\n",
				pdfUTF16Hex(outline.val.Title), outlinesRootObj, prev, next, targetPageObj, pdfNum(outline.val.X), pdfNum(outline.val.Y))
			writeObj(outline.obj, []byte(body))
		}
	}

	for _, page := range pdfPages {
		annots := ""
		if len(page.annotObjs) > 0 {
			var refs strings.Builder
			for _, annObj := range page.annotObjs {
				fmt.Fprintf(&refs, "%d 0 R ", annObj)
			}
			annots = fmt.Sprintf(" /Annots [ %s]", refs.String())
		}

		pageDict := fmt.Sprintf(
			"<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %s %s] /Resources << /XObject << /Im0 %d 0 R >> >> /Contents %d 0 R%s >>\n",
			pagesObj, pdfNum(page.info.WidthPt), pdfNum(page.info.HeightPt), page.imageObj, page.contentObj, annots,
		)
		writeObj(page.pageObj, []byte(pageDict))

		imageBytes, err := os.ReadFile(page.info.ImagePath)
		if err != nil {
			return err
		}
		var img bytes.Buffer
		fmt.Fprintf(&img, "<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /DCTDecode /Length %d >>\nstream\n", page.info.ImageW, page.info.ImageH, len(imageBytes))
		img.Write(imageBytes)
		img.WriteString("\nendstream\n")
		writeObj(page.imageObj, img.Bytes())

		content := fmt.Sprintf("q\n%s 0 0 %s 0 0 cm\n/Im0 Do\nQ\n", pdfNum(page.info.WidthPt), pdfNum(page.info.HeightPt))
		stream := fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream\n", len(content), content)
		writeObj(page.contentObj, []byte(stream))

		for i, link := range page.info.Links {
			annObj := page.annotObjs[i]
			rect := fmt.Sprintf("[%s %s %s %s]", pdfNum(link.Rect.X1), pdfNum(link.Rect.Y1), pdfNum(link.Rect.X2), pdfNum(link.Rect.Y2))
			if link.Type == "external" && link.URI != "" {
				body := fmt.Sprintf("<< /Type /Annot /Subtype /Link /Border [0 0 0] /Rect %s /A << /Type /Action /S /URI /URI %s >> >>\n", rect, pdfLiteral(link.URI))
				writeObj(annObj, []byte(body))
				continue
			}
			if link.Type == "internal" && link.TargetPageIndex >= 0 && link.TargetPageIndex < len(pdfPages) {
				targetObj := pdfPages[link.TargetPageIndex].pageObj
				body := fmt.Sprintf("<< /Type /Annot /Subtype /Link /Border [0 0 0] /Rect %s /Dest [%d 0 R /XYZ %s %s null] >>\n", rect, targetObj, pdfNum(link.TargetX), pdfNum(link.TargetY))
				writeObj(annObj, []byte(body))
			}
		}
	}

	xrefOffset := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n", nextObj)
	out.WriteString("0000000000 65535 f \n")
	for i := 1; i < nextObj; i++ {
		fmt.Fprintf(&out, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", nextObj, catalogObj, xrefOffset)

	return os.WriteFile(path, out.Bytes(), 0o644)
}

func pdfNum(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func pdfLiteral(s string) string {
	var b strings.Builder
	b.WriteByte('(')
	for _, r := range s {
		switch r {
		case '\\', '(', ')':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte(')')
	return b.String()
}

func pdfUTF16Hex(s string) string {
	var b bytes.Buffer
	b.WriteString("<FEFF")
	for _, r := range s {
		if r <= 0xFFFF {
			var tmp [2]byte
			binary.BigEndian.PutUint16(tmp[:], uint16(r))
			fmt.Fprintf(&b, "%02X%02X", tmp[0], tmp[1])
			continue
		}
		r -= 0x10000
		hi := uint16(0xD800 + (r >> 10))
		lo := uint16(0xDC00 + (r & 0x3FF))
		var tmp [4]byte
		binary.BigEndian.PutUint16(tmp[0:2], hi)
		binary.BigEndian.PutUint16(tmp[2:4], lo)
		fmt.Fprintf(&b, "%02X%02X%02X%02X", tmp[0], tmp[1], tmp[2], tmp[3])
	}
	b.WriteByte('>')
	return b.String()
}

func unescapePDFLiteral(s string) string {
	replacer := strings.NewReplacer(`\(`, "(", `\)`, ")", `\\`, `\`, `\n`, "\n", `\r`, "\r", `\t`, "\t")
	return replacer.Replace(s)
}

func mustFloat(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func parseMaybeFloat(s string, fallback float64) float64 {
	if s == "" || s == "null" || s == "nan" {
		return fallback
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return fallback
	}
	return v
}

var _ io.Reader
