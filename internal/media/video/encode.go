package video

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"

	"github.com/open-rails/contentkit/media"
)

// hlsRecipe identifies the encodes: a preset's outputs carry
// their hash with the source and the preset's spec (media.SpecFP) and are
// redone when it changes. The encoders (CPU or NVENC) are not part of them.
const (
	hlsRecipe = "codecs:%s|h264-high,hevc-main-hvc1-x265-closed,av1-svt-p%d|capped-crf:%s|k4-sc0|short-side:%s|native-below-%d|aspect:%g-%g|lanczos|max-4096-3840x2160|lvl51-52|max60fps|sar1|aac-128k-48k-2ch|sprite-10x10-short90-jpg|stage-per-rung|pt-top|v6"
)

// hlsFP is the fingerprint of an HLS preset's renditions, audio tracks and
// sprite from upload src (its source text tracks: subsFP).
func (e *Encoder) hlsFP(src media.File, h *media.HLS) string {
	ladder := make([]string, len(h.Rungs()))
	for i, n := range h.Rungs() {
		ladder[i] = strconv.Itoa(n)
	}
	codecs := make([]string, len(e.c.Codecs))
	for i, c := range e.c.Codecs {
		codecs[i] = string(c)
	}
	lo, hi := h.Aspects()
	recipe := fmt.Sprintf(hlsRecipe, strings.Join(codecs, ","), svtAV1Preset, rateTable(e.c.Codecs), strings.Join(ladder, ","), nativeBelow, lo, hi)
	if src.Range != media.RangeSDR {
		recipe += fmt.Sprintf(hdrRecipe, src.Range)
	}
	return mediastore.SpecFP(src, h, recipe)
}

// hdrRecipe is an HDR source's: SDR sources keep their fingerprints.
const hdrRecipe = "|hdr-%s:av1-10bit-hdr10-obu,sdr-zscale-hable-bt709|v1"

// rateTable lists each codec's capped CRF per rung class.
func rateTable(codecs []media.Codec) string {
	var rs []string
	for _, c := range codecs {
		for _, n := range []int{2160, 1440, 1080, 720, 480} {
			r := rung{n: n}.rate(c)
			rs = append(rs, fmt.Sprintf("%d/%d", r.crf, r.maxrate))
		}
	}
	return strings.Join(rs, ",")
}

// sourceDemuxers are the containers a source may be; playlists, concat lists,
// image sequences and devices never reach ffmpeg.
var sourceDemuxers = []string{"mov", "matroska", "avi", "mpegts", "flv", "ogg", "asf", "mpeg"}

// inputOptions confine the next input to local files of the given demuxers.
func inputOptions(demuxers []string) []string {
	return []string{"-protocol_whitelist", "file", "-format_whitelist", strings.Join(demuxers, ",")}
}

// remoteInputOptions permit only the protocols needed to read the worker's
// internally presigned object URL. The URL never comes from a job argument.
func remoteInputOptions(demuxers []string) []string {
	// Bound stalled storage reads so the job can retry.
	return []string{"-protocol_whitelist", "http,https,tcp,tls", "-format_whitelist", strings.Join(demuxers, ","), "-rw_timeout", "30000000"}
}

const (
	segmentSeconds = 4 // also the keyframe interval: one IDR starts each segment
	spriteCols     = 10
	spriteRows     = 10
	spriteShort    = 90
)

// pass is one ffmpeg run of a file's stage: its rung in codecs, and whether
// it also makes the sprite frames.
type pass struct {
	rung     rung
	codecs   []media.Codec
	sprite   bool
	noTracks bool    // audio and subtitles are already encoded
	start    float64 // zero for a whole-file pass
	duration float64 // zero for a whole-file pass
	enc      encoding
	observe  func(EncodeObservation)
}

// renditionName is a rendition's file name stem in a pass's directory.
func renditionName(n int, c media.Codec) string { return fmt.Sprintf("v%d-%s", n, c) }

