// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// A segment holds the visits and events of one site's day once they can no
// longer change, column by column instead of row by row: every column is a
// run of varints, compressed on its own. Strings become numbers into a
// dictionary of the segment, times are stored as the difference to the row
// before, and the visitor hash becomes a number within the segment, so the
// hash itself is gone. Analytics columns repeat a lot, so this is about 20
// times smaller than the rows were, and a query only reads and unpacks the
// columns it needs.
//
// The segments live in the database (see archive.go), so it stays one file,
// and moving a day into a segment is one transaction.

// segmentFormat is the version of the encoding, stored with each segment.
// Format 1 compressed columns with deflate, format 2 with zstd, which
// unpacks about five times faster at the same size. Format 1 is still
// read: a zstd frame starts with bytes no deflate stream can start with.
const segmentFormat = 2

// visitStrCols are the string attributes of a visit, in sessions' names.
var visitStrCols = [...]string{"entry_path", "exit_path", "referrer", "referrer_url", "channel",
	"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content", "country", "region", "city",
	"browser", "browser_version", "os", "os_version", "device", "screen"}

const nVisitStr = len(visitStrCols)

// segVisit is a visit as a segment stores it. id is its row in SQLite and
// is not stored.
type segVisit struct {
	id                 int64
	start, lastSeen    int64
	visitor            int64 // the hash in SQLite, a number in a segment
	pageviews, engaged int64
	human              bool
	importID           int64 // 0 = not imported
	str                [nVisitStr]string
}

// segEvent is an event as a segment stores it; visit is the index of its
// visit in the segment's visits.
type segEvent struct {
	id              int64 // its row in SQLite, not stored
	visit           int
	ts              int64
	name, path      string
	props           *string
	revenue         *float64
	scroll, engaged *int64
	vitals          [5]*int64 // in the order of segVitals, as stored in events
}

// segVitals are the vitals columns of events.
var segVitals = [5]string{"lcp", "cls", "inp", "fcp", "ttfb"}

// How a column's values are written. Every value is a varint after this.
type colKind int

const (
	kindInt   colKind = iota // the value
	kindDelta                // the difference to the value before
	kindNull                 // 0 = NULL, else the value + 1
)

// nullValue is a NULL of a kindNull column once decoded.
const nullValue = math.MinInt64

// segColumns are the stored columns and how they are written. String
// columns hold dictionary numbers; dict names the dictionary.
var segColumns = func() map[string]colKind {
	m := map[string]colKind{
		"v.start": kindDelta, "v.length": kindInt, "v.visitor": kindInt, "v.pageviews": kindInt,
		"v.engaged": kindInt, "v.human": kindInt, "v.import": kindInt,
		"e.ts": kindDelta, "e.visit": kindDelta, "e.name": kindInt, "e.path": kindInt, "e.props": kindNull,
		"e.revenue": kindNull, "e.scroll": kindNull, "e.engaged": kindNull,
	}
	for _, c := range visitStrCols {
		m["v."+c] = kindInt
	}
	for _, c := range segVitals {
		m["e."+c] = kindNull
	}
	return m
}()

// dictOf is the dictionary a string column uses. Pages share one.
func dictOf(col string) string {
	switch col {
	case "v.entry_path", "v.exit_path", "e.path":
		return "d.path"
	case "e.name":
		return "d.name"
	case "e.props":
		return "d.props"
	}
	return "d." + col[2:]
}

// colWriter collects the varints of a column.
type colWriter struct {
	kind colKind
	buf  []byte
	prev int64
}

func (w *colWriter) put(v int64) {
	if w.kind == kindDelta {
		v, w.prev = v-w.prev, v
	}
	w.buf = binary.AppendVarint(w.buf, v)
}

func (w *colWriter) putNull(v int64, valid bool) {
	if !valid {
		w.buf = binary.AppendUvarint(w.buf, 0)
		return
	}
	// The zigzag of v, then + 1. Every int64 fits, as uint64 wraps.
	w.buf = binary.AppendUvarint(w.buf, uint64(v<<1^v>>63)+1)
}

// dictWriter numbers the distinct strings of a dictionary.
type dictWriter struct {
	ids  map[string]int64
	list []string
}

func (d *dictWriter) id(s string) int64 {
	if id, ok := d.ids[s]; ok {
		return id
	}
	id := int64(len(d.list))
	d.ids[s] = id
	d.list = append(d.list, s)
	return id
}

