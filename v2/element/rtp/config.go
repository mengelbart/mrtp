// Package rtp converts between encoded frames and RTP packets.
package rtp

import (
	"bytes"
	"encoding/binary"

	"github.com/mengelbart/mrtp/v2"
)

// vp8Config reports whether a VP8 frame is a keyframe and, for one, its size.
func vp8Config(data []byte) (key bool, cfg *mrtp.VideoConfig) {
	if len(data) < 1 || data[0]&0x01 != 0 {
		return false, nil
	}
	if len(data) < 10 || data[3] != 0x9d || data[4] != 0x01 || data[5] != 0x2a {
		return true, nil
	}
	return true, &mrtp.VideoConfig{
		Width:  uint(binary.LittleEndian.Uint16(data[6:]) & 0x3fff),
		Height: uint(binary.LittleEndian.Uint16(data[8:]) & 0x3fff),
	}
}

// vp9Config reports whether a VP9 frame is a keyframe and, for one, its size.
// A superframe is read by its first frame.
func vp9Config(data []byte) (key bool, cfg *mrtp.VideoConfig) {
	r := bitReader{b: data}
	if r.u(2) != 2 {
		return false, nil
	}
	profile := r.u(1) | r.u(1)<<1
	if profile == 3 {
		r.u(1)
	}
	if r.u(1) == 1 { // show_existing_frame
		return false, nil
	}
	if r.u(1) != 0 { // frame_type
		return false, nil
	}
	r.u(2) // show_frame, error_resilient_mode
	if r.u(24) != 0x498342 {
		return true, nil
	}
	if profile >= 2 {
		r.u(1) // ten_or_twelve_bit
	}
	if r.u(3) != 7 { // color_space
		r.u(1) // color_range
		if profile == 1 || profile == 3 {
			r.u(3) // subsampling and reserved bit
		}
	} else if profile == 1 || profile == 3 {
		r.u(1)
	}
	w, h := r.u(16), r.u(16)
	if r.err {
		return true, nil
	}
	return true, &mrtp.VideoConfig{Width: uint(w) + 1, Height: uint(h) + 1}
}

// h264Config returns the picture size of the first SPS in an Annex-B access
// unit, or nil without a parsable one.
func h264Config(data []byte) *mrtp.VideoConfig {
	for len(data) > 0 {
		i := bytes.Index(data, []byte{0, 0, 1})
		if i < 0 {
			return nil
		}
		data = data[i+3:]
		end := bytes.Index(data, []byte{0, 0, 0})
		if j := bytes.Index(data, []byte{0, 0, 1}); j >= 0 && (end < 0 || j < end) {
			end = j
		}
		nal := data
		if end >= 0 {
			nal = data[:end]
		}
		if len(nal) > 1 && nal[0]&0x1f == 7 {
			if cfg := parseSPS(nal[1:]); cfg != nil {
				return cfg
			}
		}
	}
	return nil
}

