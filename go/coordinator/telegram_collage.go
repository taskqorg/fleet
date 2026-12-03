package main

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"strconv"
)

func telegramCollage(frames []image.Image) ([]byte, error) {
	cols := min(len(frames), max(2, int(math.Ceil(math.Sqrt(float64(len(frames)))))))
	rows := (len(frames) + cols - 1) / cols
	const gap = 8
	width, height := min(560, 1680/cols), min(380, 1080/rows)
	overview := image.NewRGBA(image.Rect(0, 0, cols*width, rows*height))
	draw.Draw(overview, overview.Bounds(), image.NewUniform(color.RGBA{27, 31, 38, 255}), image.Point{}, draw.Src)
	for i, frame := range frames {
		at := image.Pt(i%cols*width, i/cols*height)
		tile := image.Rectangle{Min: at, Max: at.Add(image.Pt(width, height))}.Inset(gap)
		if tile.Empty() {
			continue
		}
		draw.Draw(overview, tile, image.NewUniform(color.RGBA{53, 59, 70, 255}), image.Point{}, draw.Src)
		telegramScaleFrame(overview, tile.Inset(1), frame)
		telegramFrameBadge(overview, tile, i+1)
	}
	var out bytes.Buffer
	err := png.Encode(&out, overview)
	return out.Bytes(), err
}

func telegramScaleFrame(dst *image.RGBA, tile image.Rectangle, src image.Image) {
	b := src.Bounds()
	ratio := min(float64(tile.Dx())/float64(b.Dx()), float64(tile.Dy())/float64(b.Dy()))
	w, h := max(1, int(ratio*float64(b.Dx()))), max(1, int(ratio*float64(b.Dy())))
	at := tile.Min.Add(image.Pt((tile.Dx()-w)/2, (tile.Dy()-h)/2))
	// ponytail: nearest-neighbor thumbnails in the overview. Each frame tap uploads the original bytes.
	for y := range h {
		for x := range w {
			dst.Set(at.X+x, at.Y+y, src.At(b.Min.X+x*b.Dx()/w, b.Min.Y+y*b.Dy()/h))
		}
	}
}

func telegramFrameBadge(dst *image.RGBA, tile image.Rectangle, number int) {
	// A small 3x5 bitmap for each digit keeps the collage independent of host fonts.
	digits := [...]uint16{0b111101101101111, 0b010110010010111, 0b111001111100111, 0b111001111001111, 0b101101111001001,
		0b111100111001111, 0b111100111101111, 0b111001001001001, 0b111101111101111, 0b111101111001111}
	label := strconv.Itoa(number)
	at := tile.Min.Add(image.Pt(5, 5))
	badge := image.Rectangle{Min: at, Max: at.Add(image.Pt(8+8*len(label), 18))}
	draw.Draw(dst, badge.Intersect(tile), image.NewUniform(color.RGBA{30, 35, 44, 255}), image.Point{}, draw.Src)
	for i, digit := range label {
		for pixel := range 15 {
			if digits[digit-'0']&(1<<(14-pixel)) == 0 {
				continue
			}
			p := at.Add(image.Pt(5+i*8+pixel%3*2, 4+pixel/3*2))
			draw.Draw(dst, (image.Rectangle{Min: p, Max: p.Add(image.Pt(2, 2))}).Intersect(tile), image.White, image.Point{}, draw.Src)
		}
	}
}
