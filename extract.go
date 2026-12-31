package maps

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"slices"
	"sort"
	"sync"
)

// Region is the part of the world a family keeps a basemap of: a box of
// longitudes and latitudes, and every zoom from MinZoom to MaxZoom.
type Region struct {
	MinLon  float64 `json:"min_lon"`
	MinLat  float64 `json:"min_lat"`
	MaxLon  float64 `json:"max_lon"`
	MaxLat  float64 `json:"max_lat"`
	MinZoom int     `json:"min_zoom"`
	MaxZoom int     `json:"max_zoom"`
}

// The most a basemap's tiles may number and its zoom be: about 4 million
// tiles, a metro area at full detail or a small country at street level.
const (
	maxRegionTiles = 4 << 20
	maxRegionZoom  = 15
	// webMercatorMaxLat is where the tiles end north and south.
	webMercatorMaxLat = 85.05112878
)

// check refuses a box that is empty, past the map's edges or crosses the
// antimeridian, and zooms past what a build holds.
func (r Region) check() error {
	switch {
	case !(r.MinLon >= -180 && r.MaxLon <= 180 && r.MinLon < r.MaxLon):
		return fmt.Errorf("longitudes %g to %g: west must be less than east, both within -180 to 180", r.MinLon, r.MaxLon)
	case !(r.MinLat >= -90 && r.MaxLat <= 90 && r.MinLat < r.MaxLat):
		return fmt.Errorf("latitudes %g to %g: south must be less than north, both within -90 to 90", r.MinLat, r.MaxLat)
	case r.MinZoom < 0 || r.MaxZoom > maxRegionZoom || r.MinZoom > r.MaxZoom:
		return fmt.Errorf("zooms %d to %d: from 0 to at most %d", r.MinZoom, r.MaxZoom, maxRegionZoom)
	}
	if n := r.tileCount(); n > maxRegionTiles {
		return fmt.Errorf("the area at zoom %d is %d tiles, more than %d: choose a smaller area or less detail", r.MaxZoom, n, maxRegionTiles)
	}
	return nil
}

// tileRange is the tiles of zoom z the box covers.
func (r Region) tileRange(z int) (x0, y0, x1, y1 uint32) {
	n := math.Exp2(float64(z))
	col := func(lon float64) uint32 { return uint32(min(max(math.Floor((lon+180)/360*n), 0), n-1)) }
	row := func(lat float64) uint32 {
		lat = min(max(lat, -webMercatorMaxLat), webMercatorMaxLat) * math.Pi / 180
		return uint32(min(max(math.Floor((1-math.Log(math.Tan(lat)+1/math.Cos(lat))/math.Pi)/2*n), 0), n-1))
	}
	return col(r.MinLon), row(r.MaxLat), col(r.MaxLon), row(r.MinLat)
}

func (r Region) tileCount() int {
	total := 0
	for z := r.MinZoom; z <= r.MaxZoom; z++ {
		x0, y0, x1, y1 := r.tileRange(z)
		total += int(x1-x0+1) * int(y1-y0+1)
	}
	return total
}

