package web

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"log"
	"math"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const defaultLogoCacheMax = 32

var (
	defaultLogoFontOnce sync.Once
	defaultLogoFont     *opentype.Font
	defaultLogoFontErr  error

	defaultLogoBaseOnce sync.Once
	defaultLogoBase     image.Image
	defaultLogoBaseErr  error

	defaultLogoCacheMu sync.Mutex
	defaultLogoCache   = map[string][]byte{}
)

func normalizeLogoName(name string) string {
	return strings.Join(strings.Fields(name), " ")
}

func loadDefaultLogoFont() (*opentype.Font, error) {
	defaultLogoFontOnce.Do(func() {
		data, err := staticFS.ReadFile("static/oswald-semibold.ttf")
		if err != nil {
			defaultLogoFontErr = err
			return
		}
		defaultLogoFont, defaultLogoFontErr = opentype.Parse(data)
	})
	return defaultLogoFont, defaultLogoFontErr
}

func loadDefaultLogoBase() (image.Image, error) {
	defaultLogoBaseOnce.Do(func() {
		data, err := staticFS.ReadFile("static/logo-300.png")
		if err != nil {
			defaultLogoBaseErr = err
			return
		}
		defaultLogoBase, defaultLogoBaseErr = png.Decode(bytes.NewReader(data))
	})
	return defaultLogoBase, defaultLogoBaseErr
}

func fitLogoLine(face font.Face, text string, maxWidth int) string {
	if font.MeasureString(face, text).Ceil() <= maxWidth {
		return text
	}
	runes := []rune(text)
	for len(runes) > 0 && font.MeasureString(face, string(runes)+"...").Ceil() > maxWidth {
		runes = runes[:len(runes)-1]
	}
	return strings.TrimRight(string(runes), " ") + "..."
}

func wrapLogoText(face font.Face, text string, maxWidth int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return []string{"Spica"}
	}
	fits := func(s string) bool {
		return font.MeasureString(face, s).Ceil() <= maxWidth
	}
	lines := make([]string, 0, 2)
	current := ""
	for _, word := range words {
		next := word
		if current != "" {
			next = current + " " + word
		}
		if fits(next) {
			current = next
			continue
		}
		if current != "" {
			lines = append(lines, current)
			current = ""
		}
		if fits(word) {
			current = word
			continue
		}
		part := ""
		for _, r := range []rune(word) {
			nextPart := part + string(r)
			if part == "" || fits(nextPart) {
				part = nextPart
			} else {
				lines = append(lines, part)
				part = string(r)
			}
		}
		current = part
	}
	if current != "" {
		lines = append(lines, current)
	}
	return lines
}

func layoutDefaultLogoText(name string, maxWidth int) ([]string, float64, font.Face, error) {
	parsed, err := loadDefaultLogoFont()
	if err != nil {
		return nil, 0, nil, err
	}
	text := normalizeLogoName(name)
	if text == "" {
		text = "Spica"
	}
	for _, size := range []float64{40, 36, 32, 28, 24, 20} {
		face, err := opentype.NewFace(parsed, &opentype.FaceOptions{
			Size: size, DPI: 72, Hinting: font.HintingFull,
		})
		if err != nil {
			return nil, 0, nil, err
		}
		lines := wrapLogoText(face, text, maxWidth)
		if len(lines) <= 2 {
			return lines, size, face, nil
		}
		_ = face.Close()
	}
	const size = 18.0
	face, err := opentype.NewFace(parsed, &opentype.FaceOptions{
		Size: size, DPI: 72, Hinting: font.HintingFull,
	})
	if err != nil {
		return nil, 0, nil, err
	}
	lines := wrapLogoText(face, text, maxWidth)
	if len(lines) > 3 {
		lines = lines[:3]
		lines[2] = fitLogoLine(face, lines[2]+"...", maxWidth)
	}
	return lines, size, face, nil
}

// renderDefaultStationLogo puts the station name on translucent horizontal
// bands across the middle of the Spica mark. Stations without an uploaded logo
// inherit this image, so every stream and playlist gets a distinct picture.
func renderDefaultStationLogo(name string) ([]byte, error) {
	base, err := loadDefaultLogoBase()
	if err != nil {
		return nil, err
	}
	bounds := base.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(img, img.Bounds(), base, bounds.Min, draw.Src)

	padX := 24
	lines, size, face, err := layoutDefaultLogoText(name, width-2*padX)
	if err != nil {
		return nil, err
	}
	defer face.Close()

	barHeight := int(math.Round(size * 1.28))
	if barHeight < 24 {
		barHeight = 24
	}
	gap := 4
	totalHeight := len(lines)*barHeight + (len(lines)-1)*gap
	y := (height - totalHeight) / 2

	barColor := image.NewUniform(color.NRGBA{R: 24, G: 18, B: 12, A: 158})
	textColor := image.NewUniform(color.NRGBA{R: 250, G: 243, B: 228, A: 255})
	metrics := face.Metrics()
	ascent, descent := metrics.Ascent.Ceil(), metrics.Descent.Ceil()
	textHeight := ascent + descent

	for _, line := range lines {
		draw.Draw(img, image.Rect(0, y, width, y+barHeight), barColor, image.Point{}, draw.Over)
		advance := font.MeasureString(face, line).Ceil()
		x := (width - advance) / 2
		baseline := y + (barHeight-textHeight)/2 + ascent
		drawer := font.Drawer{
			Dst:  img,
			Src:  textColor,
			Face: face,
			Dot:  fixed.P(x, baseline),
		}
		drawer.DrawString(line)
		y += barHeight + gap
	}

	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func cacheDefaultLogo(key string, data []byte) {
	defaultLogoCacheMu.Lock()
	defer defaultLogoCacheMu.Unlock()
	if _, exists := defaultLogoCache[key]; !exists && len(defaultLogoCache) >= defaultLogoCacheMax {
		clear(defaultLogoCache)
	}
	defaultLogoCache[key] = data
}

func defaultStationLogo(name string) ([]byte, error) {
	key := normalizeLogoName(name)
	defaultLogoCacheMu.Lock()
	cached := defaultLogoCache[key]
	defaultLogoCacheMu.Unlock()
	if cached != nil {
		return cached, nil
	}
	data, err := renderDefaultStationLogo(name)
	if err != nil {
		log.Printf("web: render default station logo for %q: %v", name, err)
		return nil, err
	}
	cacheDefaultLogo(key, data)
	return data, nil
}
