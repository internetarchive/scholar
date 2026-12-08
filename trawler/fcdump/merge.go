package fcdump

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/google/uuid"
	"github.com/klauspost/compress/zstd"
)

// stream reads a sorted table file one row at a time. Rows must arrive in
// non-decreasing key order; anything else means the sort went wrong, and is
// an error rather than silently mismatched children.
type stream struct {
	name string
	src  io.Closer
	br   *bufio.Reader
	line []byte
	key  uuid.UUID
	eof  bool
	rows int64
}

func openStream(path string) (*stream, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	zr, err := zstd.NewReader(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	s := newStream(path, readCloser{zr.IOReadCloser(), f})
	if err := s.advance(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

type readCloser struct {
	io.ReadCloser
	f *os.File
}

func (r readCloser) Close() error {
	r.ReadCloser.Close()
	return r.f.Close()
}

func newStream(name string, r io.ReadCloser) *stream {
	return &stream{name: name, src: r, br: bufio.NewReaderSize(r, 1<<20)}
}

func (s *stream) Close() error { return s.src.Close() }

// advance moves to the next row.
func (s *stream) advance() error {
	line, err := s.br.ReadBytes('\n')
	if err == io.EOF && len(line) == 0 {
		s.eof = true
		s.line = nil
		return nil
	}
	if err != nil && err != io.EOF {
		return fmt.Errorf("%s: %w", s.name, err)
	}
	line = bytes.TrimSuffix(line, []byte{'\n'})

	k := line
	if i := bytes.IndexByte(line, '\t'); i >= 0 {
		k = line[:i]
	}
	key, err := uuid.ParseBytes(k)
	if err != nil {
		return fmt.Errorf("%s row %d: bad key %q: %w", s.name, s.rows+1, k, err)
	}
	if s.rows > 0 && bytes.Compare(key[:], s.key[:]) < 0 {
		return fmt.Errorf("%s row %d: key %s sorts before previous key %s; is the file sorted?",
			s.name, s.rows+1, key, s.key)
	}
	s.key = key
	s.line = line
	s.rows++
	return nil
}

// dedup remembers the ids of one parent's children. Nearly every group is a
// handful of rows, so it scans a slice and only builds a map for big groups
// (papers with thousands of authors), avoiding a map allocation per parent.
type dedup struct {
	ids []string
	set map[string]struct{}
}

func (d *dedup) seen(id string) bool {
	if d.set != nil {
		if _, ok := d.set[id]; ok {
			return true
		}
		d.set[id] = struct{}{}
		return false
	}
	for _, x := range d.ids {
		if x == id {
			return true
		}
	}
	d.ids = append(d.ids, id)
	if len(d.ids) > 32 {
		d.set = make(map[string]struct{}, 2*len(d.ids))
		for _, x := range d.ids {
			d.set[x] = struct{}{}
		}
		d.ids = nil
	}
	return false
}

// MergeStats counts what the merge dropped.
type MergeStats struct {
	Entities int64 `json:"entities"`
	// A parent row read twice (an UPDATE moved it to a page that was
	// exported later) is written once.
	DuplicateParents int64 `json:"duplicate_parents"`
	// Likewise for child rows, deduped on their own row id.
	DuplicateChildren int64 `json:"duplicate_children"`
	// Child rows with no visible parent: their parent is hidden, or was
	// deleted or created between the two tables' exports. Rows after the
	// last parent are not read, so not counted.
	OrphanChildren int64 `json:"orphan_children"`
}

// merge walks a family's sorted parent stream and child streams together in
// key order, building and encoding one entity per parent.
func merge(ctx context.Context, opts Options, fam family, parent *stream, kids []*stream,
	enc *json.Encoder, stats *MergeStats) error {
	started := time.Now()
	lastLog := time.Now()
	lastLogRows := int64(0)

	for !parent.eof {
		key := parent.key
		line := parent.line
		if err := parent.advance(); err != nil {
			return err
		}
		for !parent.eof && parent.key == key {
			// Duplicates come from the same row read at two ctids; any
			// copy will do, so keep the last.
			stats.DuplicateParents++
			line = parent.line
			if err := parent.advance(); err != nil {
				return err
			}
		}

		kidRows := make([][]*row, len(kids))
		for i, k := range kids {
			for !k.eof && bytes.Compare(k.key[:], key[:]) < 0 {
				stats.OrphanChildren++
				if err := k.advance(); err != nil {
					return err
				}
			}
			var d dedup
			rows := []*row{}
			for !k.eof && k.key == key {
				r := &row{fields: splitRow(k.line)}
				// Column 1 of every child table is its own row id.
				if d.seen(r.get(1).val) {
					stats.DuplicateChildren++
				} else {
					rows = append(rows, r)
				}
				if err := k.advance(); err != nil {
					return err
				}
			}
			kidRows[i] = rows
		}

		ent, err := fam.build(&row{fields: splitRow(line)}, kidRows)
		if err != nil {
			return fmt.Errorf("%s %s: %w", fam.name, key, err)
		}
		if err := enc.Encode(ent); err != nil {
			return fmt.Errorf("encode %s %s: %w", fam.name, key, err)
		}
		stats.Entities++

		if stats.Entities%10000 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
			if time.Since(lastLog) >= opts.ProgressEvery {
				rate := float64(stats.Entities-lastLogRows) / time.Since(lastLog).Seconds()
				opts.Logger.Printf("fcdump: %s: merged %d entities, %.0f/s, at %s",
					fam.name, stats.Entities, rate, key)
				lastLog = time.Now()
				lastLogRows = stats.Entities
			}
		}
	}
	opts.Logger.Printf("fcdump: %s: merged %d entities in %s", fam.name, stats.Entities,
		time.Since(started).Round(time.Second))
	return nil
}