// ladder runs one ffmpeg pass: the source is decoded once and scaled
// (lanczos) to the pass's rung, which is encoded in each codec and also
// feeds the sprite. Every audio track and subtitle is encoded alongside, for
// the downloads' mux.
func ladder(ctx context.Context, src, dir string, p plan, ps pass, fp *fileProgress) error {
	args := ladderArgs(src, dir, p, ps)
	started := time.Now()
	cpu, err := ffmpegProgress(ctx, fp.encoded, args...)
	if ps.observe != nil {
		outputSeconds := 0.0
		if err == nil {
			for _, c := range ps.codecs {
				name := filepath.Join(dir, renditionName(ps.rung.n, c))
				st, statErr := os.Stat(name + ".mp4")
				if statErr != nil {
					err = statErr
					break
				}
				pl, parseErr := parsePlaylist(name+".m3u8", st.Size())
				if parseErr != nil {
					err = parseErr
					break
				}
				for _, segment := range pl.segments {
					outputSeconds += segment.Seconds
				}
			}
		}
		ps.observe(EncodeObservation{SourceClass: sourceClass(p.width, p.height), Duration: time.Since(started),
			CPU: cpu, OutputSeconds: outputSeconds, Succeeded: err == nil})
	}
	if err != nil {
		return err
	}
	if !ps.sprite {
		return nil
	}
	return sprite(ctx, dir)
}

// ladderArgs is a pass's ffmpeg command line. An HDR source is scaled in
// 10 bits and tagged once; each SDR output and the sprite tone-map it.
func ladderArgs(src, dir string, p plan, ps pass) []string {
	var fc strings.Builder
	fmt.Fprintf(&fc, "[0:%d]", p.video)
	if p.limitFPS {
		fmt.Fprintf(&fc, "fps=%s,", strconv.FormatFloat(p.fps, 'f', -1, 64))
	}
	var outs []string
	for i := range ps.codecs {
		outs = append(outs, fmt.Sprintf("[v%d]", i))
	}
	if ps.sprite {
		outs = append(outs, "[sp]")
	}
	fmt.Fprintf(&fc, "scale=%d:%d:flags=lanczos", ps.rung.w, ps.rung.h)
	if p.color.hdr() {
		fc.WriteString(",format=yuv420p10le")
	}
	fc.WriteString(",setsar=1")
	if p.color.hdr() {
		fc.WriteString("," + p.color.setParams())
	} else if p.color.matrix == "gbr" {
		// An identity matrix is wrong for the 4:2:0 outputs, and SVT-AV1 refuses it.
		fc.WriteString(",setparams=colorspace=unknown")
	}
	if len(outs) > 1 {
		fmt.Fprintf(&fc, ",split=%d", len(outs))
	}
	fc.WriteString(strings.Join(outs, ""))
	streams := make([]string, len(ps.codecs))
	for i, c := range ps.codecs {
		streams[i] = fmt.Sprintf("[v%d]", i)
		if _, tm := p.color.output(c); tm {
			streams[i] = fmt.Sprintf("[t%d]", i)
			fmt.Fprintf(&fc, ";[v%d]%s%s", i, toneMap, streams[i])
		}
	}
	if ps.sprite {
		// Sprite frames leave the pass as PNGs and are tiled after: a tile filter
		// emits only at the end, and ffmpeg reports no progress until every
		// output has started.
		fmt.Fprintf(&fc, ";[sp]fps=1/%.9f,scale=%d:%d:flags=lanczos,setsar=1", p.duration/(spriteCols*spriteRows), p.tileW, p.tileH)
		if p.color.hdr() {
			fc.WriteString("," + toneMap)
		}
		fc.WriteString("[sprite]")
	}

	// Decoding and scaling gain little past 8 threads; each extra frame
	// thread holds more decoded frames.
	t := strconv.Itoa(min(ps.enc.threads, 8))
	// -y: a CPU retry after NVENC failed overwrites the failed pass's outputs.
	input := inputOptions(sourceDemuxers)
	if strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://") {
		input = remoteInputOptions(sourceDemuxers)
	}
	args := append([]string{"-v", "error", "-nostdin", "-y", "-threads", t}, input...)
	if ps.start > 0 {
		args = append(args, "-ss", strconv.FormatFloat(ps.start, 'f', 3, 64))
	}
	if ps.duration > 0 {
		args = append(args, "-t", strconv.FormatFloat(ps.duration, 'f', 3, 64))
	}
	args = append(args, "-i", src)
	if len(outs) > 0 {
		args = append(args, "-filter_complex_threads", t, "-filter_complex", fc.String())
	}
	// One muxer per rendition: a muxer shifts all its streams by the most
	// negative DTS (x264's B-frame delay), which would move an AV1
	// rendition sharing it and misalign it with its rungs from other passes.
	for i, c := range ps.codecs {
		v := filepath.Join(dir, renditionName(ps.rung.n, c))
		out, _ := p.color.output(c)
		args = append(args, "-map", streams[i])
		args = append(args, ps.enc.streamArgs(0, ps.rung, c, out)...)
		args = append(args, "-pix_fmt", out.pixFmt(ps.enc.encoders[c]), "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSeconds))
		args = append(args, hlsArgs(v+".mp4", v+".m3u8")...)
	}
	for i, a := range p.audio {
		if ps.noTracks {
			break
		}
		args = append(args, "-map", fmt.Sprintf("0:%d", a.index), "-c:a", "aac", "-b:a", "128k", "-ar", "48000", "-ac", "2")
		args = append(args, hlsArgs(filepath.Join(dir, fmt.Sprintf("a%d.mp4", i)), filepath.Join(dir, fmt.Sprintf("a%d.m3u8", i)))...)
	}
	for i, s := range p.subs {
		if ps.noTracks {
			break
		}
		args = append(args, "-map", fmt.Sprintf("0:%d", s.index))
		args = append(args, webvttArgs(filepath.Join(dir, fmt.Sprintf("s%d.vtt", i)))...)
	}
	if ps.sprite {
		args = append(args, "-map", "[sprite]", "-frames:v", strconv.Itoa(spriteCols*spriteRows), "-f", "image2", filepath.Join(dir, spriteFrames))
	}
	return args
}

