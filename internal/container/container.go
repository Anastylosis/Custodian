// Package container tells from a video file's own headers whether all of it is
// there. It reads a few bytes per part and decodes nothing.
package container

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/Anastylosis/Custodian/internal/confirm"
)

// Result is what the headers say.
type Result struct {
	// Kind is mp4, mkv, avi or wmv, "" for anything else.
	Kind string
	// Problem is what is wrong, "" when nothing is.
	Problem string
	// Unsure says why the headers cannot tell, "" when they can.
	Unsure string
}

// maxParts is how many top-level parts are looked at: a fragmented MP4 has
// one per second or two, and each costs a read.
const maxParts = 256

var (
	asfHeader = []byte{0x30, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
	asfData   = []byte{0x36, 0x26, 0xB2, 0x75, 0x8E, 0x66, 0xCF, 0x11, 0xA6, 0xD9, 0x00, 0xAA, 0x00, 0x62, 0xCE, 0x6C}
)

// Check reads the headers of a file of size bytes. An error is a failed read,
// not a verdict.
func Check(r io.ReaderAt, size int64) (Result, error) {
	if size == 0 {
		return Result{Problem: "the file is empty"}, nil
	}
	head, err := readAt(r, 0, 64)
	if err != nil {
		return Result{}, err
	}
	switch {
	case len(bytes.Trim(head, "\x00")) == 0:
		return Result{Problem: "starts with zeros, as an unfinished download does"}, nil
	case bytes.HasPrefix(head, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return checkMKV(r, size)
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "AVI ":
		return checkAVI(r, size)
	case bytes.HasPrefix(head, asfHeader):
		return checkWMV(r, size)
	case len(head) >= 8 && mp4Start[string(head[4:8])]:
		return checkMP4(r, size)
	}
	return Result{Unsure: "not a kind of file the quick check knows"}, nil
}

// readAt reads up to n bytes; fewer only at the end of the file.
func readAt(r io.ReaderAt, off int64, n int) ([]byte, error) {
	b := make([]byte, n)
	got, err := r.ReadAt(b, off)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return b[:got], err
}

func short(what string, missing int64) string {
	return fmt.Sprintf("cut short: the last %s of %s are missing", confirm.HumanBytes(missing), what)
}

var mp4Start = map[string]bool{"ftyp": true, "moov": true, "mdat": true, "free": true, "skip": true, "wide": true, "pnot": true}

// checkMP4 walks the boxes of an MP4, M4V or MOV. Whatever follows a whole
// video is left alone: tools and shops append tags that are no boxes.
func checkMP4(r io.ReaderAt, size int64) (Result, error) {
	res := Result{Kind: "mp4"}
	var index, media, fragments bool
	off := int64(0)
	for n := 0; off < size; n++ {
		if n == maxParts {
			if index && media {
				res.Unsure = "a fragmented file, with too many parts for the quick check"
			} else {
				res.Problem = "its parts make no sense"
			}
			return res, nil
		}
		head, err := readAt(r, off, 16)
		if err != nil {
			return res, err
		}
		if len(head) < 8 {
			break
		}
		kind := string(head[4:8])
		length, least := int64(binary.BigEndian.Uint32(head)), int64(8)
		switch {
		case length == 1 && len(head) == 16:
			length, least = int64(binary.BigEndian.Uint64(head[8:])), 16
		case length == 0 && kind == "mdat":
			length = size - off // up to the end, however far that is
		}
		known := kind == "mdat" || kind == "moov" || kind == "moof"
		if length < least {
			if !known || length < 0 {
				break
			}
			res.Problem = "its parts make no sense"
			return res, nil
		}
		if length > size-off {
			switch {
			case kind == "moov":
				res.Problem = short("its index", length-(size-off))
				return res, nil
			case known:
				res.Problem = short("the video", length-(size-off))
				return res, nil
			}
			break
		}
		index = index || kind == "moov"
		media = media || kind == "mdat"
		fragments = fragments || kind == "moof"
		off += length
	}
	switch {
	case !index:
		res.Problem = "has no index (moov), so nothing can play it"
	case !media:
		res.Problem = "has an index but no video"
	}
	return res, nil
}

// checkMKV reads the size a Matroska or WebM file gives its one segment. A
// recorder that never went back to fill it in leaves it unknown.
func checkMKV(r io.ReaderAt, size int64) (Result, error) {
	res := Result{Kind: "mkv"}
	off := int64(0)
	for n := 0; off < size && n < 16; n++ {
		head, err := readAt(r, off, 16)
		if err != nil {
			return res, err
		}
		id, idLen := ebmlID(head)
		if idLen == 0 {
			break
		}
		length, unknown, sizeLen := ebmlSize(head[idLen:])
		if sizeLen == 0 {
			break
		}
		start := off + int64(idLen+sizeLen)
		if id == 0x18538067 {
			switch {
			case unknown:
				res.Unsure = "the file does not say how long it should be"
			case length > size-start:
				res.Problem = short("the video", length-(size-start))
			}
			return res, nil
		}
		if length > size-start {
			break
		}
		off = start + length
	}
	res.Problem = "has no video in it"
	return res, nil
}

// ebmlID reads an element's id with its marker bits; 0 long when there is none.
func ebmlID(b []byte) (id uint64, n int) {
	n = ebmlLen(b)
	if n == 0 || n > 4 {
		return 0, 0
	}
	for _, c := range b[:n] {
		id = id<<8 | uint64(c)
	}
	return id, n
}

func ebmlSize(b []byte) (v int64, unknown bool, n int) {
	n = ebmlLen(b)
	if n == 0 {
		return 0, false, 0
	}
	u := uint64(b[0]) & (0xFF >> n)
	for _, c := range b[1:n] {
		u = u<<8 | uint64(c)
	}
	return int64(u), u == 1<<(7*n)-1, n // at most 56 bits
}

// ebmlLen is how many bytes a number takes: as many as its first has leading
// zeros, and one.
func ebmlLen(b []byte) int {
	if len(b) == 0 || b[0] == 0 {
		return 0
	}
	n := 1
	for c := b[0]; c&0x80 == 0; c <<= 1 {
		n++
	}
	if n > len(b) {
		return 0
	}
	return n
}

// checkAVI walks the RIFF parts of an AVI. Sizes of zero are left by programs
// that never finished the header, and say nothing.
func checkAVI(r io.ReaderAt, size int64) (Result, error) {
	res := Result{Kind: "avi"}
	for off, n := int64(0), 0; off < size && n < maxParts; n++ {
		head, err := readAt(r, off, 12)
		if err != nil {
			return res, err
		}
		if len(head) < 12 || string(head[:4]) != "RIFF" {
			break // not ours: appended after the video
		}
		length := int64(binary.LittleEndian.Uint32(head[4:]))
		if length == 0 {
			res.Unsure = "the file does not say how long it should be"
			return res, nil
		}
		if length > size-off-8 {
			res.Problem = short("the video", length-(size-off-8))
			return res, nil
		}
		off += 8 + length + length%2
	}
	return res, nil
}

// checkWMV reads the size of the data part that follows a WMV's header.
func checkWMV(r io.ReaderAt, size int64) (Result, error) {
	res := Result{Kind: "wmv"}
	head, err := readAt(r, 16, 8)
	if err != nil {
		return res, err
	}
	if len(head) < 8 {
		res.Problem = short("its header", 24-size)
		return res, nil
	}
	start := int64(binary.LittleEndian.Uint64(head))
	if start < 30 || start >= size {
		res.Problem = "ends inside its header"
		return res, nil
	}
	data, err := readAt(r, start, 24)
	if err != nil {
		return res, err
	}
	if len(data) < 24 || !bytes.Equal(data[:16], asfData) {
		res.Problem = "has a header but no video"
		return res, nil
	}
	length := int64(binary.LittleEndian.Uint64(data[16:]))
	switch {
	case length <= 24:
		res.Unsure = "the file does not say how long it should be"
	case length > size-start:
		res.Problem = short("the video", length-(size-start))
	}
	return res, nil
}
