package maps

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/bits"
)

// The PMTiles v3 format, as much of it as cutting a region out of a
// clustered archive takes: the header, directories and tile IDs
// (https://github.com/protomaps/PMTiles/blob/main/spec/v3/spec.md).

const (
	pmHeaderLen = 127
	// pmRootSpan is where the header and the root directory end at most:
	// a reader gets both in its first request.
	pmRootSpan = 16384
	// pmLeafSize is the fewest entries a leaf directory holds when the
	// entries do not fit in the root.
	pmLeafSize = 4096
)

// pmCompression is how an archive's directories, metadata or tiles are
// compressed.
type pmCompression uint8

const (
	pmCompressionNone pmCompression = 1
	pmCompressionGzip pmCompression = 2
)

// pmHeader is an archive's 127-byte header.
type pmHeader struct {
	RootOffset          uint64
	RootLength          uint64
	MetadataOffset      uint64
	MetadataLength      uint64
	LeafDirectoryOffset uint64
	LeafDirectoryLength uint64
	TileDataOffset      uint64
	TileDataLength      uint64
	AddressedTiles      uint64
	TileEntries         uint64
	TileContents        uint64
	Clustered           bool
	InternalCompression pmCompression
	TileCompression     pmCompression
	TileType            uint8
	MinZoom             uint8
	MaxZoom             uint8
	MinLonE7            int32
	MinLatE7            int32
	MaxLonE7            int32
	MaxLatE7            int32
	CenterZoom          uint8
	CenterLonE7         int32
	CenterLatE7         int32
}

func (h pmHeader) bytes() []byte {
	b := make([]byte, pmHeaderLen)
	copy(b, "PMTiles")
	b[7] = 3
	for i, v := range []uint64{h.RootOffset, h.RootLength, h.MetadataOffset, h.MetadataLength,
		h.LeafDirectoryOffset, h.LeafDirectoryLength, h.TileDataOffset, h.TileDataLength,
		h.AddressedTiles, h.TileEntries, h.TileContents} {
		binary.LittleEndian.PutUint64(b[8+8*i:], v)
	}
	if h.Clustered {
		b[96] = 1
	}
	b[97], b[98], b[99] = byte(h.InternalCompression), byte(h.TileCompression), h.TileType
	b[100], b[101] = h.MinZoom, h.MaxZoom
	binary.LittleEndian.PutUint32(b[102:], uint32(h.MinLonE7))
	binary.LittleEndian.PutUint32(b[106:], uint32(h.MinLatE7))
	binary.LittleEndian.PutUint32(b[110:], uint32(h.MaxLonE7))
	binary.LittleEndian.PutUint32(b[114:], uint32(h.MaxLatE7))
	b[118] = h.CenterZoom
	binary.LittleEndian.PutUint32(b[119:], uint32(h.CenterLonE7))
	binary.LittleEndian.PutUint32(b[123:], uint32(h.CenterLatE7))
	return b
}

func parsePMHeader(b []byte) (pmHeader, error) {
	if len(b) < pmHeaderLen || string(b[:7]) != "PMTiles" {
		return pmHeader{}, errors.New("not a PMTiles archive")
	}
	if b[7] != 3 {
		return pmHeader{}, fmt.Errorf("PMTiles version %d; only version 3 is read", b[7])
	}
	u := func(i int) uint64 { return binary.LittleEndian.Uint64(b[8+8*i:]) }
	i32 := func(at int) int32 { return int32(binary.LittleEndian.Uint32(b[at:])) }
	return pmHeader{
		RootOffset: u(0), RootLength: u(1), MetadataOffset: u(2), MetadataLength: u(3),
		LeafDirectoryOffset: u(4), LeafDirectoryLength: u(5), TileDataOffset: u(6), TileDataLength: u(7),
		AddressedTiles: u(8), TileEntries: u(9), TileContents: u(10),
		Clustered:           b[96] == 1,
		InternalCompression: pmCompression(b[97]), TileCompression: pmCompression(b[98]), TileType: b[99],
		MinZoom: b[100], MaxZoom: b[101],
		MinLonE7: i32(102), MinLatE7: i32(106), MaxLonE7: i32(110), MaxLatE7: i32(114),
		CenterZoom: b[118], CenterLonE7: i32(119), CenterLatE7: i32(123),
	}, nil
}

// pmEntry is a directory entry: RunLength tiles from TileID with the bytes
// at Offset, or, with RunLength 0, the leaf directory at Offset.
type pmEntry struct {
	TileID    uint64
	Offset    uint64
	Length    uint32
	RunLength uint32
}

