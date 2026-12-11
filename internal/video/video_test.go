package video

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var (
	mp4Header = []byte("\x00\x00\x00\x14ftypisom\x00\x00\x02\x00isom")
	movHeader = []byte("\x00\x00\x00\x14ftypqt  \x00\x00\x02\x00qt  ")
	aviHeader = []byte("RIFF\x04\x00\x00\x00AVI ")
)

func ebmlHeader(docType string) []byte {
	// DocTypeVersion precedes DocType. The header size uses a two-byte VINT.
	body := []byte("\x42\x87\x81\x04\x42\x82")
	body = append(body, 0x80|byte(len(docType)))
	body = append(body, docType...)
	return append([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x40, byte(len(body))}, body...)
}

func TestProcessDirect(t *testing.T) {
	for _, tc := range []struct {
		filename string
		data     []byte
		mime     string
		ext      string
	}{
		{"../../user-upload.MP4", mp4Header, MimeMP4, ".mp4"},
		{"web.webm", ebmlHeader("webm"), MimeWebM, ".webm"},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "uploads")
			got, err := Process(bytes.NewReader(tc.data), tc.filename, ProcessOptions{
				MaxUploadSize: int64(len(tc.data)),
				OutputDir:     dir,
				FFmpegPath:    filepath.Join(dir, "missing-ffmpeg"),
			})
			if err != nil {
				t.Fatal(err)
			}
			assertSavedVideo(t, got, dir, tc.data, tc.mime, tc.ext, false)
		})
	}
}

func TestProcessRejectsInvalidUploads(t *testing.T) {
	for _, tc := range []struct {
		name     string
		filename string
		data     []byte
		limit    int64
		wantErr  error
	}{
		{"wrong extension", "wrong.webm", mp4Header, 0, ErrMIMEMismatch},
		{"QuickTime disguised as MP4", "wrong.mp4", movHeader, 0, ErrMIMEMismatch},
		{"Matroska disguised as WebM", "wrong.webm", ebmlHeader("matroska"), 0, ErrMIMEMismatch},
		{"WebM disguised as Matroska", "wrong.mkv", ebmlHeader("webm"), 0, ErrMIMEMismatch},
		{"unknown video extension", "wrong.txt", mp4Header, 0, ErrMIMEMismatch},
		{"unknown content", "unknown.mp4", []byte("not a video"), 0, ErrUnsupportedType},
		{"unknown EBML document", "unknown.webm", ebmlHeader("unknown"), 0, ErrUnsupportedType},
		{"Windows executable with embedded ftyp", "bad.mp4", append([]byte("MZ\x00\x14"), mp4Header[4:]...), 0, ErrUnsupportedType},
		{"ELF executable", "bad.mp4", []byte("\x7fELFftypisom\x00\x00\x00\x00"), 0, ErrUnsupportedType},
		{"script", "bad.webm", []byte("#!/bin/sh\nwebm"), 0, ErrUnsupportedType},
		{"truncated MP4", "bad.mp4", mp4Header[:12], 0, ErrCorruptVideo},
		{"truncated WebM", "bad.webm", ebmlHeader("webm")[:15], 0, ErrCorruptVideo},
		{"webm text outside DocType", "bad.webm", []byte("\x1a\x45\xdf\xa3\x87\x42\x81\x84webm"), 0, ErrCorruptVideo},
		{"over size limit", "big.mp4", mp4Header, int64(len(mp4Header) - 1), ErrFileTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			got, err := Process(bytes.NewReader(tc.data), tc.filename, ProcessOptions{
				MaxUploadSize: tc.limit,
				OutputDir:     dir,
			})
			if got != nil || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Process = (%+v, %v), want (nil, %v)", got, err, tc.wantErr)
			}
			assertFiles(t, dir)
		})
	}
}

func TestProcessRequiresOutputDir(t *testing.T) {
	_, err := Process(bytes.NewReader(mp4Header), "video.mp4", ProcessOptions{})
	if !errors.Is(err, ErrNoOutputDir) {
		t.Fatalf("Process error = %v, want %v", err, ErrNoOutputDir)
	}
}

func TestProcessFFmpegUnavailable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	if HasFFmpeg() {
		t.Fatal("HasFFmpeg reported an executable in an empty PATH directory")
	}
	for _, path := range []string{"", filepath.Join(dir, "missing-ffmpeg")} {
		result, err := Process(bytes.NewReader(movHeader), "video.mov", ProcessOptions{
			OutputDir:  dir,
			FFmpegPath: path,
		})
		if result != nil || !errors.Is(err, ErrFFmpegUnavailable) {
			t.Fatalf("Process = (%+v, %v), want (nil, %v)", result, err, ErrFFmpegUnavailable)
		}
		assertFiles(t, dir)
	}
}