// encodeSegment writes visits (in start order) and their events (in time
// order) as compressed columns and dictionaries, keyed by name.
func encodeSegment(visits []segVisit, events []segEvent) (map[string][]byte, error) {
	cols := map[string]*colWriter{}
	col := func(name string) *colWriter {
		w := cols[name]
		if w == nil {
			w = &colWriter{kind: segColumns[name]}
			cols[name] = w
		}
		return w
	}
	dicts := map[string]*dictWriter{}
	str := func(column, s string) int64 {
		name := dictOf(column)
		d := dicts[name]
		if d == nil {
			d = &dictWriter{ids: map[string]int64{}}
			dicts[name] = d
		}
		return d.id(s)
	}
	visitors := map[int64]int64{}
	for i, v := range visits {
		if i > 0 && v.start < visits[i-1].start {
			return nil, errors.New("segment: visits out of order")
		}
		n, ok := visitors[v.visitor]
		if !ok {
			n = int64(len(visitors))
			visitors[v.visitor] = n
		}
		col("v.start").put(v.start)
		col("v.length").put(v.lastSeen - v.start)
		col("v.visitor").put(n)
		col("v.pageviews").put(v.pageviews)
		col("v.engaged").put(v.engaged)
		col("v.human").put(b2i(v.human))
		col("v.import").put(v.importID)
		for j, c := range visitStrCols {
			col("v." + c).put(str("v."+c, v.str[j]))
		}
	}
	for i, e := range events {
		if i > 0 && e.ts < events[i-1].ts {
			return nil, errors.New("segment: events out of order")
		}
		if e.visit < 0 || e.visit >= len(visits) {
			return nil, fmt.Errorf("segment: event of visit %d of %d", e.visit, len(visits))
		}
		col("e.ts").put(e.ts)
		col("e.visit").put(int64(e.visit))
		col("e.name").put(str("e.name", e.name))
		col("e.path").put(str("e.path", e.path))
		if e.props != nil {
			col("e.props").putNull(str("e.props", *e.props), true)
		} else {
			col("e.props").putNull(0, false)
		}
		if e.revenue != nil {
			// + 0 turns -0 into 0: its bits are nullValue's.
			col("e.revenue").putNull(int64(math.Float64bits(*e.revenue+0)), true)
		} else {
			col("e.revenue").putNull(0, false)
		}
		putPtr(col("e.scroll"), e.scroll)
		putPtr(col("e.engaged"), e.engaged)
		for j, c := range segVitals {
			putPtr(col("e."+c), e.vitals[j])
		}
	}

	out := map[string][]byte{}
	for name, w := range cols {
		b, err := deflate(w.buf)
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
	for name, d := range dicts {
		var raw []byte
		raw = binary.AppendUvarint(raw, uint64(len(d.list)))
		for _, s := range d.list {
			raw = binary.AppendUvarint(raw, uint64(len(s)))
			raw = append(raw, s...)
		}
		b, err := deflate(raw)
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
	return out, nil
}

func putPtr(w *colWriter, v *int64) {
	if v != nil {
		w.putNull(*v, true)
	} else {
		w.putNull(0, false)
	}
}

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// zstdEncoder compresses every column; EncodeAll is safe to call at once
// from several goroutines.
var zstdEncoder = sync.OnceValue(func() *zstd.Encoder {
	e, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression), zstd.WithEncoderConcurrency(1))
	if err != nil {
		panic(err) // only for bad options
	}
	return e
})

func deflate(b []byte) ([]byte, error) {
	return zstdEncoder().EncodeAll(b, make([]byte, 0, len(b)/2)), nil
}

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

func inflate(b []byte) ([]byte, error) {
	var out []byte
	err := withInflated(b, func(raw []byte) error {
		out = bytes.Clone(raw)
		return nil
	})
	return out, err
}

// Decompressors and their buffers are reused: a dashboard unpacks many
// columns, and allocating for each made the process grow far beyond what
// it keeps.
var inflaters = sync.Pool{New: func() any { return &inflater{} }}

type inflater struct {
	z   *zstd.Decoder
	out []byte

	r   io.ReadCloser // format 1
	src bytes.Reader
	buf bytes.Buffer
}

