package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

type probeStream struct {
	Index     int    `json:"index"`
	CodecType string `json:"codec_type"`
	CodecName string `json:"codec_name"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
}

type probeInfo struct {
	Streams []probeStream `json:"streams"`
	Format  struct {
		BitRate string `json:"bit_rate"`
	} `json:"format"`
}

func probeFile(ctx context.Context, path string) (*probeInfo, error) {
	out, err := exec.CommandContext(ctx, conf.Paths.Ffprobe, "-v", "error", "-print_format", "json", "-show_streams", "-show_format", path).Output()
	if err != nil {
		return nil, fmt.Errorf("ffprobe failed: %w", err)
	}
	var info probeInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

func runHLSMux(ctx context.Context, input, outDir string, codecArgs []string, logf func(string)) bool {
	args := []string{"-y", "-i", input}
	args = append(args, codecArgs...)
	args = append(args,
		"-f", "hls", "-hls_time", strconv.Itoa(conf.Remux.SegmentSec), "-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4", "-hls_flags", "single_file",
		"-hls_segment_filename", filepath.Join(outDir, "media.m4s"),
		filepath.Join(outDir, "index.m3u8"),
	)
	cmd := exec.CommandContext(ctx, conf.Paths.Ffmpeg, args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		logf("ffmpeg stderr tail: " + tail(stderr.String(), 800))
		return false
	}
	return true
}

func remuxToHLS(ctx context.Context, input, outDir string, logf func(string)) (string, error) {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	info, err := probeFile(ctx, input)
	if err != nil {
		return "", err
	}
	var v, a *probeStream
	for i := range info.Streams {
		s := &info.Streams[i]
		if s.CodecType == "video" && v == nil {
			v = s
		}
		if s.CodecType == "audio" && a == nil {
			a = s
		}
	}
	if v == nil {
		return "", errors.New("no video stream found in input")
	}
	args := []string{"-map", fmt.Sprintf("0:%d", v.Index)}
	audioName := "none"
	if a != nil {
		args = append(args, "-map", fmt.Sprintf("0:%d", a.Index))
		audioName = a.CodecName
	}
	args = append(args, "-c", "copy", "-sn", "-dn")
	if a != nil && a.CodecName == "aac" {
		args = append(args, "-bsf:a", "aac_adtstoasc")
	}
	logf(fmt.Sprintf("remuxing with stream copy (video %s, audio %s)", v.CodecName, audioName))
	if !runHLSMux(ctx, input, outDir, args, logf) {
		return "", errors.New("this file's codecs cannot be repackaged without re-encoding, which is disabled")
	}
	bw := conf.Remux.FallbackBandwidth
	if f, err := strconv.ParseFloat(info.Format.BitRate, 64); err == nil && f > 0 {
		bw = int(f)
	}
	w, h := v.Width, v.Height
	if w == 0 {
		w = conf.Remux.FallbackWidth
	}
	if h == 0 {
		h = conf.Remux.FallbackHeight
	}
	master := fmt.Sprintf("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%dx%d\nindex.m3u8\n", bw, w, h)
	path := filepath.Join(outDir, "master.m3u8")
	if err := os.WriteFile(path, []byte(master), 0o644); err != nil {
		return "", err
	}
	logf("repackage done (stream copy)")
	return path, nil
}
