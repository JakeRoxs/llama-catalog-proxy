package benchmark

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
)

const (
	VisionWorkloadName     = "quadrant_color_identification"
	VisionWorkloadVersion  = "vision-1"
	VisionImageWidth       = 64
	VisionImageHeight      = 64
	MaxVisionImageBytes    = 16 << 10
	MaxVisionRequestBytes  = 48 << 10
	MaxVisionResponseBytes = 64 << 10
	MaxVisionOutputTokens  = 32
)

type VisionFixture struct {
	MIMEType string
	Width    int
	Height   int
	PNG      []byte
	Expected string
}

// BuildVisionFixture returns a small deterministic quadrant image. The image
// bytes and expected answer are transient benchmark inputs and must not be
// copied into persisted run records.
func BuildVisionFixture() (VisionFixture, error) {
	img := image.NewRGBA(image.Rect(0, 0, VisionImageWidth, VisionImageHeight))
	colors := [...]color.RGBA{
		{R: 220, G: 30, B: 30, A: 255},
		{R: 20, G: 180, B: 40, A: 255},
		{R: 25, G: 70, B: 210, A: 255},
		{R: 230, G: 200, B: 20, A: 255},
	}
	for y := 0; y < VisionImageHeight; y++ {
		for x := 0; x < VisionImageWidth; x++ {
			index := 0
			if x >= VisionImageWidth/2 {
				index++
			}
			if y >= VisionImageHeight/2 {
				index += 2
			}
			img.SetRGBA(x, y, colors[index])
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		return VisionFixture{}, errors.New("could not encode vision fixture")
	}
	if encoded.Len() == 0 || encoded.Len() > MaxVisionImageBytes {
		return VisionFixture{}, errors.New("generated vision fixture exceeds its byte limit")
	}
	return VisionFixture{
		MIMEType: "image/png",
		Width:    VisionImageWidth,
		Height:   VisionImageHeight,
		PNG:      encoded.Bytes(),
		Expected: "red, green, blue, yellow",
	}, nil
}