func encodeEntries(entries []pmEntry, c pmCompression) ([]byte, error) {
	var raw bytes.Buffer
	put := func(v uint64) { raw.Write(binary.AppendUvarint(nil, v)) }
	put(uint64(len(entries)))
	last := uint64(0)
	for _, e := range entries {
		put(e.TileID - last)
		last = e.TileID
	}
	for _, e := range entries {
		put(uint64(e.RunLength))
	}
	for _, e := range entries {
		put(uint64(e.Length))
	}
	for i, e := range entries {
		if i > 0 && e.Offset == entries[i-1].Offset+uint64(entries[i-1].Length) {
			put(0)
		} else {
			put(e.Offset + 1)
		}
	}
	switch c {
	case pmCompressionNone:
		return raw.Bytes(), nil
	case pmCompressionGzip:
		var out bytes.Buffer
		w, _ := gzip.NewWriterLevel(&out, gzip.BestCompression)
		if _, err := w.Write(raw.Bytes()); err != nil {
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}
	return nil, fmt.Errorf("directories compressed as %d are not read", c)
}

func decodeEntries(b []byte, c pmCompression) ([]pmEntry, error) {
	var r io.Reader = bytes.NewReader(b)
	switch c {
	case pmCompressionNone:
	case pmCompressionGzip:
		z, err := gzip.NewReader(r)
		if err != nil {
			return nil, fmt.Errorf("directory: %w", err)
		}
		r = z
	default:
		return nil, fmt.Errorf("directories compressed as %d are not read", c)
	}
	br := bufio.NewReader(r)
	next := func() (uint64, error) {
		v, err := binary.ReadUvarint(br)
		if err != nil {
			return 0, fmt.Errorf("directory cut short: %w", err)
		}
		return v, nil
	}
	n, err := next()
	if err != nil {
		return nil, err
	}
	// A count the bytes do not hold ends at their end, not in one
	// allocation of it.
	entries := make([]pmEntry, 0, min(n, 1<<16))
	last := uint64(0)
	for range n {
		d, err := next()
		if err != nil {
			return nil, err
		}
		last += d
		entries = append(entries, pmEntry{TileID: last})
	}
	for i := range entries {
		v, err := next()
		if err != nil {
			return nil, err
		}
		entries[i].RunLength = uint32(v)
	}
	for i := range entries {
		v, err := next()
		if err != nil {
			return nil, err
		}
		entries[i].Length = uint32(v)
	}
	for i := range entries {
		v, err := next()
		if err != nil {
			return nil, err
		}
		switch {
		case v == 0 && i > 0:
			entries[i].Offset = entries[i-1].Offset + uint64(entries[i-1].Length)
		case v == 0:
			return nil, errors.New("directory's first entry has no offset")
		default:
			entries[i].Offset = v - 1
		}
	}
	return entries, nil
}

// buildDirectories lays out entries, sorted by tile ID, as a root directory
// that fits in rootMax bytes and the leaf directories it points at, as the
// reference writer does: all in the root when they fit, else leaves of a
// size that grows until the root of pointers to them fits.
func buildDirectories(entries []pmEntry, rootMax int, c pmCompression) (root, leaves []byte, err error) {
	if len(entries) < pmLeafSize*4 {
		root, err = encodeEntries(entries, c)
		if err != nil || len(root) <= rootMax {
			return root, nil, err
		}
	}
	size := max(float64(len(entries))/3500, pmLeafSize)
	for {
		leaves = leaves[:0]
		var pointers []pmEntry
		for at := 0; at < len(entries); at += int(size) {
			leaf, err := encodeEntries(entries[at:min(at+int(size), len(entries))], c)
			if err != nil {
				return nil, nil, err
			}
			pointers = append(pointers, pmEntry{TileID: entries[at].TileID, Offset: uint64(len(leaves)), Length: uint32(len(leaf))})
			leaves = append(leaves, leaf...)
		}
		if root, err = encodeEntries(pointers, c); err != nil || len(root) <= rootMax {
			return root, leaves, err
		}
		size *= 1.2
	}
}

// zxyToID is tile z/x/y's ID: tiles of lower zooms first, each zoom's along
// a Hilbert curve.
func zxyToID(z uint8, x, y uint32) uint64 {
	acc := (uint64(1)<<(2*z) - 1) / 3
	for a := int(z) - 1; a >= 0; a-- {
		s := uint32(1) << a
		rx, ry := s&x, s&y
		acc += uint64((3*rx)^ry) << a
		x, y = hilbertRotate(s, x, y, rx, ry)
	}
	return acc
}

// idToZxy is the tile whose ID is id.
func idToZxy(id uint64) (uint8, uint32, uint32) {
	z := uint8(bits.Len64(3*id+1)-1) / 2
	t := id - (uint64(1)<<(2*z)-1)/3
	var x, y uint32
	for a := uint8(0); a < z; a++ {
		s := uint32(1) << a
		rx := 1 & uint32(t>>1)
		ry := 1 & (uint32(t) ^ rx)
		x, y = hilbertRotate(s, x, y, rx, ry)
		x += rx << a
		y += ry << a
		t >>= 2
	}
	return z, x, y
}

func hilbertRotate(n, x, y, rx, ry uint32) (uint32, uint32) {
	if ry == 0 {
		if rx != 0 {
			x, y = n-1-x, n-1-y
		}
		return y, x
	}
	return x, y
}