func sourceClass(width, height int) string {
	switch {
	case max(width, height) <= 720:
		return "sd"
	case max(width, height) <= 1920:
		return "hd"
	default:
		return "uhd"
	}
}

func hlsArgs(segment, playlist string) []string {
	return []string{"-fflags", "+bitexact", "-flags", "+bitexact", "-muxdelay", "0", "-muxpreload", "0",
		"-map_metadata", "-1", "-map_chapters", "-1",
		"-f", "hls", "-hls_time", strconv.Itoa(segmentSeconds), "-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4", "-hls_flags", "single_file", "-hls_segment_filename", segment, playlist}
}

const spriteFrames = "t%03d.png"

// sprite tiles the pass's frames into sprite.jpg and removes them.
func sprite(ctx context.Context, dir string) error {
	args := append([]string{"-v", "error", "-nostdin"}, inputOptions([]string{"image2"})...)
	args = append(args, "-framerate", "1", "-i", filepath.Join(dir, spriteFrames),
		"-vf", fmt.Sprintf("tile=%dx%d", spriteCols, spriteRows), "-frames:v", "1", "-q:v", "4", "-f", "image2", "-y", filepath.Join(dir, "sprite.jpg"))
	if _, err := command(ctx, "ffmpeg", args...); err != nil {
		return err
	}
	frames, err := filepath.Glob(filepath.Join(dir, "t*.png"))
	for _, f := range frames {
		err = errors.Join(err, os.Remove(f))
	}
	return err
}

