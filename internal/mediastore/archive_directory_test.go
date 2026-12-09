package mediastore

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"

	media "github.com/open-rails/contentkit/media"
)

func TestValidateArchiveDirectoryRejectsOverlappingEntries(t *testing.T) {
	dir := t.TempDir()

	// First build a valid 2-entry ZIP.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"001.png", "002.png"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("0123456789abcdef0123456789abcdef")); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	validPath := filepath.Join(dir, "valid.zip")
	if err := os.WriteFile(validPath, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateArchiveDirectory(validPath); err != nil {
		t.Fatalf("valid ZIP unexpectedly rejected: %v", err)
	}

	// Mutate the second central-directory entry's local-header offset to point
	// to the first entry's offset (0), creating an overlapping-entry ZIP bomb.
	raw := append([]byte(nil), buf.Bytes()...)
	eocd := bytes.LastIndex(raw, []byte{0x50, 0x4b, 0x05, 0x06})
	if eocd < 0 {
		t.Fatal("missing EOCD")
	}
	cdOffset := int(binary.LittleEndian.Uint32(raw[eocd+16:]))
	// Walk entry 0 to locate entry 1 in the central directory.
	nameLen0 := int(binary.LittleEndian.Uint16(raw[cdOffset+28:]))
	extraLen0 := int(binary.LittleEndian.Uint16(raw[cdOffset+30:]))
	commentLen0 := int(binary.LittleEndian.Uint16(raw[cdOffset+32:]))
	entry1 := cdOffset + 46 + nameLen0 + extraLen0 + commentLen0
	if binary.LittleEndian.Uint32(raw[entry1:]) != zipDirectorySignature {
		t.Fatal("failed to locate second central directory header")
	}
	// Point entry 1 at entry 0's local-file header (offset 0).
	binary.LittleEndian.PutUint32(raw[entry1+42:], 0)

	bombPath := filepath.Join(dir, "overlap.zip")
	if err := os.WriteFile(bombPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	err := validateArchiveDirectory(bombPath)
	var ue *media.UploadError
	if !errors.As(err, &ue) || ue.Code != media.CodeInvalid {
		t.Fatalf("overlapping ZIP error = %v, want UploadError(CodeInvalid)", err)
	}
}
