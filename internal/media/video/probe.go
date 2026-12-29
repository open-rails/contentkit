package video

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	mediastore "github.com/open-rails/contentkit/internal/mediastore"
	"github.com/open-rails/contentkit/media"
)

type probeResult struct {
	// Version is probeVersion when this worker probed it: a run's probe is
	// reused only then.
	Version int `json:"version,omitempty"`
	// Packets and MaxFPS are plan-time facts kept with the encode runs: the
	// video stream's real packets and the upload's output rate cap.
	Packets *packetScan `json:"packets,omitempty"`
	MaxFPS  float64     `json:"max_fps,omitempty"`
	// Frame is an HDR source's first frame's side data: HDR10 metadata
	// carried in the bitstream rather than the container.
	Frame   []sideData    `json:"frame,omitempty"`
	Streams []probeStream `json:"streams"`
	Format  struct {
		Duration   string `json:"duration"`
		StartTime  string `json:"start_time"`
		FormatName string `json:"format_name"`
		Tags       struct {
			Language string `json:"language"`
			Title    string `json:"title"`
		} `json:"tags"`
	} `json:"format"`
}

type probeStream struct {
	Index      int    `json:"index"`
	CodecType  string `json:"codec_type"`
	CodecName  string `json:"codec_name"`
	CodecTag   string `json:"codec_tag_string"`
	Profile    string `json:"profile"`
	Level      int    `json:"level"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	SAR        string `json:"sample_aspect_ratio"`
	PixFmt     string `json:"pix_fmt"`
	FieldOrder string `json:"field_order"`
	Range      string `json:"color_range,omitempty"`
	Matrix     string `json:"color_space,omitempty"`
	Transfer   string `json:"color_transfer,omitempty"`
	Primaries  string `json:"color_primaries,omitempty"`
	StartTime  string `json:"start_time"`
	Duration   string `json:"duration"`
	AvgRate    string `json:"avg_frame_rate"`
	Rate       string `json:"r_frame_rate"`
	Tags       struct {
		Language string `json:"language"`
		Title    string `json:"title"`
		Rotate   string `json:"rotate"`
		Duration string `json:"DURATION"`
	} `json:"tags"`
	Disposition struct {
		Default     int `json:"default"`
		Forced      int `json:"forced"`
		AttachedPic int `json:"attached_pic"`
	} `json:"disposition"`
	SideData []sideData `json:"side_data_list"`
}

// sideData is a stream's or frame's side data as ffprobe prints it: a
// rotation or display matrix, or HDR10 static metadata (chromaticities and
// luminances as "n/d", light levels in cd/m²).
type sideData struct {
	Type          string  `json:"side_data_type,omitempty"`
	DisplayMatrix string  `json:"displaymatrix,omitempty"`
	Rotation      float64 `json:"rotation"`
	RedX          string  `json:"red_x,omitempty"`
	RedY          string  `json:"red_y,omitempty"`
	GreenX        string  `json:"green_x,omitempty"`
	GreenY        string  `json:"green_y,omitempty"`
	BlueX         string  `json:"blue_x,omitempty"`
	BlueY         string  `json:"blue_y,omitempty"`
	WhiteX        string  `json:"white_point_x,omitempty"`
	WhiteY        string  `json:"white_point_y,omitempty"`
	MinLum        string  `json:"min_luminance,omitempty"`
	MaxLum        string  `json:"max_luminance,omitempty"`
	MaxContent    int     `json:"max_content,omitempty"`
	MaxAverage    int     `json:"max_average,omitempty"`
}

// packetScan is a stream's packets as demuxed: their count and the span of
// their timestamps, seconds on the container's clock. A packet without a
// presentation time is placed by its decode time (AVI's packed DivX has few
// of the former); one with neither is not counted.
type packetScan struct {
	Count int     `json:"count"`
	Start float64 `json:"start"`
	End   float64 `json:"end"` // the last packet's end
	// Last is the last packet's start: no frame starts after it. Probes of
	// probeVersion 2 lack it.
	Last *float64 `json:"last,omitempty"`

	demuxed int // every packet, timed or not
}

// scanTimeout bounds reading a whole source's packets; probeTimeout bounds
// metadata probes (ffprobe).
const (
	scanTimeout  = 15 * time.Minute
	probeTimeout = 2 * time.Minute
)

// scanPackets demuxes stream of src (no decoding) for its real packets:
// containers declare durations and rates, the packets are what plays.
func scanPackets(ctx context.Context, src string, stream int, opts []string) (packetScan, error) {
	ctx, cancel := context.WithTimeout(ctx, scanTimeout)
	defer cancel()
	pr, pw := io.Pipe()
	var s packetScan
	done := make(chan error, 1)
	go func() {
		var perr error
		s, perr = parsePacketScan(pr)
		_, _ = io.Copy(io.Discard, pr)
		done <- perr
	}()
	args := append(append([]string{"-v", "error"}, opts...), "-select_streams", strconv.Itoa(stream),
		"-show_entries", "packet=pts_time,dts_time,duration_time", "-of", "csv=p=0", src)
	err := run(ctx, pw, "ffprobe", args...)
	_ = pw.Close()
	if serr := <-done; err == nil {
		err = serr
	}
	if err == nil && s.demuxed == 0 {
		err = errNoVideo
	}
	return s, err
}

func parsePacketScan(r io.Reader) (packetScan, error) {
	var s packetScan
	havePTS := false
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		f := strings.Split(strings.TrimSpace(sc.Text()), ",")
		if len(f) < 3 { // MPEG-TS adds a side-data field
			continue
		}
		s.demuxed++
		t, ok := timestamp(f[0])
		if !ok {
			if t, ok = timestamp(f[1]); !ok {
				continue
			}
		}
		d, derr := strconv.ParseFloat(f[2], 64)
		if derr != nil || math.IsInf(d, 0) || math.IsNaN(d) || d < 0 {
			d = 0
		}
		end := t + d
		if math.IsInf(end, 0) || math.IsNaN(end) {
			continue
		}
		s.Count++
		if s.Last == nil || t > *s.Last {
			s.Last = &t
		}
		if !havePTS {
			s.Start, s.End = t, end
			havePTS = true
		} else {
			if t < s.Start {
				s.Start = t
			}
			if end > s.End {
				s.End = end
			}
		}
	}
	return s, sc.Err()
}

func timestamp(v string) (float64, bool) {
	t, err := strconv.ParseFloat(v, 64)
	return t, err == nil && !math.IsInf(t, 0) && !math.IsNaN(t)
}

func probe(ctx context.Context, path string) (probeResult, error) {
	return probeWith(ctx, path, sourceDemuxers)
}

func probeRemote(ctx context.Context, url string) (probeResult, error) {
	return probeOptions(ctx, url, remoteInputOptions(sourceDemuxers))
}

// storageRead reports whether ffprobe or ffmpeg failed reading its presigned
// input (an HTTP error status, a dropped connection, -rw_timeout) rather than
// decoding it: the job retries. The tool's stderr is the only signal.
func storageRead(err error) bool {
	if errors.Is(err, mediastore.ErrTruncatedRead) {
		return true
	}
	for _, message := range []string{
		"Server returned", "Connection refused", "Connection reset", "timed out",
		"Broken pipe", "Network is unreachable", "No route to host", "Failed to resolve hostname",
		prematureReadMessage,
	} {
		if strings.Contains(err.Error(), message) {
			return true
		}
	}
	return false
}

func probeWith(ctx context.Context, path string, demuxers []string) (probeResult, error) {
	return probeOptions(ctx, path, inputOptions(demuxers))
}

func probeOptions(ctx context.Context, path string, opts []string) (probeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var p probeResult
	out, err := command(ctx, "ffprobe", append(append([]string{"-v", "error"}, opts...),
		"-show_streams", "-show_format", "-of", "json", path)...)
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(out, &p); err != nil {
		return p, fmt.Errorf("ffprobe output: %w", err)
	}
	return p, nil
}

// WebVTT carries text only; bitmap subtitles stay in the original.
var textSubtitles = map[string]bool{"subrip": true, "srt": true, "ass": true, "ssa": true, "webvtt": true, "mov_text": true, "text": true}

type track struct {
	index   int // input stream index
	id      string
	lang    string // BCP 47, "" when unknown
	label   string
	def     bool
	forced  bool
	iso6392 string // MP4 language tag
}

// plan is a probed source: its video stream, display size and tracks.
type plan struct {
	duration      float64
	video         int     // input stream index
	width, height int     // displayed: square pixels, rotation applied
	fps           float64 // output rate: the source's, at most maxFPS and MaxFPS, at most its real rate
	limitFPS      bool    // the source's declared rate is faster than fps
	realFPS       float64 // packets per second, when scanned
	tileW, tileH  int     // sprite tile
	audio, subs   []track
	stream        probeStream // the video stream, for passthrough
	color         color       // the video stream's
	formatName    string
	start         float64 // the container's start time
	// videoEnd and lastStart are the scanned video's end and its last
	// frame's start (-1 when the scan predates it); both zero unscanned.
	videoEnd, lastStart float64
}

// outlasts reports a declared duration well past the video's last frame.
func (p plan) outlasts(end float64) bool { return p.duration > end+max(1, end/100) }

var errNoVideo = errors.New("source has no video stream")

// minSourceFPS is the lowest real frame rate a scanned video may average:
// sparser sources leave chunks with nothing to encode.
const minSourceFPS = 1

// probeRemotePlan probes a remote source URL and builds its initial plan,
// classifying cancellation, transient storage reads, and invalid sources consistently.
func probeRemotePlan(ctx context.Context, url string) (probeResult, plan, error) {
	pr, err := probeRemote(ctx, url)
	if err != nil {
		if ctx.Err() != nil {
			return pr, plan{}, ctx.Err()
		}
		if storageRead(err) {
			return pr, plan{}, err
		}
		return pr, plan{}, invalidSource(err)
	}
	pl, err := newPlan(pr)
	if err != nil {
		return pr, plan{}, invalidSource(err)
	}
	return pr, pl, nil
}

func newPlan(p probeResult) (plan, error) {
	var pl plan
	d, err := strconv.ParseFloat(p.Format.Duration, 64)
	if err != nil || d <= 0 || math.IsInf(d, 0) || math.IsNaN(d) {
		return pl, errors.New("source has no valid duration")
	}
	pl.duration, pl.video = d, -1
	pl.formatName = p.Format.FormatName
	pl.start, _ = strconv.ParseFloat(p.Format.StartTime, 64)
	if math.IsInf(pl.start, 0) || math.IsNaN(pl.start) {
		pl.start = 0
	}
	for _, s := range p.Streams {
		if s.CodecType == "video" && s.Disposition.AttachedPic == 0 && pl.video < 0 {
			if err := planVideoStream(&pl, s, p); err != nil {
				return pl, err
			}
			break
		}
	}
	if pl.video < 0 {
		return pl, errNoVideo
	}
	if pl.realFPS > 0 && pl.realFPS < minSourceFPS {
		return pl, &media.ImageError{Code: media.CodeVideoOverBudget, Message: fmt.Sprintf(
			"the video has %d frames over %.0f seconds; a video must average at least %d frame a second", p.Packets.Count, pl.duration, minSourceFPS)}
	}
	collectTracks(&pl, p.Streams)
	pl.tileW, pl.tileH = tile(pl.width, pl.height)
	selectDefaultAudio(pl.audio)
	return pl, nil
}

func planVideoStream(pl *plan, s probeStream, p probeResult) error {
	if s.Width < 2 || s.Height < 2 {
		return errors.New("invalid video dimensions")
	}
	pl.video, pl.width, pl.height, pl.stream = s.Index, s.Width, s.Height, s
	pl.color = streamColor(s, p.Frame)
	if d := selectedVideoEnd(s, pl.start, p.Format.FormatName); d > 0 {
		pl.duration = d
	}
	if n, d, set, err := parseSAR(s.SAR); err != nil {
		return err
	} else if set && n != d {
		scaled := math.Round(float64(s.Width) * float64(n) / float64(d))
		if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled > float64(math.MaxInt32) {
			return errors.New("invalid video dimensions")
		}
		pl.width = max(2, int(scaled))
	}
	r := rate(s)
	out := min(r, maxFPS)
	if p.MaxFPS > 0 {
		out = min(out, p.MaxFPS)
	}
	if pk := p.Packets; pk != nil && pk.Count > 0 && pk.End > pk.Start {
		// The container's word for duration and rate is not trusted:
		// a sparse source averaging under its declared rate is
		// encoded at its real rate, one whose last frame ends well
		// before its declared duration ends there.
		span := pk.End - pk.Start
		pl.realFPS = float64(pk.Count) / span
		if r*span > 1.5*float64(pk.Count) {
			out = min(out, pl.realFPS)
		}
		if end := pk.End - pl.start; pl.outlasts(end) {
			pl.duration = end
		}
		pl.videoEnd, pl.lastStart = pk.End-pl.start, -1
		if pk.Last != nil {
			pl.lastStart = *pk.Last - pl.start
		}
	}
	if out < r {
		// A measured rate's long fraction overflows SVT-AV1 2.3's
		// rate control (SIGFPE on x86 with mbr set).
		out = math.Round(out*1000) / 1000
	}
	pl.fps, pl.limitFPS = out, r > out
	if rotated(s) {
		pl.width, pl.height = pl.height, pl.width
	}
	return nil
}

func collectTracks(pl *plan, streams []probeStream) {
	labels := map[string]int{}
	counts := map[string]int{}
	for _, s := range streams {
		if s.CodecType == "audio" || s.CodecType == "subtitle" && textSubtitles[s.CodecName] {
			counts[s.CodecType]++
		}
	}
	for _, s := range streams {
		switch {
		case s.CodecType == "audio" && len(pl.audio) < media.MaxAudioTracks:
			t := track{index: s.Index, def: s.Disposition.Default == 1, forced: s.Disposition.Forced == 1}
			t.lang, t.iso6392 = normalizeLanguage(s.Tags.Language)
			t.label = trackLabel(s, t.lang, counts[s.CodecType], labels)
			t.id = "a" + strconv.Itoa(len(pl.audio)+1)
			pl.audio = append(pl.audio, t)
		case s.CodecType == "subtitle" && textSubtitles[s.CodecName] && len(pl.subs) < media.MaxSubtitleTracks:
			t := track{index: s.Index, def: s.Disposition.Default == 1, forced: s.Disposition.Forced == 1}
			t.lang, t.iso6392 = normalizeLanguage(s.Tags.Language)
			t.label = trackLabel(s, t.lang, counts[s.CodecType], labels)
			t.id = "s" + strconv.Itoa(len(pl.subs)+1)
			pl.subs = append(pl.subs, t)
		}
	}
}

// selectDefaultAudio ensures exactly one default audio track: the first
// flagged one, else the first.
func selectDefaultAudio(audio []track) {
	def := 0
	for i, a := range audio {
		if a.def {
			def = i
			break
		}
	}
	for i := range audio {
		audio[i].def = i == def
	}
}

// ladder is an HLS preset's rungs for the source, largest first; a source
// outside its aspect bounds fails.
func (pl plan) ladder(h *media.HLS) ([]rung, error) {
	lo, hi := h.Aspects()
	if err := checkAspect(pl.width, pl.height, lo, hi); err != nil {
		return nil, err
	}
	rs := rungs(h.Rungs(), pl.width, pl.height, pl.fps)
	if len(rs) == 0 {
		return nil, errors.New("video has no applicable rendition rung")
	}
	return rs, nil
}

// defaultAudio is the source's default audio track, if any.
func (pl plan) defaultAudio() (track, int, bool) {
	for i, a := range pl.audio {
		if a.def {
			return a, i, true
		}
	}
	return track{}, -1, false
}

// The container may outlast the selected video because it also carries audio.
// Some Matroska probes report the container duration on streams, while the
// DURATION tag records the selected stream's actual length.
func selectedVideoEnd(s probeStream, containerStart float64, format string) float64 {
	d, _ := strconv.ParseFloat(s.Duration, 64)
	if strings.HasPrefix(format, "matroska,") && s.Tags.Duration != "" {
		parts := strings.Split(s.Tags.Duration, ":")
		if len(parts) == 3 {
			hours, e1 := strconv.ParseFloat(parts[0], 64)
			minutes, e2 := strconv.ParseFloat(parts[1], 64)
			seconds, e3 := strconv.ParseFloat(parts[2], 64)
			if e1 == nil && e2 == nil && e3 == nil && hours >= 0 && minutes >= 0 && minutes < 60 && seconds >= 0 && seconds < 60 {
				d = hours*3600 + minutes*60 + seconds
			}
		}
	}
	if d <= 0 || math.IsInf(d, 0) || math.IsNaN(d) {
		return 0
	}
	start, err := strconv.ParseFloat(s.StartTime, 64)
	if err != nil || math.IsInf(start, 0) || math.IsNaN(start) {
		start = containerStart
	}
	end := start - containerStart + d
	if end <= 0 || math.IsInf(end, 0) || math.IsNaN(end) {
		return 0
	}
	return end
}

// parseSAR parses a stream's sample_aspect_ratio ("n:d" or "n/d"). Unspecified
// values ("", "N/A", "0:1", "0:0") leave set false; explicit SARs outside
// [1/8, 8] or overflowing int64 are rejected so crafted SARs cannot shrink a
// huge coded frame past pixel limits or overflow dimensions.
func parseSAR(v string) (n, d int64, set bool, err error) {
	v = strings.TrimSpace(v)
	switch v {
	case "", "N/A", "0:1", "0/1", "0:0", "0/0", "1:1", "1/1":
		return 0, 0, false, nil
	}
	a, b, found := strings.Cut(v, ":")
	if !found {
		a, b, found = strings.Cut(v, "/")
	}
	if !found {
		return 0, 0, false, fmt.Errorf("invalid sample aspect ratio %q", v)
	}
	n, err1 := strconv.ParseInt(a, 10, 64)
	d, err2 := strconv.ParseInt(b, 10, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return 0, 0, false, fmt.Errorf("invalid sample aspect ratio %q", v)
	}
	if float64(n)*8 < float64(d) || float64(n) > float64(d)*8 {
		return 0, 0, false, fmt.Errorf("unsupported sample aspect ratio %q", v)
	}
	return n, d, true, nil
}

// ratio parses "n:d" or "n/d" with positive terms.
func ratio(v string) (n, d int, ok bool) {
	a, b, found := strings.Cut(v, ":")
	if !found {
		a, b, found = strings.Cut(v, "/")
	}
	n, err1 := strconv.Atoi(a)
	d, err2 := strconv.Atoi(b)
	return n, d, found && err1 == nil && err2 == nil && n > 0 && d > 0
}

// rate is the stream's frame rate; unknown is 30.
func rate(s probeStream) float64 {
	for _, v := range []string{s.AvgRate, s.Rate} {
		if n, d, ok := ratio(v); ok {
			return float64(n) / float64(d)
		}
	}
	return 30
}

func streamRotation(s probeStream) float64 {
	r := 0.0
	if v, err := strconv.ParseFloat(s.Tags.Rotate, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
		r = v
	}
	for _, sd := range s.SideData {
		if sd.Rotation != 0 && !math.IsNaN(sd.Rotation) && !math.IsInf(sd.Rotation, 0) {
			r = sd.Rotation
		}
	}
	return r
}

// rotated reports whether the stream's display rotation swaps width and height
// (90° or 270°).
func rotated(s probeStream) bool {
	return int(math.Abs(math.Round(streamRotation(s))))%180 == 90
}

// hasDisplayTransform reports whether the stream carries any non-identity
// rotation (including 180°) or display matrix transform (such as a flip), so
// passthrough never stream-copies a video upside down or mirrored.
func hasDisplayTransform(s probeStream) bool {
	if int(math.Abs(math.Round(streamRotation(s))))%360 != 0 {
		return true
	}
	for _, sd := range s.SideData {
		if sd.DisplayMatrix != "" && displayMatrixTransforms(sd.DisplayMatrix) {
			return true
		}
	}
	return false
}

// displayMatrixTransforms reports whether an ffprobe displaymatrix string
// encodes a non-identity linear transform (rotation, reflection, or shear).
func displayMatrixTransforms(matrix string) bool {
	var rows [2][2]int64
	got := 0
	for _, line := range strings.Split(matrix, "\n") {
		_, rest, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) < 2 {
			return true
		}
		a, err1 := strconv.ParseInt(fields[0], 10, 64)
		b, err2 := strconv.ParseInt(fields[1], 10, 64)
		if err1 != nil || err2 != nil {
			return true
		}
		if got < 2 {
			rows[got] = [2]int64{a, b}
		}
		got++
	}
	if got < 2 {
		return true
	}
	// Identity (or positive uniform scaling) has positive diagonal and zero off-diagonals.
	return rows[0][0] <= 0 || rows[1][1] <= 0 || rows[0][1] != 0 || rows[1][0] != 0
}

func normalizeLanguage(v string) (bcp47, iso string) {
	v = strings.TrimSpace(v)
	if v == "" || v == "und" || len(v) > 35 {
		return "", "und"
	}
	tag, err := language.Parse(v)
	if err != nil {
		return "", "und"
	}
	base, _ := tag.Base()
	return tag.String(), base.ISO3()
}

func trackLabel(s probeStream, lang string, count int, seen map[string]int) string {
	label := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return -1 // each would cost six bytes of manifest JSON
		}
		return r
	}, s.Tags.Title))
	if label == "" && lang != "" {
		label = display.English.Tags().Name(language.Make(lang))
	}
	if label == "" {
		label = map[string]string{"audio": "Audio", "subtitle": "Subtitles"}[s.CodecType]
		if count > 1 {
			label += " " + strconv.Itoa(seen[s.CodecType+"\x00#"]+1)
			seen[s.CodecType+"\x00#"]++
		}
	}
	if len(label) > 120 {
		label = strings.ToValidUTF8(label[:120], "")
	}
	// At most 120 bytes in the manifest's JSON too: quotes and backslashes
	// take two.
	for len(label)+strings.Count(label, `"`)+strings.Count(label, `\`) > 120 {
		_, size := utf8.DecodeLastRuneInString(label)
		label = label[:len(label)-size]
	}
	key := s.CodecType + "\x00" + label
	seen[key]++
	if n := seen[key]; n > 1 {
		return label + " " + strconv.Itoa(n)
	}
	return label
}