// mux stream-copies a rendition and an audio track ("" for none) into a
// faststart MP4. Output is byte-identical on retry.
func mux(ctx context.Context, video, audio, out string) error {
	own := inputOptions([]string{"mov"}) // our own renditions
	args := append(append([]string{"-v", "error", "-nostdin"}, own...), "-i", video)
	if audio != "" {
		args = append(append(args, own...), "-i", audio)
	}
	args = append(args, "-map", "0:v:0")
	if audio != "" {
		args = append(args, "-map", "1:a:0", "-disposition:a:0", "default")
	}
	args = append(args, "-c", "copy", "-map_metadata", "-1", "-map_chapters", "-1",
		"-fflags", "+bitexact", "-flags:v", "+bitexact", "-flags:a", "+bitexact", "-movflags", "+faststart", "-f", "mp4", "-y", out)
	_, err := command(ctx, "ffmpeg", args...)
	return err
}

// playlist is a parsed single-file fMP4 media playlist.
type playlist struct {
	init     int64 // init segment length at offset 0
	segments []media.Segment
}

// parsePlaylist reads ffmpeg's byte-range playlist and requires the file to be
// exactly [init][segment 0][segment 1]…, so a player can derive the init
// segment as bytes [0, segments[0].Offset).
func parsePlaylist(path string, fileSize int64) (playlist, error) {
	var pl playlist
	f, err := os.Open(path)
	if err != nil {
		return pl, err
	}
	defer f.Close()
	var seconds float64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			_, br, ok := strings.Cut(line, `BYTERANGE="`)
			if !ok {
				return pl, fmt.Errorf("%s: init segment without byte range", path)
			}
			length, offset, err := byteRange(strings.TrimSuffix(br, `"`))
			if err != nil || offset != 0 {
				return pl, fmt.Errorf("%s: init segment %q", path, br)
			}
			pl.init = length
		case strings.HasPrefix(line, "#EXTINF:"):
			v, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			if seconds, err = strconv.ParseFloat(v, 64); err != nil || seconds <= 0 || math.IsInf(seconds, 0) || math.IsNaN(seconds) {
				return pl, fmt.Errorf("%s: segment duration %q", path, v)
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			length, offset, err := byteRange(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
			if err != nil || seconds <= 0 {
				return pl, fmt.Errorf("%s: segment %q", path, line)
			}
			pl.segments = append(pl.segments, media.Segment{Offset: offset, Length: length, Seconds: math.Round(seconds*1e6) / 1e6})
			seconds = 0
		}
	}
	if err := sc.Err(); err != nil {
		return pl, err
	}
	if pl.init <= 0 || len(pl.segments) == 0 {
		return pl, fmt.Errorf("%s: no init segment or segments", path)
	}
	next := pl.init
	for _, s := range pl.segments {
		if s.Offset != next || s.Length <= 0 {
			return pl, fmt.Errorf("%s: segments are not contiguous at offset %d", path, s.Offset)
		}
		next += s.Length
	}
	if next != fileSize {
		return pl, fmt.Errorf("%s: segments cover %d of %d bytes", path, next, fileSize)
	}
	return pl, nil
}

func byteRange(v string) (length, offset int64, err error) {
	l, o, ok := strings.Cut(v, "@")
	if !ok {
		return 0, 0, errors.New("byte range without offset")
	}
	if length, err = strconv.ParseInt(l, 10, 64); err == nil {
		offset, err = strconv.ParseInt(o, 10, 64)
	}
	return length, offset, err
}

// bandwidth is the peak and average bits per second over the segments.
func bandwidth(segs []media.Segment) (peak, avg int) {
	var bits, secs, top float64
	for _, s := range segs {
		b := float64(s.Length * 8)
		top = math.Max(top, b/s.Seconds)
		bits += b
		secs += s.Seconds
	}
	return int(math.Ceil(top)), int(math.Ceil(bits / secs))
}

// renditionFrame is an encoded rendition's frame size.
func renditionFrame(ctx context.Context, path string) (w, h int, err error) {
	p, err := probe(ctx, path)
	if err != nil {
		return 0, 0, err
	}
	for _, s := range p.Streams {
		if s.CodecType == "video" {
			return s.Width, s.Height, nil
		}
	}
	return 0, 0, fmt.Errorf("%s: no video stream", path)
}

// maxCommandOutput caps stdout captured in memory by command (16 MiB).
const maxCommandOutput = 16 << 20

