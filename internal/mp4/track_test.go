package mp4

import (
	"slices"
	"testing"
)

func TestParseTrackChecksVersionedHeaders(t *testing.T) {
	stsd := make([]byte, 16)
	copy(stsd[12:], "avc1")
	mdia := makeBox("mdia", makeBox("minf", makeBox("stbl", makeBox("stsd", stsd))))
	sidx := (&Sidx{Timescale: 1000, Refs: []SidxRef{{Size: 30, Duration: 1000}}}).Marshal()
	for _, test := range []struct {
		name       string
		version    byte
		tkhd, mvhd int
		valid      bool
	}{
		{"version 0", 0, 84, 100, true},
		{"version 1", 1, 96, 112, true},
		{"short tkhd", 0, 4, 100, false},
		{"empty mvhd", 1, 96, 0, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			tkhd, mvhd := make([]byte, test.tkhd), make([]byte, test.mvhd)
			tkhd[0] = test.version
			if len(mvhd) > 0 {
				mvhd[0] = test.version
			}
			moov := makeBox("moov", makeBox("mvhd", mvhd), makeBox("trak", makeBox("tkhd", tkhd), mdia))
			_, err := ParseTrack(slices.Concat(makeBox("ftyp"), moov, sidx))
			if (err == nil) != test.valid {
				t.Fatalf("ParseTrack error %v, want valid=%t", err, test.valid)
			}
		})
	}
}

func TestPatchMoofRejectsTruncatedTrackID(t *testing.T) {
	moof := makeBox("moof", makeBox("traf", makeBox("tfhd", make([]byte, 4))))
	if err := PatchMoofTrackID(moof, 2); err == nil {
		t.Fatal("accepted a fragment without a complete track ID")
	}
}
