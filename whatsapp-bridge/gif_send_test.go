package main

import (
	"bytes"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func writeTestGif(t *testing.T, w, h int, delays []int) string {
	t.Helper()
	pal := color.Palette{color.White, color.RGBA{0x2a, 0x6f, 0xdb, 0xff}}
	g := &gif.GIF{Config: image.Config{Width: w, Height: h, ColorModel: pal}}
	for i, d := range delays {
		img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		for x := 0; x < (i+1)*w/len(delays); x++ {
			for y := 0; y < h; y++ {
				img.SetColorIndex(x, y, 1)
			}
		}
		g.Image = append(g.Image, img)
		g.Delay = append(g.Delay, d)
	}
	p := filepath.Join(t.TempDir(), "t.gif")
	f, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := gif.EncodeAll(f, g); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestReadGifMeta(t *testing.T) {
	p := writeTestGif(t, 801, 615, []int{240, 240, 600}) // 10.8 s, odd sizes
	m := readGifMeta(p)
	if m.Width != 801 || m.Height != 615 {
		t.Fatalf("size = %dx%d", m.Width, m.Height)
	}
	if m.Seconds != 11 {
		t.Fatalf("seconds = %d, want 11 (rounded up)", m.Seconds)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(m.Thumbnail))
	if err != nil {
		t.Fatalf("thumbnail is not a JPEG: %v", err)
	}
	if cfg.Width != 72 || cfg.Height > 72 {
		t.Fatalf("thumbnail = %dx%d, want 72 on the long side", cfg.Width, cfg.Height)
	}
}

func TestReadGifMetaNotAGif(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.gif")
	os.WriteFile(p, []byte("not a gif"), 0o644)
	if m := readGifMeta(p); m.Width != 0 || m.Thumbnail != nil {
		t.Fatalf("expected empty meta, got %+v", m)
	}
}

func TestGifToMP4(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	p := writeTestGif(t, 801, 615, []int{50, 50})
	out, err := gifToMP4(p)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(out)
	b, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=codec_name,profile,pix_fmt,width,height", "-of", "csv=p=0", out).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := string(bytes.TrimSpace(b)); got != "h264,Constrained Baseline,800,614,yuv420p" {
		t.Fatalf("ffprobe = %q, want h264 Constrained Baseline yuv420p 800x614 (even sizes)", got)
	}
	a, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "a", "-show_entries", "stream=index", "-of", "csv=p=0", out).Output()
	if len(bytes.TrimSpace(a)) != 0 {
		t.Fatalf("expected no audio stream")
	}
}
