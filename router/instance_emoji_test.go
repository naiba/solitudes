package router

import (
	"bytes"
	"image"
	"image/gif"
	"image/png"
	"testing"

	"github.com/naiba/solitudes/internal/model"
)

func TestInstanceEmojiImageLimits(t *testing.T) {
	var sample bytes.Buffer
	for _, size := range []int{512, 513} {
		sample.Reset()
		if err := png.Encode(&sample, image.NewRGBA(image.Rect(0, 0, size, 1))); err != nil {
			t.Fatal(err)
		}
		e := model.InstanceEmoji{}
		err := prepareEmoji(&e, sample.Bytes())
		if (size == 512) != (err == nil) || (err == nil && (e.MediaType != "image/png" || !bytes.Equal(e.Image, sample.Bytes()))) {
			t.Fatalf("width %d: %v", size, err)
		}
	}
	valid := pngBytes(t)
	for _, bad := range [][]byte{nil, valid[:len(valid)-12], append(valid, make([]byte, maxEmojiBytes)...), []byte("<svg/>")} {
		if err := prepareEmoji(&model.InstanceEmoji{}, bad); err == nil {
			t.Fatalf("accepted invalid image (%d bytes)", len(bad))
		}
	}
	sample.Reset()
	if err := gif.Encode(&sample, image.NewRGBA(image.Rect(0, 0, 2, 3)), nil); err != nil {
		t.Fatal(err)
	}
	e := model.InstanceEmoji{}
	if err := prepareEmoji(&e, sample.Bytes()); err != nil {
		t.Fatal(err)
	}
	static, err := png.Decode(bytes.NewReader(e.Still))
	if err != nil || static.Bounds().Dx() != 2 || static.Bounds().Dy() != 3 || e.MediaType != "image/gif" || !bytes.Equal(sample.Bytes(), e.Image) {
		t.Fatalf("invalid GIF or static fallback: %v", err)
	}
}