// withInflated unpacks b and passes the bytes to fn, which must not keep
// them.
func withInflated(b []byte, fn func(raw []byte) error) error {
	f := inflaters.Get().(*inflater)
	defer inflaters.Put(f)
	var raw []byte
	if bytes.HasPrefix(b, zstdMagic) {
		if f.z == nil {
			z, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return err
			}
			f.z = z
		}
		out, err := f.z.DecodeAll(b, f.out[:0])
		if err != nil {
			return err
		}
		f.out, raw = out, out
	} else {
		f.src.Reset(b)
		if f.r == nil {
			f.r = flate.NewReader(&f.src)
		} else if err := f.r.(flate.Resetter).Reset(&f.src, nil); err != nil {
			return err
		}
		f.buf.Reset()
		if _, err := f.buf.ReadFrom(f.r); err != nil {
			return err
		}
		raw = f.buf.Bytes()
	}
	err := fn(raw)
	if cap(f.out) > 16<<20 {
		f.out = nil // don't keep a huge buffer around
	}
	if f.buf.Cap() > 16<<20 {
		f.buf = bytes.Buffer{}
	}
	return err
}

// decode calls put with every value of a stored column, in order: v is
// the value and null tells a NULL of a kindNull column. A column the
// segment lacks reads as zeros (or NULLs), so columns can be added in later
// formats. The caller holds the column's lock, not sd.mu.
func (sd *segData) decode(name string, put func(i int, v int64, null bool)) error {
	kind, ok := segColumns[name]
	if !ok {
		return fmt.Errorf("segment: no column %s", name)
	}
	n := sd.visits
	if name[0] == 'e' {
		n = sd.events
	}
	sd.mu.Lock()
	gone := sd.gone[name]
	blob, ok := sd.blobs[name]
	sd.mu.Unlock()
	if gone {
		return fmt.Errorf("segment: %s was already unpacked", name)
	}
	if !ok {
		for i := range n {
			put(i, 0, kind == kindNull)
		}
		return nil
	}
	err := withInflated(blob, func(raw []byte) error {
		var prev int64
		for i := range n {
			var v int64
			var k int
			null := false
			if kind == kindNull {
				var u uint64
				u, k = binary.Uvarint(raw)
				if u == 0 {
					null = true
				} else {
					u--
					v = int64(u>>1) ^ -int64(u&1)
				}
			} else {
				v, k = binary.Varint(raw)
				if kind == kindDelta {
					v += prev
					prev = v
				}
			}
			if k <= 0 {
				return errors.New("short column")
			}
			put(i, v, null)
			raw = raw[k:]
		}
		if len(raw) != 0 {
			return fmt.Errorf("%d bytes left", len(raw))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("segment: %s: %w", name, err)
	}
	sd.mu.Lock()
	sd.drop(name)
	sd.mu.Unlock()
	return nil
}

// drop forgets an unpacked blob of a segment that serves queries only.
// Called with sd.mu held.
func (sd *segData) drop(name string) {
	b, ok := sd.blobs[name]
	if !sd.once || !ok {
		return
	}
	if sd.gone == nil {
		sd.gone = map[string]bool{}
	}
	sd.gone[name] = true
	delete(sd.blobs, name)
	sd.size -= int64(len(b))
}

// segData is a stored segment: its columns are unpacked when first used.
// Queries running at the same time share it.
type segData struct {
	visits, events int
	blobs          map[string][]byte

	// mu guards the maps; a column is unpacked holding only its own lock in
	// colMu, so the queries of a pass unpack a day's columns at once.
	mu    sync.Mutex
	colMu map[string]*sync.Mutex
	cols  map[string][]int64 // as stored: for reading rows back
	ints  map[string][]int32 // for queries: every column but times and revenue
	times map[string][]int64 // for queries: v.start and e.ts
	money []float64          // for queries: e.revenue, NaN = none
	dicts map[string][]string
	size  int64 // bytes of blobs and query columns

	// once drops each blob when it is unpacked, for segments that only
	// serve queries, which keep what they unpack: a cached month would
	// otherwise hold each column twice. gone are the blobs dropped.
	once bool
	gone map[string]bool
}

func newSegData(visits, events int, blobs map[string][]byte) *segData {
	sd := &segData{visits: visits, events: events, blobs: blobs, cols: map[string][]int64{},
		ints: map[string][]int32{}, times: map[string][]int64{}, dicts: map[string][]string{}}
	for _, b := range blobs {
		sd.size += int64(len(b))
	}
	return sd
}

// bytes reports how much memory the segment takes.
func (sd *segData) bytes() int64 {
	sd.mu.Lock()
	defer sd.mu.Unlock()
	return sd.size
}

// lockCol takes the lock of one column and returns its unlock.
func (sd *segData) lockCol(name string) func() {
	sd.mu.Lock()
	m := sd.colMu[name]
	if m == nil {
		if sd.colMu == nil {
			sd.colMu = map[string]*sync.Mutex{}
		}
		m = new(sync.Mutex)
		sd.colMu[name] = m
	}
	sd.mu.Unlock()
	m.Lock()
	return m.Unlock
}

// kept returns what is already unpacked of a column, if anything.
func kept[T any](sd *segData, m map[string]T, name string) (T, bool) {
	sd.mu.Lock()
	defer sd.mu.Unlock()
	v, ok := m[name]
	return v, ok
}

// col returns the values of a column; NULLs of kindNull columns are
// nullValue. A column the segment lacks reads as zeros (or NULLs), so
// columns can be added in later formats.
func (sd *segData) col(name string) ([]int64, error) {
	if v, ok := kept(sd, sd.cols, name); ok {
		return v, nil
	}
	defer sd.lockCol(name)()
	if v, ok := kept(sd, sd.cols, name); ok {
		return v, nil
	}
	vals, err := sd.int64s(name)
	if err != nil {
		return nil, err
	}
	sd.mu.Lock()
	sd.cols[name] = vals
	sd.mu.Unlock()
	return vals, nil
}

// int64s unpacks a column, holding its lock.
func (sd *segData) int64s(name string) ([]int64, error) {
	n := sd.visits
	if strings.HasPrefix(name, "e.") {
		n = sd.events
	}
	vals := make([]int64, n)
	if err := sd.decode(name, func(i int, v int64, null bool) {
		if null {
			v = nullValue
		}
		vals[i] = v
	}); err != nil {
		return nil, err
	}
	return vals, nil
}

// null32 is a NULL in a query column.
const null32 = math.MinInt32

// int32s returns a column for queries: NULL is null32. The values are
// unpacked once and kept; those of the rows are not.
func (sd *segData) int32s(name string) ([]int32, error) {
	if v, ok := kept(sd, sd.ints, name); ok {
		return v, nil
	}
	if name == "v.start" || name == "e.ts" || name == "e.revenue" {
		return nil, fmt.Errorf("segment: %s is not a 32-bit column", name)
	}
	defer sd.lockCol(name)()
	if v, ok := kept(sd, sd.ints, name); ok {
		return v, nil
	}
	n := sd.visits
	if strings.HasPrefix(name, "e.") {
		n = sd.events
	}
	out := make([]int32, n)
	var bad int64
	tooBig := false
	if err := sd.decode(name, func(i int, v int64, null bool) {
		switch {
		case null:
			out[i] = null32
		case v <= null32 || v > math.MaxInt32:
			bad, tooBig = v, true
		default:
			out[i] = int32(v)
		}
	}); err != nil {
		return nil, err
	}
	if tooBig {
		return nil, fmt.Errorf("segment: %s: value %d out of range", name, bad)
	}
	sd.mu.Lock()
	sd.ints[name] = out
	sd.size += 4 * int64(len(out))
	sd.mu.Unlock()
	return out, nil
}

// timesOf returns v.start or e.ts for queries.
func (sd *segData) timesOf(name string) ([]int64, error) {
	if v, ok := kept(sd, sd.times, name); ok {
		return v, nil
	}
	defer sd.lockCol(name)()
	if v, ok := kept(sd, sd.times, name); ok {
		return v, nil
	}
	v, err := sd.int64s(name)
	if err != nil {
		return nil, err
	}
	sd.mu.Lock()
	sd.times[name] = v
	sd.size += 8 * int64(len(v))
	sd.mu.Unlock()
	return v, nil
}

// revenue returns e.revenue for queries.
func (sd *segData) revenue() ([]float64, error) {
	have := func() ([]float64, bool) {
		sd.mu.Lock()
		defer sd.mu.Unlock()
		return sd.money, sd.money != nil || sd.events == 0
	}
	if m, ok := have(); ok {
		return m, nil
	}
	defer sd.lockCol("e.revenue")()
	if m, ok := have(); ok {
		return m, nil
	}
	v, err := sd.int64s("e.revenue")
	if err != nil {
		return nil, err
	}
	money := make([]float64, len(v))
	for i, r := range v {
		money[i] = math.NaN()
		if r != nullValue {
			money[i] = math.Float64frombits(uint64(r))
		}
	}
	sd.mu.Lock()
	sd.money = money
	sd.size += 8 * int64(len(v))
	sd.mu.Unlock()
	return money, nil
}

// fitsQueries checks that every query column unpacks.
func (sd *segData) fitsQueries() error {
	for name := range segColumns {
		var err error
		switch name {
		case "v.start", "e.ts":
			_, err = sd.timesOf(name)
		case "e.revenue":
			_, err = sd.revenue()
		default:
			_, err = sd.int32s(name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// dict returns the strings of a column's dictionary.
func (sd *segData) dict(column string) ([]string, error) {
	sd.mu.Lock()
	defer sd.mu.Unlock()
	name := dictOf(column)
	if d, ok := sd.dicts[name]; ok {
		return d, nil
	}
	var list []string
	if sd.gone[name] {
		return nil, fmt.Errorf("segment: %s was already unpacked", name)
	}
	if blob, ok := sd.blobs[name]; ok {
		raw, err := inflate(blob)
		if err != nil {
			return nil, fmt.Errorf("segment: %s: %w", name, err)
		}
		n, k := binary.Uvarint(raw)
		if k <= 0 {
			return nil, fmt.Errorf("segment: %s: bad dictionary", name)
		}
		raw = raw[k:]
		list = make([]string, 0, n)
		for range n {
			l, k := binary.Uvarint(raw)
			if k <= 0 || uint64(len(raw)-k) < l {
				return nil, fmt.Errorf("segment: %s: bad dictionary", name)
			}
			list = append(list, string(raw[k:k+int(l)]))
			raw = raw[k+int(l):]
		}
	}
	sd.dicts[name] = list
	sd.drop(name)
	for _, s := range list {
		sd.size += int64(len(s)) + 16
	}
	return list, nil
}

// strs returns a string column's values.
func (sd *segData) strs(column string) ([]string, error) {
	ids, err := sd.col(column)
	if err != nil {
		return nil, err
	}
	d, err := sd.dict(column)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		if id == nullValue {
			continue
		}
		if id < 0 || id >= int64(len(d)) {
			return nil, fmt.Errorf("segment: %s: value %d not in dictionary", column, id)
		}
		out[i] = d[id]
	}
	return out, nil
}

// rows decodes the whole segment back into visits and events.
func (sd *segData) rows() ([]segVisit, []segEvent, error) {
	ints := map[string][]int64{}
	strs := map[string][]string{}
	for name := range segColumns {
		var err error
		if name == "e.props" || name == "e.name" || name == "e.path" || (name[0] == 'v' && isVisitStr(name[2:])) {
			strs[name], err = sd.strs(name)
		} else {
			ints[name], err = sd.col(name)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	visits := make([]segVisit, sd.visits)
	for i := range visits {
		v := &visits[i]
		v.start = ints["v.start"][i]
		v.lastSeen = v.start + ints["v.length"][i]
		v.visitor = ints["v.visitor"][i]
		v.pageviews = ints["v.pageviews"][i]
		v.engaged = ints["v.engaged"][i]
		v.human = ints["v.human"][i] == 1
		v.importID = ints["v.import"][i]
		for j, c := range visitStrCols {
			v.str[j] = strs["v."+c][i]
		}
	}
	props, err := sd.col("e.props")
	if err != nil {
		return nil, nil, err
	}
	events := make([]segEvent, sd.events)
	for i := range events {
		e := &events[i]
		e.visit = int(ints["e.visit"][i])
		if e.visit < 0 || e.visit >= sd.visits {
			return nil, nil, fmt.Errorf("segment: event of visit %d of %d", e.visit, sd.visits)
		}
		e.ts = ints["e.ts"][i]
		e.name, e.path = strs["e.name"][i], strs["e.path"][i]
		if props[i] != nullValue {
			p := strs["e.props"][i]
			e.props = &p
		}
		if r := ints["e.revenue"][i]; r != nullValue {
			f := math.Float64frombits(uint64(r))
			e.revenue = &f
		}
		e.scroll, e.engaged = ptrOf(ints["e.scroll"][i]), ptrOf(ints["e.engaged"][i])
		for j, c := range segVitals {
			e.vitals[j] = ptrOf(ints["e."+c][i])
		}
	}
	return visits, events, nil
}

func isVisitStr(c string) bool {
	for _, s := range visitStrCols {
		if s == c {
			return true
		}
	}
	return false
}

func ptrOf(v int64) *int64 {
	if v == nullValue {
		return nil
	}
	return &v
}
