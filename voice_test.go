package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestConvertVoiceMemoToCAFWritesOpusCAF runs the real ffmpeg + afconvert
// path. It needs afconvert too: without it the helper falls back to ffmpeg's
// own CAF muxer, which refuses Opus from FFmpeg 8.1 on.
func TestConvertVoiceMemoToCAFWritesOpusCAF(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "afconvert"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	input := filepath.Join(t.TempDir(), "voice.ogg")
	gen := exec.CommandContext(context.Background(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=d=1", "-c:a", "libopus", input)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("failed to generate test input: %v: %s", err, out)
	}

	output, err := convertVoiceMemoToCAF(context.Background(), input)
	if err != nil {
		t.Fatalf("convertVoiceMemoToCAF failed: %v", err)
	}
	if filepath.Ext(output) != ".caf" {
		t.Fatalf("output path %q doesn't end in .caf", output)
	}
	assertOpusCAF(t, output)
}

// TestConvertVoiceMemoToCAFNameCollisions covers inputs whose Matrix filename
// matches an intermediate or output path. ffmpeg is stubbed with a script that
// copies a WAV input through (and, like ffmpeg, refuses to write onto its
// input), so only afconvert has to be real.
func TestConvertVoiceMemoToCAFNameCollisions(t *testing.T) {
	if _, err := exec.LookPath("afconvert"); err != nil {
		t.Skip("afconvert not available")
	}
	binDir := t.TempDir()
	stub := `#!/bin/sh
while [ $# -gt 1 ]; do
	[ "$1" = "-i" ] && in="$2"
	shift
done
[ "$in" = "$1" ] && { echo "output same as input" >&2; exit 1; }
cp "$in" "$1"
`
	if err := os.WriteFile(filepath.Join(binDir, "ffmpeg"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, name := range []string{"voice.wav", "voice.caf", "voice.CAF"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, name)
			wav := testSineWAV()
			if err := os.WriteFile(input, wav, 0o600); err != nil {
				t.Fatal(err)
			}

			output, err := convertVoiceMemoToCAF(context.Background(), input)
			if err != nil {
				t.Fatalf("convertVoiceMemoToCAF failed: %v", err)
			}
			if output == input || filepath.Ext(output) != ".caf" {
				t.Fatalf("output path %q, input %q", output, input)
			}
			assertOpusCAF(t, output)
			if got, err := os.ReadFile(input); err != nil || !bytes.Equal(got, wav) {
				t.Fatalf("input was modified or removed (err %v)", err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 2 {
				t.Fatalf("expected only input and output in temp dir, got %d entries", len(entries))
			}
		})
	}
}

// testSineWAV returns one second of a 440 Hz tone as 16-bit mono 8 kHz PCM.
func testSineWAV() []byte {
	const rate, samples = 8000, 8000
	var buf bytes.Buffer
	le := func(v any) {
		if err := binary.Write(&buf, binary.LittleEndian, v); err != nil {
			panic(err)
		}
	}
	buf.WriteString("RIFF")
	le(uint32(36 + samples*2))
	buf.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1)) // PCM
	le(uint16(1)) // mono
	le(uint32(rate))
	le(uint32(rate * 2))
	le(uint16(2))
	le(uint16(16))
	buf.WriteString("data")
	le(uint32(samples * 2))
	for i := 0; i < samples; i++ {
		le(int16(8000 * math.Sin(2*math.Pi*440*float64(i)/rate)))
	}
	return buf.Bytes()
}

// assertOpusCAF fails the test unless path is a CAF file with Opus audio.
func assertOpusCAF(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("failed to read output: %v", err)
	}
	if !bytes.HasPrefix(data, []byte("caff")) {
		t.Fatalf("output isn't a CAF file (starts with %q)", data[:min(4, len(data))])
	}
	// The desc chunk is "desc", an 8-byte size, an 8-byte sample rate, then the format ID.
	desc := bytes.Index(data, []byte("desc"))
	if desc < 0 || len(data) < desc+24 {
		t.Fatalf("CAF output has no desc chunk")
	}
	if formatID := string(data[desc+20 : desc+24]); formatID != "opus" {
		t.Fatalf("CAF format is %q, want \"opus\"", formatID)
	}
}
