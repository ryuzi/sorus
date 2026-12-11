// Package video はアップロード動画のコンテナを検証し、配信用の MP4 または WebM として保存する。
package video

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultMaxVideoSize   int64 = 50 << 20
	CloudflareMaxFileSize int64 = 25 << 20

	MimeMP4  = "video/mp4"
	MimeWebM = "video/webm"

	transcodeTimeout = 5 * time.Minute
)

var (
	ErrFileTooLarge      = errors.New("video: file exceeds upload size limit")
	ErrUnsupportedType   = errors.New("video: unsupported or unrecognized video type")
	ErrMIMEMismatch      = errors.New("video: file extension does not match content")
	ErrCorruptVideo      = errors.New("video: corrupt video container header")
	ErrFFmpegUnavailable = errors.New("video: ffmpeg is unavailable")
	ErrTranscodeFailed   = errors.New("video: ffmpeg transcoding failed")
	ErrNoOutputDir       = errors.New("video: output directory is not specified")
)

type ProcessedVideo struct {
	Path       string `json:"path"`
	Filename   string `json:"filename"`
	MimeType   string `json:"mime_type"`
	Size       int64  `json:"size"`
	Transcoded bool   `json:"transcoded"`
}

type ProcessOptions struct {
	MaxUploadSize int64  // 既定 50 MiB。変換後の出力にも適用する。
	OutputDir     string // 保存先ディレクトリ
	FFmpegPath    string // 空の場合は PATH 上の ffmpeg を使う。
}

// HasFFmpeg は PATH 上に ffmpeg があるかを返す。
func HasFFmpeg() bool {
	_, err := exec.LookPath("ffmpeg")
	return err == nil
}

// Process は動画のコンテナを検証して保存する。Path は OutputDir を前置した
// スラッシュ区切りのパスで、Filename は保存したファイルの名前を返す。
func Process(r io.Reader, filename string, opts ProcessOptions) (*ProcessedVideo, error) {
	if opts.OutputDir == "" {
		return nil, ErrNoOutputDir
	}
	maxSize := opts.MaxUploadSize
	if maxSize <= 0 {
		maxSize = DefaultMaxVideoSize
	}
	if err := os.MkdirAll(opts.OutputDir, 0o755); err != nil {
		return nil, fmt.Errorf("video: create output directory: %w", err)
	}

	// 保存先と同じファイルシステムで作業し、検証済みの結果をリネームで公開する。
	stage, err := os.MkdirTemp(opts.OutputDir, ".video-*")
	if err != nil {
		return nil, fmt.Errorf("video: create staging directory: %w", err)
	}
	defer os.RemoveAll(stage)

	input, size, format, err := stageUpload(r, stage, maxSize)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(filepath.Ext(filename))
	mime, outputExt, demuxer := outputFormat(ext, format)
	if mime == "" {
		return nil, ErrMIMEMismatch
	}

	name := strings.ToLower(rand.Text()) + outputExt
	output := input
	transcoded := demuxer != ""
	if transcoded {
		output = filepath.Join(stage, name)
		size, err = transcode(input, output, demuxer, opts.FFmpegPath, maxSize)
		if err != nil {
			return nil, err
		}
	}

	path := filepath.Join(opts.OutputDir, name)
	if err := os.Rename(output, path); err != nil {
		return nil, fmt.Errorf("video: publish output: %w", err)
	}
	return &ProcessedVideo{
		Path: filepath.ToSlash(path), Filename: name, MimeType: mime,
		Size: size, Transcoded: transcoded,
	}, nil
}

