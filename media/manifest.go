package media

import (
	"encoding/json"
	"fmt"
)

// ManifestVersion is the manifest format. A manifest without directories
// is written as version 4, which releases before directories read; one
// with them is version 5, which they refuse rather than rewrite without them.
const ManifestVersion = 5

// ManifestVersionFlat is the format of a manifest without directories.
const ManifestVersionFlat = 4

// File is one file: an upload (no Preset) or a derived file.
type File struct {
	Path string  `json:"path"`           // app path: "originals/001.png", "low-res/001.webp"
	Blob string  `json:"blob,omitempty"` // "{area}/{sha256}"; "" for a staged upload or a frame not grabbed yet
	Type string  `json:"type"`
	Size int64   `json:"size,omitempty"`
	W    int     `json:"w,omitempty"` // an upload's oriented size once measured; an output's size
	H    int     `json:"h,omitempty"`
	Dur  float64 `json:"dur,omitempty"`
	// Range is a video upload's dynamic range once measured, and a video
	// rendition's; empty is SDR.
	Range DynamicRange `json:"range,omitempty"`

	// Uploads:
	Admission  *SourceAdmission `json:"admission,omitempty"`  // verified ZIP source destination, never client-supplied
	Staged     string           `json:"staged,omitempty"`     // "u-{uuid}" in tmp/ until the worker hashes and places it at Blob
	CreateID   string           `json:"create_id,omitempty"`  // create-only put receipt; retained through placement and processing
	Edit       *Edit            `json:"edit,omitempty"`       // crop and rotate in source pixels
	Frame      *Frame           `json:"frame,omitempty"`      // grabbed from a video (the frame op)
	Meta       map[string]any   `json:"meta,omitempty"`       // lang, label, …
	Unattached bool             `json:"unattached,omitempty"` // processed on upload, not yet part of the item
	Dir        string           `json:"dir,omitempty"`        // a page's (or page ZIP's) Directory.ID; "" the top level
	Gone       bool             `json:"gone,omitempty"`       // blob dropped (KeepOriginals false); the hash stays for provenance
	Pending    []string         `json:"pending,omitempty"`    // presets still producing from this upload
	Failed     *Failure         `json:"failed,omitempty"`     // this blob and edit cannot be processed
	Editor     *EditorImage     `json:"editor,omitempty"`     // selected immutable editor view, never listed to ordinary readers
	Master     *Master          `json:"master,omitempty"`     // what renditions derive from and downloads serve; set once placed

	// Derived files (a private or public preset's output):
	From     string `json:"from,omitempty"`     // the upload's path
	Preset   string `json:"preset,omitempty"`   // the Private or Public preset
	FP       string `json:"fp,omitempty"`       // Fingerprint of its inputs
	Input    string `json:"input,omitempty"`    // the sha256 of the master it was derived from
	Download string `json:"download,omitempty"` // the human download name
	Track    *Track `json:"track,omitempty"`    // HLS
}

// EditorImage records the rendered view's blob and source/spec fingerprint.
type EditorImage struct {
	Blob string `json:"blob"`
	FP   string `json:"fp"`
}

// Frame is an upload grabbed from a frame of its Upload.Frames video: the
// one a player shows T seconds in; Auto lets the worker choose T. Of is the
// video's master blob it was grabbed from: a new video, or a new master of
// it, grabs again. From names another item's video instead (Kind always
// set): grabbed once, it is a still that video's changes leave alone.
type Frame struct {
	T    float64   `json:"t,omitempty"`
	Auto bool      `json:"auto,omitempty"`
	Of   string    `json:"of,omitempty"`
	From *CopyFrom `json:"from,omitempty"`
}

// UnmarshalJSON reads a frame. A source stored before a version was named
// by its own id ({id: its content, version}) names the version: the stored
// form is rewritten on every read, so a write by any code keeps it.
func (f *Frame) UnmarshalJSON(b []byte) error {
	type frame Frame
	var stored struct {
		frame
		From *struct {
			CopyFrom
			Version string `json:"version"`
		} `json:"from"`
	}
	if err := json.Unmarshal(b, &stored); err != nil {
		return err
	}
	*f = Frame(stored.frame)
	if stored.From != nil {
		from := stored.From.CopyFrom
		if stored.From.Version != "" {
			from.ID = stored.From.Version
		}
		f.From = &from
	}
	return nil
}

