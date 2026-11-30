// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

// Package imgutil holds the few image helpers the harness needs: a
// deterministic placeholder PNG for fake providers, and a cheap way to
// read an image's dimensions and format.
package imgutil

import (
	"bytes"
	"crypto/sha256"
	"image"
	"image/color"
	_ "image/gif"  // register decoder for DecodeConfig
	_ "image/jpeg" // register decoder for DecodeConfig
	"image/png"
)

// maxPlaceholderSide caps placeholder images so fake runs stay small.
const maxPlaceholderSide = 96

// Placeholder renders a small PNG whose colors are derived from key:
// the same key always yields the same bytes, different keys yield
// visibly different images. width and height set the aspect ratio
// (scaled down to at most 96 pixels on the long side); zero means
// square.
func Placeholder(key string, width, height int) []byte {
	w, h := scaleDown(width, height)
	sum := sha256.Sum256([]byte(key))
	a := color.RGBA{sum[0], sum[1], sum[2], 255}
	b := color.RGBA{sum[3], sum[4], sum[5], 255}
	band := 4 + int(sum[6]%12)

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := a
			if ((x+y)/band)%2 == 1 {
				c = b
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img) // encoding an in-memory RGBA cannot fail
	return buf.Bytes()
}

// Solid renders a w x h PNG filled with one color.
func Solid(c color.RGBA, w, h int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// Info reports an encoded image's dimensions and format ("png",
// "jpeg", "gif"). ok is false when the bytes are not a decodable image
// in one of those formats.
func Info(data []byte) (width, height int, format string, ok bool) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, "", false
	}
	return cfg.Width, cfg.Height, format, true
}

func scaleDown(width, height int) (int, int) {
	if width <= 0 || height <= 0 {
		return 64, 64
	}
	long := max(width, height)
	if long <= maxPlaceholderSide {
		return width, height
	}
	w := max(1, width*maxPlaceholderSide/long)
	h := max(1, height*maxPlaceholderSide/long)
	return w, h
}