// parseSPS reads the picture size from an SPS without its NAL header byte.
func parseSPS(rbsp []byte) *mrtp.VideoConfig {
	// remove emulation prevention bytes
	b := make([]byte, 0, len(rbsp))
	for i := 0; i < len(rbsp); i++ {
		if i >= 2 && rbsp[i] == 3 && rbsp[i-1] == 0 && rbsp[i-2] == 0 {
			continue
		}
		b = append(b, rbsp[i])
	}
	r := bitReader{b: b}
	profile := r.u(8)
	r.u(16) // constraint flags, level
	r.ue()  // sps id
	chroma := uint64(1)
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		chroma = r.ue()
		if chroma == 3 {
			r.u(1)
		}
		r.ue()
		r.ue()
		r.u(1)
		if r.u(1) == 1 { // scaling matrix
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for i := range lists {
				if r.u(1) == 0 {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				last, next := int64(8), int64(8)
				for range size {
					if next != 0 {
						next = (last + r.se() + 256) % 256
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	r.ue() // log2_max_frame_num_minus4
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.u(1)
		r.se()
		r.se()
		n := r.ue()
		for range n {
			if r.err || n > 255 {
				return nil
			}
			r.se()
		}
	}
	r.ue() // max_num_ref_frames
	r.u(1)
	wMbs, hMaps := r.ue()+1, r.ue()+1
	frameMbsOnly := r.u(1)
	if frameMbsOnly == 0 {
		r.u(1)
	}
	r.u(1) // direct_8x8_inference_flag
	var left, right, top, bottom uint64
	if r.u(1) == 1 {
		left, right, top, bottom = r.ue(), r.ue(), r.ue(), r.ue()
	}
	if r.err {
		return nil
	}
	cropX, cropY := uint64(1), uint64(2-frameMbsOnly)
	if chroma != 0 {
		if chroma != 3 {
			cropX = 2
		}
		if chroma == 1 {
			cropY *= 2
		}
	}
	w := wMbs*16 - cropX*(left+right)
	h := (2-frameMbsOnly)*hMaps*16 - cropY*(top+bottom)
	if w == 0 || h == 0 || w > 1<<16 || h > 1<<16 {
		return nil
	}
	return &mrtp.VideoConfig{Width: uint(w), Height: uint(h)}
}

// bitReader reads big-endian bit fields. Reading past the end sets err and
// yields zeros.
type bitReader struct {
	b   []byte
	pos int
	err bool
}

func (r *bitReader) u(n int) uint64 {
	var v uint64
	for range n {
		byteIdx := r.pos >> 3
		if byteIdx >= len(r.b) {
			r.err = true
			return 0
		}
		v = v<<1 | uint64(r.b[byteIdx]>>(7-r.pos&7))&1
		r.pos++
	}
	return v
}

// ue reads an unsigned Exp-Golomb code.
func (r *bitReader) ue() uint64 {
	zeros := 0
	for r.u(1) == 0 {
		if r.err || zeros > 32 {
			r.err = true
			return 0
		}
		zeros++
	}
	return 1<<zeros - 1 + r.u(zeros)
}

// se reads a signed Exp-Golomb code.
func (r *bitReader) se() int64 {
	v := r.ue()
	if v&1 == 1 {
		return int64(v+1) / 2
	}
	return -int64(v / 2)
}

// av1Config returns the maximum picture size of the first sequence header OBU
// in a low-overhead OBU stream, or nil without a parsable one. Headers with
// timing info are not parsed.
func av1Config(data []byte) *mrtp.VideoConfig {
	for len(data) > 0 {
		hdr := data[0]
		typ, ext, hasSize := hdr>>3&0xf, hdr>>2&1 == 1, hdr>>1&1 == 1
		i := 1
		if ext {
			i++
		}
		if !hasSize || i > len(data) {
			return nil
		}
		var size uint64
		for n := 0; ; n++ {
			if i >= len(data) || n >= 8 {
				return nil
			}
			b := data[i]
			i++
			size |= uint64(b&0x7f) << (7 * n)
			if b&0x80 == 0 {
				break
			}
		}
		if size > uint64(len(data)-i) {
			return nil
		}
		if typ == 1 {
			return parseAV1SequenceHeader(data[i : i+int(size)])
		}
		data = data[i+int(size):]
	}
	return nil
}

func parseAV1SequenceHeader(b []byte) *mrtp.VideoConfig {
	r := bitReader{b: b}
	r.u(3)           // seq_profile
	r.u(1)           // still_picture
	if r.u(1) == 1 { // reduced_still_picture_header
		r.u(5)
	} else {
		if r.u(1) == 1 { // timing_info_present_flag
			return nil
		}
		delay := r.u(1)
		ops := r.u(5) + 1
		for range ops {
			r.u(12)
			if r.u(5) > 7 {
				r.u(1)
			}
			if delay == 1 && r.u(1) == 1 {
				r.u(4)
			}
		}
	}
	wBits, hBits := int(r.u(4))+1, int(r.u(4))+1
	w, h := r.u(wBits)+1, r.u(hBits)+1
	if r.err {
		return nil
	}
	return &mrtp.VideoConfig{Width: uint(w), Height: uint(h)}
}