var errCommandOutputTooLarge = errors.New("tool stdout exceeds output limit")

// limitedBuffer captures at most limit bytes and fails writes past the cap so
// malformed media cannot OOM the worker via ffprobe/ffmpeg stdout.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len()+len(p) > l.limit {
		return 0, errCommandOutputTooLarge
	}
	return l.buf.Write(p)
}

// command runs a tool, killing it (SIGTERM, then SIGKILL) when ctx ends.
func command(ctx context.Context, name string, args ...string) ([]byte, error) {
	out := &limitedBuffer{limit: maxCommandOutput}
	if err := run(ctx, out, name, args...); err != nil {
		return nil, err
	}
	return out.buf.Bytes(), nil
}

// ffmpegProgress runs ffmpeg with -progress on stdout, passing each report's
// out_time in seconds to fn.
func ffmpegProgress(ctx context.Context, fn func(outTime float64), args ...string) (time.Duration, error) {
	_, cpu, err := ffmpegProgressTail(ctx, fn, args...)
	return cpu, err
}

// ffmpegProgressTail is ffmpegProgress returning the tail of ffmpeg's stderr.
func ffmpegProgressTail(ctx context.Context, fn func(outTime float64), args ...string) ([]byte, time.Duration, error) {
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = parseFFmpegProgress(pr, fn)
		_, _ = io.Copy(io.Discard, pr)
	}()
	stderr, cpu, err := runTail(ctx, pw, "ffmpeg", append([]string{"-progress", "pipe:1", "-nostats"}, args...)...)
	_ = pw.Close()
	<-done
	return stderr, cpu, err
}

func run(ctx context.Context, stdout io.Writer, name string, args ...string) error {
	_, _, err := runTail(ctx, stdout, name, args...)
	return err
}

// runTail runs a tool, returning the tail of its stderr.
func runTail(ctx context.Context, stdout io.Writer, name string, args ...string) ([]byte, time.Duration, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = toolProcAttr()
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	var stderr tail
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	err := cmd.Run()
	var cpu time.Duration
	if cmd.ProcessState != nil {
		cpu = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	diagnostics := redactToolURLs(stderr.b)
	if err != nil {
		if ctx.Err() != nil {
			return nil, cpu, ctx.Err()
		}
		return nil, cpu, fmt.Errorf("%s: %w: %s", name, err, diagnostics)
	}
	if message := prematureReadLine(stderr.b); message != nil {
		return nil, cpu, fmt.Errorf("%s: %s", name, redactToolURLs(message))
	}
	if stderr.prematureRead != nil {
		return nil, cpu, fmt.Errorf("%s: %s", name, redactToolURLs(stderr.prematureRead))
	}
	return diagnostics, cpu, nil
}

const prematureReadMessage = "Stream ends prematurely"

func prematureReadLine(stderr []byte) []byte {
	start := bytes.Index(stderr, []byte(prematureReadMessage))
	if start < 0 {
		return nil
	}
	line, _, _ := bytes.Cut(stderr[start:], []byte("\n"))
	return line
}

// ffmpeg and ffprobe echo failed input URLs. Those URLs can carry a signed
// read token, including when the input came from an internal concat list.
var toolURL = regexp.MustCompile(`(?i)https?://[^\s'"<>]+`)

func redactToolURLs(stderr []byte) []byte {
	return toolURL.ReplaceAll(stderr, []byte("[redacted URL]"))
}

// tail keeps the last 16 KiB of diagnostics and remembers a premature read
// even if later output pushes its message out of the tail.
type tail struct {
	b             []byte
	prematureRead []byte
}

func (t *tail) Write(p []byte) (int, error) {
	const limit = 16 << 10
	t.b = append(t.b, p...)
	if len(t.b) > limit {
		if t.prematureRead == nil {
			line := prematureReadLine(t.b)
			t.prematureRead = bytes.Clone(line[:min(len(line), limit)])
		}
		t.b = t.b[len(t.b)-limit:]
	}
	return len(p), nil
}