func stageUpload(r io.Reader, dir string, maxSize int64) (string, int64, containerFormat, error) {
	file, err := os.CreateTemp(dir, "input-*")
	if err != nil {
		return "", 0, 0, fmt.Errorf("video: create upload file: %w", err)
	}

	size, copyErr := io.Copy(file, io.LimitReader(r, maxSize))
	if copyErr == nil && size == maxSize {
		// 上限まで書き込んだ場合だけ、残りがあるかを確認する。
		var extra [1]byte
		_, copyErr = io.ReadFull(r, extra[:])
		switch copyErr {
		case nil:
			copyErr = ErrFileTooLarge
		case io.EOF:
			copyErr = nil
		}
	}
	var format containerFormat
	var formatErr error
	if copyErr == nil {
		format, formatErr = detectFormat(file, size)
	}
	closeErr := file.Close()
	switch {
	case copyErr != nil:
		return "", 0, 0, fmt.Errorf("video: read upload: %w", copyErr)
	case formatErr != nil:
		return "", 0, 0, formatErr
	case closeErr != nil:
		return "", 0, 0, fmt.Errorf("video: close upload file: %w", closeErr)
	}
	return file.Name(), size, format, nil
}

type containerFormat int

const (
	formatMP4 containerFormat = iota + 1
	formatQuickTime
	formatWebM
	formatMatroska
	formatAVI
)

func outputFormat(ext string, format containerFormat) (mime, outputExt, demuxer string) {
	switch {
	case ext == ".mp4" && format == formatMP4:
		return MimeMP4, ".mp4", ""
	case ext == ".webm" && format == formatWebM:
		return MimeWebM, ".webm", ""
	case ext == ".mov" && (format == formatQuickTime || format == formatMP4),
		ext == ".m4v" && format == formatMP4:
		return MimeMP4, ".mp4", "mov"
	case ext == ".mkv" && format == formatMatroska:
		return MimeMP4, ".mp4", "matroska"
	case ext == ".avi" && format == formatAVI:
		return MimeMP4, ".mp4", "avi"
	default:
		return "", "", ""
	}
}

func detectFormat(r io.ReaderAt, size int64) (containerFormat, error) {
	var buf [16]byte
	n, err := r.ReadAt(buf[:], 0)
	if err != nil && err != io.EOF {
		return 0, fmt.Errorf("video: read container header: %w", err)
	}
	header := string(buf[:n])
	switch {
	case strings.HasPrefix(header, "MZ"), strings.HasPrefix(header, "\x7fELF"), strings.HasPrefix(header, "#!"):
		return 0, ErrUnsupportedType
	case n >= 8 && header[4:8] == "ftyp":
		return detectBMFF(r, buf[:n], size)
	case strings.HasPrefix(header, "\x1a\x45\xdf\xa3"):
		return detectEBML(r, size)
	case n >= 12 && header[:4] == "RIFF" && header[8:12] == "AVI ":
		return formatAVI, nil
	default:
		return 0, ErrUnsupportedType
	}
}

func detectBMFF(r io.ReaderAt, header []byte, fileSize int64) (containerFormat, error) {
	boxSize := uint64(binary.BigEndian.Uint32(header[:4]))
	headerSize := uint64(8)
	brand := header[8:]
	switch boxSize {
	case 0:
		boxSize = uint64(fileSize)
	case 1:
		var extendedBrand [4]byte
		if len(header) < 16 {
			return 0, ErrCorruptVideo
		}
		if _, err := r.ReadAt(extendedBrand[:], 16); err != nil {
			return 0, ErrCorruptVideo
		}
		boxSize = binary.BigEndian.Uint64(header[8:16])
		headerSize = 16
		brand = extendedBrand[:]
	}
	if len(brand) < 4 || boxSize < headerSize+8 || boxSize > uint64(fileSize) || (boxSize-headerSize-8)%4 != 0 {
		return 0, ErrCorruptVideo
	}
	if string(brand[:4]) == "qt  " {
		return formatQuickTime, nil
	}
	return formatMP4, nil
}