func TestProcessTranscodes(t *testing.T) {
	for _, tc := range []struct {
		filename string
		data     []byte
		format   string
	}{
		{"../../-private.mov", movHeader, "mov"},
		{"phone.M4V", mp4Header, "mov"},
		{"recording.mkv", ebmlHeader("matroska"), "matroska"},
		{"camera.avi", aviHeader, "avi"},
	} {
		t.Run(tc.filename, func(t *testing.T) {
			dir := t.TempDir()
			ffmpeg := fakeFFmpeg(t, "success", tc.format, tc.data)
			got, err := Process(bytes.NewReader(tc.data), tc.filename, ProcessOptions{
				OutputDir:  dir,
				FFmpegPath: ffmpeg,
			})
			if err != nil {
				t.Fatal(err)
			}
			assertSavedVideo(t, got, dir, mp4Header, MimeMP4, ".mp4", true)
		})
	}
}

func TestProcessTranscodeCleansUp(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		wantErr error
	}{
		{"failure", ErrTranscodeFailed},
		{"invalid output", ErrTranscodeFailed},
		{"oversized output", ErrFileTooLarge},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			dir := t.TempDir()
			ffmpeg := fakeFFmpeg(t, tc.mode, "mov", movHeader)
			got, err := Process(bytes.NewReader(movHeader), "video.mov", ProcessOptions{
				MaxUploadSize: int64(len(movHeader)),
				OutputDir:     dir,
				FFmpegPath:    ffmpeg,
			})
			if got != nil || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Process = (%+v, %v), want (nil, %v)", got, err, tc.wantErr)
			}
			if tc.mode == "failure" {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 6 {
					t.Fatalf("expected mock to fail after writing a partial result, got %v", err)
				}
			}
			assertFiles(t, dir)
		})
	}
}

func assertSavedVideo(t *testing.T, got *ProcessedVideo, dir string, data []byte, mime, ext string, transcoded bool) {
	t.Helper()
	if got == nil {
		t.Fatal("no processed video")
	}
	if got.MimeType != mime || got.Size != int64(len(data)) || got.Transcoded != transcoded {
		t.Fatalf("unexpected video metadata: %+v", got)
	}
	if filepath.Base(got.Filename) != got.Filename || filepath.Ext(got.Filename) != ext ||
		got.Path != filepath.ToSlash(filepath.Join(dir, got.Filename)) {
		t.Fatalf("unexpected path and filename: %+v", got)
	}
	saved, err := os.ReadFile(got.Path)
	if err != nil || !bytes.Equal(saved, data) {
		t.Fatalf("saved data = %x, %v, want %x", saved, err, data)
	}
	assertFiles(t, dir, got.Filename)
}

func assertFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(files))
	for _, file := range files {
		got = append(got, file.Name())
	}
	if strings.Join(got, ",") != strings.Join(names, ",") {
		t.Fatalf("files in %s = %q, want %q", dir, got, names)
	}
}

func fakeFFmpeg(t *testing.T, mode, format string, input []byte) string {
	t.Helper()
	t.Setenv("SORUS_TEST_FFMPEG_MODE", mode)
	t.Setenv("SORUS_TEST_FFMPEG_FORMAT", format)
	t.Setenv("SORUS_TEST_FFMPEG_INPUT", fmt.Sprintf("%x", input))
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMain(m *testing.M) {
	mode := os.Getenv("SORUS_TEST_FFMPEG_MODE")
	if mode == "" {
		os.Exit(m.Run())
	}
	os.Exit(runFakeFFmpeg(mode, os.Args[1:]))
}

func runFakeFFmpeg(mode string, args []string) int {
	wantBegin := []string{"-nostdin", "-y", "-protocol_whitelist", "file", "-f", os.Getenv("SORUS_TEST_FFMPEG_FORMAT"), "-i"}
	wantEnd := []string{
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-crf", "23",
		"-c:a", "aac", "-b:a", "128k", "-movflags", "+faststart",
		"-map_metadata", "-1", "-map_metadata:s", "-1", "-map_chapters", "-1",
	}
	if len(args) != len(wantBegin)+len(wantEnd)+2 ||
		!reflect.DeepEqual(args[:len(wantBegin)], wantBegin) ||
		!reflect.DeepEqual(args[len(wantBegin)+1:len(args)-1], wantEnd) {
		return 2
	}
	in, out := args[len(wantBegin)], args[len(args)-1]
	if !filepath.IsAbs(in) || !filepath.IsAbs(out) ||
		!strings.HasPrefix(filepath.Base(in), "input-") || filepath.Ext(out) != ".mp4" {
		return 3
	}
	data, err := os.ReadFile(in)
	if err != nil || fmt.Sprintf("%x", data) != os.Getenv("SORUS_TEST_FFMPEG_INPUT") {
		return 4
	}
	output := mp4Header
	switch mode {
	case "invalid output":
		output = []byte("broken")
	case "oversized output":
		output = append(bytes.Clone(mp4Header), 0)
	}
	if err := os.WriteFile(out, output, 0o600); err != nil {
		return 5
	}
	if mode == "failure" {
		return 6
	}
	return 0
}