// tileIDs are the IDs of every tile the region covers, sorted.
func (r Region) tileIDs() []uint64 {
	ids := make([]uint64, 0, r.tileCount())
	for z := r.MinZoom; z <= r.MaxZoom; z++ {
		x0, y0, x1, y1 := r.tileRange(z)
		for x := x0; x <= x1; x++ {
			for y := y0; y <= y1; y++ {
				ids = append(ids, zxyToID(uint8(z), x, y))
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// tileSet is a region's tiles by ID, sorted.
type tileSet []uint64

// within reports whether a tile of s has an ID from lo up to, not
// including, hi.
func (s tileSet) within(lo, hi uint64) bool {
	i := sort.Search(len(s), func(i int) bool { return s[i] >= lo })
	return i < len(s) && s[i] < hi
}

// relevant splits dir into the entries of its tiles s holds, a run cut to
// the tiles in s, and the leaf directories that may hold some.
func (s tileSet) relevant(dir []pmEntry) (tiles, leaves []pmEntry) {
	end := uint64(math.MaxUint64)
	if len(s) > 0 {
		end = s[len(s)-1] + 1
	}
	for i, e := range dir {
		switch {
		case e.RunLength == 0:
			hi := end
			if i+1 < len(dir) {
				hi = dir[i+1].TileID
			}
			if s.within(e.TileID, hi) {
				leaves = append(leaves, e)
			}
		default:
			// The region's tiles in the run, found by search: a run of
			// open sea may be millions of tiles long.
			hi := e.TileID + uint64(e.RunLength)
			at := sort.Search(len(s), func(i int) bool { return s[i] >= e.TileID })
			for at < len(s) && s[at] < hi {
				run := pmEntry{TileID: s[at], Offset: e.Offset, Length: e.Length, RunLength: 1}
				for at++; at < len(s) && s[at] < hi && s[at] == run.TileID+uint64(run.RunLength); at++ {
					run.RunLength++
				}
				tiles = append(tiles, run)
			}
		}
	}
	return tiles, leaves
}

// span is length bytes of the source from src, written to the new
// archive's tile data at dst.
type span struct {
	src, dst, length uint64
}

// part is one request of the source: from src, bytes kept and skipped in
// turn, the kept ones written at dst on in the new archive.
type part struct {
	src, dst uint64
	keep     []uint64
	skip     []uint64
}

func (p part) length() uint64 {
	n := uint64(0)
	for i := range p.keep {
		n += p.keep[i] + p.skip[i]
	}
	return n
}

// mergeGap is the most bytes between two spans one request reads and
// throws away rather than make two.
const mergeGap = 64 << 10

// reencode gives entries, sorted by tile ID, the offsets of a new archive
// holding each distinct tile once, in order, and the spans of the source to
// copy into it; spans next to each other in both are one.
func reencode(entries []pmEntry) (out []pmEntry, spans []span, dataLength, contents uint64) {
	placed := map[uint64]uint64{}
	out = make([]pmEntry, 0, len(entries))
	for _, e := range entries {
		if at, ok := placed[e.Offset]; ok {
			out = append(out, pmEntry{TileID: e.TileID, Offset: at, Length: e.Length, RunLength: e.RunLength})
			continue
		}
		if n := len(spans); n > 0 && spans[n-1].src+spans[n-1].length == e.Offset {
			spans[n-1].length += uint64(e.Length)
		} else {
			spans = append(spans, span{src: e.Offset, dst: dataLength, length: uint64(e.Length)})
		}
		placed[e.Offset] = dataLength
		out = append(out, pmEntry{TileID: e.TileID, Offset: dataLength, Length: e.Length, RunLength: e.RunLength})
		dataLength += uint64(e.Length)
	}
	return out, spans, dataLength, uint64(len(placed))
}

// partsOf merges spans, in the new archive's order, into requests: the
// next span joins a request when it starts at most mergeGap after it ends
// in the source.
func partsOf(spans []span) []part {
	var parts []part
	for _, s := range spans {
		if n := len(parts); n > 0 {
			p := &parts[n-1]
			end := p.src + p.length()
			if s.src >= end && s.src-end <= mergeGap {
				p.skip[len(p.skip)-1] = s.src - end
				p.keep = append(p.keep, s.length)
				p.skip = append(p.skip, 0)
				continue
			}
		}
		parts = append(parts, part{src: s.src, dst: s.dst, keep: []uint64{s.length}, skip: []uint64{0}})
	}
	return parts
}

// partWriter writes a part's bytes as they arrive: the kept ones to the
// file at their place, the skipped ones nowhere. A part asked again from
// where it stopped goes on where it was.
type partWriter struct {
	f *os.File
	p part
	// at is the bytes of the part seen, written the kept ones written,
	// seg the segment at is in and segStart where it starts.
	at, written, segStart uint64
	seg                   int
	progress              progressSink
}

// progressSink is told of the bytes of the source an extract read.
type progressSink interface{ Add(n int64) }

func (w *partWriter) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 && w.seg < len(w.p.keep) {
		keep, whole := w.p.keep[w.seg], w.p.keep[w.seg]+w.p.skip[w.seg]
		into := w.at - w.segStart
		if into < keep {
			take := min(uint64(len(b)), keep-into)
			if _, err := w.f.WriteAt(b[:take], int64(w.p.dst+w.written)); err != nil {
				return 0, err
			}
			w.written += take
			w.at += take
			b = b[take:]
		} else {
			take := min(uint64(len(b)), whole-into)
			w.at += take
			b = b[take:]
		}
		if w.at-w.segStart == whole {
			w.segStart = w.at
			w.seg++
		}
	}
	if w.progress != nil {
		w.progress.Add(int64(n))
	}
	return n, nil
}

// extractPlan is what an extract fetches and the archive it writes.
type extractPlan struct {
	header   pmHeader
	root     []byte
	metadata []byte
	leaves   []byte
	parts    []part
	// fetchBytes is how many bytes the tile requests read.
	fetchBytes int64
}

// planExtract reads the source's header, directories and metadata, and
// works out the archive of the region's tiles: its header and directories,
// and the requests of the source that fill its tile data.
func planExtract(ctx context.Context, src *buildSource, r Region) (*extractPlan, error) {
	first, err := src.open(ctx)
	if err != nil {
		return nil, err
	}
	h, err := parsePMHeader(first)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src.url, err)
	}
	if !h.Clustered {
		return nil, fmt.Errorf("%s is not clustered: a region is cut only from a clustered archive", src.url)
	}
	r.MinZoom = max(r.MinZoom, int(h.MinZoom))
	r.MaxZoom = min(r.MaxZoom, int(h.MaxZoom))
	if err := r.check(); err != nil {
		return nil, err
	}
	if h.RootOffset+h.RootLength > uint64(len(first)) {
		return nil, fmt.Errorf("%s: its root directory is not within its first %d bytes", src.url, len(first))
	}
	set := tileSet(r.tileIDs())
	dir, err := decodeEntries(first[h.RootOffset:h.RootOffset+h.RootLength], h.InternalCompression)
	if err != nil {
		return nil, err
	}
	tiles, leaves := set.relevant(dir)
	for len(leaves) > 0 {
		var next []pmEntry
		for _, leaf := range leaves {
			var buf bytes.Buffer
			if err := src.fetch(ctx, int64(h.LeafDirectoryOffset+leaf.Offset), int64(leaf.Length), &buf); err != nil {
				return nil, err
			}
			dir, err := decodeEntries(buf.Bytes(), h.InternalCompression)
			if err != nil {
				return nil, err
			}
			t, l := set.relevant(dir)
			tiles, next = append(tiles, t...), append(next, l...)
		}
		leaves = next
	}
	slices.SortFunc(tiles, func(a, b pmEntry) int { return compareUint(a.TileID, b.TileID) })
	entries, spans, dataLength, contents := reencode(tiles)
	// The metadata is copied as it is, so the directories are compressed
	// as the source's are: one header field says how both are.
	root, leafBytes, err := buildDirectories(entries, pmRootSpan-pmHeaderLen, h.InternalCompression)
	if err != nil {
		return nil, err
	}
	var meta bytes.Buffer
	if h.MetadataLength > 0 {
		if err := src.fetch(ctx, int64(h.MetadataOffset), int64(h.MetadataLength), &meta); err != nil {
			return nil, err
		}
	}
	out := h
	out.RootOffset = pmHeaderLen
	out.RootLength = uint64(len(root))
	out.MetadataOffset = out.RootOffset + out.RootLength
	out.MetadataLength = uint64(meta.Len())
	out.LeafDirectoryOffset = out.MetadataOffset + out.MetadataLength
	out.LeafDirectoryLength = uint64(len(leafBytes))
	out.TileDataOffset = out.LeafDirectoryOffset + out.LeafDirectoryLength
	out.TileDataLength = dataLength
	out.AddressedTiles, out.TileEntries, out.TileContents = 0, uint64(len(entries)), contents
	for _, e := range entries {
		out.AddressedTiles += uint64(e.RunLength)
	}
	out.Clustered = true
	out.MinZoom, out.MaxZoom = uint8(r.MinZoom), uint8(r.MaxZoom)
	out.CenterZoom = min(max(h.CenterZoom, out.MinZoom), out.MaxZoom)
	out.MinLonE7, out.MinLatE7 = int32(r.MinLon*1e7), int32(r.MinLat*1e7)
	out.MaxLonE7, out.MaxLatE7 = int32(r.MaxLon*1e7), int32(r.MaxLat*1e7)
	out.CenterLonE7, out.CenterLatE7 = int32((r.MinLon+r.MaxLon)/2*1e7), int32((r.MinLat+r.MaxLat)/2*1e7)

	parts := partsOf(spans)
	plan := &extractPlan{header: out, root: root, metadata: meta.Bytes(), leaves: leafBytes, parts: parts}
	for _, p := range parts {
		plan.fetchBytes += int64(p.length())
	}
	for i := range plan.parts {
		plan.parts[i].src += h.TileDataOffset
	}
	return plan, nil
}

func compareUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// size is the length of the archive the plan writes.
func (p *extractPlan) size() int64 {
	return int64(p.header.TileDataOffset + p.header.TileDataLength)
}

// extractWorkers is how many tile requests an extract has in flight, as
// `pmtiles extract --download-threads` defaults to.
var extractWorkers = 4

// write fetches the plan's tiles into f, a part at a time on
// extractWorkers requests, adding the bytes read to progress, and writes
// the header last: an archive cut short never reads as whole.
func (p *extractPlan) write(ctx context.Context, src *buildSource, f *os.File, progress progressSink) error {
	if err := f.Truncate(p.size()); err != nil {
		return err
	}
	for _, s := range []struct {
		at uint64
		b  []byte
	}{{p.header.RootOffset, p.root}, {p.header.MetadataOffset, p.metadata}, {p.header.LeafDirectoryOffset, p.leaves}} {
		if _, err := f.WriteAt(s.b, int64(s.at)); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	work := make(chan part)
	var wg sync.WaitGroup
	for range extractWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for pt := range work {
				pt.dst += p.header.TileDataOffset
				w := &partWriter{f: f, p: pt, progress: progress}
				if err := src.fetch(ctx, int64(pt.src), int64(pt.length()), w); err != nil {
					cancel(err)
					return
				}
			}
		}()
	}
send:
	for _, pt := range p.parts {
		select {
		case work <- pt:
		case <-ctx.Done():
			break send
		}
	}
	close(work)
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if _, err := f.WriteAt(p.header.bytes(), 0); err != nil {
		return err
	}
	return f.Sync()
}

// extractRegion writes to f the archive of region r's tiles cut from the
// PMTiles archive at url, read by byte ranges, as `pmtiles extract --bbox
// --maxzoom` does. total is told the bytes the tile requests will read once
// known, and progress counts them as they arrive.
func extractRegion(ctx context.Context, url string, r Region, f *os.File, retry retryPolicy, total func(int64), progress progressSink) error {
	if err := r.check(); err != nil {
		return err
	}
	src := newBuildSource(url, retry)
	plan, err := planExtract(ctx, src, r)
	if err != nil {
		return err
	}
	if total != nil {
		total(plan.fetchBytes)
	}
	return plan.write(ctx, src, f, progress)
}