func detectEBML(r io.ReaderAt, fileSize int64) (containerFormat, error) {
	header := bufio.NewReader(io.NewSectionReader(r, 4, fileSize-4))
	length, err := readEBMLInt(header, false)
	if err != nil || length > uint64(fileSize-4) {
		return 0, ErrCorruptVideo
	}
	fields := &io.LimitedReader{R: header, N: int64(length)}
	var foundDocType bool
	var format containerFormat
	for fields.N > 0 {
		id, err := readEBMLInt(fields, true)
		if err != nil {
			return 0, ErrCorruptVideo
		}
		length, err := readEBMLInt(fields, false)
		if err != nil || length > uint64(fields.N) {
			return 0, ErrCorruptVideo
		}

		const docTypeID = 0x4282
		if id != docTypeID {
			if length > 0 {
				if _, err := io.CopyN(io.Discard, fields, int64(length)); err != nil {
					return 0, ErrCorruptVideo
				}
			}
			continue
		}
		if foundDocType || length == 0 {
			return 0, ErrCorruptVideo
		}
		foundDocType = true
		var docType [8]byte
		if length > uint64(len(docType)) {
			return 0, ErrUnsupportedType
		}
		if _, err := io.ReadFull(fields, docType[:length]); err != nil {
			return 0, ErrCorruptVideo
		}
		switch string(docType[:length]) {
		case "webm":
			format = formatWebM
		case "matroska":
			format = formatMatroska
		}
	}
	if !foundDocType {
		return 0, ErrCorruptVideo
	}
	if format == 0 {
		return 0, ErrUnsupportedType
	}
	return format, nil
}

// readEBMLInt は先頭の立っているビットから VINT の幅を読む。
// 要素 ID は幅ビットを含み、サイズは幅ビットを除いた値になる。
func readEBMLInt(r io.Reader, isID bool) (uint64, error) {
	var raw [8]byte
	if _, err := io.ReadFull(r, raw[:1]); err != nil {
		return 0, err
	}
	width := bits.LeadingZeros8(raw[0]) + 1
	if width > len(raw) || (isID && width > 4) {
		return 0, ErrCorruptVideo
	}
	if _, err := io.ReadFull(r, raw[1:width]); err != nil {
		return 0, err
	}
	if !isID {
		raw[0] &= 0xff >> width
	}
	var value uint64
	for _, b := range raw[:width] {
		value = value<<8 | uint64(b)
	}
	if !isID && value == (uint64(1)<<(7*width))-1 {
		return 0, ErrCorruptVideo
	}
	return value, nil
}

func transcode(input, output, demuxer, ffmpeg string, maxSize int64) (int64, error) {
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	binary, err := exec.LookPath(ffmpeg)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrFFmpegUnavailable, err)
	}
	input, err = filepath.Abs(input)
	if err != nil {
		return 0, fmt.Errorf("%w: resolve input path: %v", ErrTranscodeFailed, err)
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return 0, fmt.Errorf("%w: resolve output path: %v", ErrTranscodeFailed, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), transcodeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary,
		"-nostdin", "-y", "-protocol_whitelist", "file", "-f", demuxer, "-i", input,
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast", "-crf", "23",
		"-c:a", "aac", "-b:a", "128k", "-movflags", "+faststart",
		"-map_metadata", "-1", "-map_metadata:s", "-1", "-map_chapters", "-1", output,
	)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return 0, fmt.Errorf("%w: %w", ErrTranscodeFailed, err)
	}

	file, err := os.Open(output)
	if err != nil {
		return 0, fmt.Errorf("%w: open output: %v", ErrTranscodeFailed, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return 0, fmt.Errorf("%w: stat output: %v", ErrTranscodeFailed, err)
	}
	if info.Size() > maxSize {
		return 0, ErrFileTooLarge
	}
	format, err := detectFormat(file, info.Size())
	if err != nil || format != formatMP4 {
		return 0, fmt.Errorf("%w: invalid MP4 output", ErrTranscodeFailed)
	}
	return info.Size(), nil
}