// Failure is why an upload's blob through its edit cannot be processed.
type Failure struct {
	Of      string        `json:"of"` // File.Key it was recorded for
	Message string        `json:"message"`
	Code    string        `json:"code,omitempty"` // an ImageError's code
	Details *ErrorDetails `json:"details,omitempty"`
}

// Track is an HLS track file. It is small: the segment table or sprite grid
// is its own blob, Index (a TrackIndex), cached by hash.
type Track struct {
	Kind      string `json:"kind"`             // TrackVideo, TrackAudio, TrackSubs, TrackSprite
	Codec     string `json:"codec,omitempty"`  // video: h264, av1
	Codecs    string `json:"codecs,omitempty"` // RFC 6381
	Bandwidth int    `json:"bw,omitempty"`
	Average   int    `json:"avg,omitempty"`
	ID        string `json:"id,omitempty"`
	Lang      string `json:"lang,omitempty"`
	Label     string `json:"label,omitempty"`
	Default   bool   `json:"default,omitempty"`
	Forced    bool   `json:"forced,omitempty"`
	Index     string `json:"index,omitempty"` // "{area}/{sha256}": the TrackIndex
}

const (
	TrackVideo = "video"
)

const (
	TrackAudio = "audio"
)

const (
	TrackSubs = "subs"
)

const (
	TrackSprite = "sprite"
)

// TrackIndex is a Track's index blob: a byte-range track's segments (its
// init segment is bytes [0, Segments[0].Offset)), or a sprite's grid.
type TrackIndex struct {
	Segments []Segment `json:"segments,omitempty"`
	Sprite   *Sprite   `json:"sprite,omitempty"`
}

// Sprite is a seek-preview grid of Cols×Rows tiles of W×H, one per Interval seconds.
type Sprite struct {
	Cols     int     `json:"cols"`
	Rows     int     `json:"rows"`
	W        int     `json:"w"`
	H        int     `json:"h"`
	Interval float64 `json:"interval"`
}

// Segment is one EXT-X-BYTERANGE segment, encoded as [offset, length, seconds].
type Segment struct {
	Offset  int64
	Length  int64
	Seconds float64
}

func (s Segment) MarshalJSON() ([]byte, error) {
	return json.Marshal([3]any{s.Offset, s.Length, s.Seconds})
}

func (s *Segment) UnmarshalJSON(b []byte) error {
	var v [3]json.Number
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("media: segment: %w", err)
	}
	var err error
	if s.Offset, err = v[0].Int64(); err == nil {
		if s.Length, err = v[1].Int64(); err == nil {
			s.Seconds, err = v[2].Float64()
		}
	}
	return err
}

// IsUpload reports an upload (a file with no preset).
func (f File) IsUpload() bool { return f.Preset == "" }

// Source is the object holding an upload's bytes: its blob, or its staged
// upload until placed.
func (f File) Source() string { return cmpOr(f.Blob, f.Staged) }

// Key identifies the source and edit an upload's Failure applies to.
func (f File) Key() string { return f.Source() + "." + f.Edit.Hash() }

// Fail is the upload's failure for its current blob and edit, or nil.
func (f File) Fail() *Failure {
	if f.Failed != nil && f.Failed.Of == f.Key() {
		return f.Failed
	}
	return nil
}

const (
	MaxManifestBytes = 16 << 20
)

const (
	MaxMetaBytes = 4 << 10 // an upload's meta, as JSON
)

const (
	MaxItemMetaBytes = 16 << 10 // the item's meta, as JSON
)

const (
	MaxUploads = 10000
)

// Directory is a folder of a version's pages, for organization only: the
// version's access, publication and engagement govern everything in it.
// Parent "" is the top level. Pages are read in tree pre-order: a
// directory's own pages, then its subdirectories in order.
type Directory struct {
	ID     string `json:"id"` // a canonical UUID the writer chooses
	Name   string `json:"name"`
	Parent string `json:"parent,omitempty"`
}

const (
	MaxDirectories    = 1000 // per version
	MaxDirectoryDepth = 8    // a top-level directory is depth 1
)
