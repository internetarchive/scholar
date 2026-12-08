package fcdump

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// This file decodes rows in Postgres's COPY text format: one row per line,
// fields separated by tabs, NULL written as \N, and backslash escapes for
// characters that would otherwise break the framing. See
// https://www.postgresql.org/docs/current/sql-copy.html#id-1.9.3.55.9.2

// field is one decoded column value.
type field struct {
	null bool
	val  string
}

// splitRow splits a COPY text line (without its trailing newline) into
// decoded fields.
func splitRow(line []byte) []field {
	var out []field
	for {
		i := bytes.IndexByte(line, '\t')
		raw := line
		if i >= 0 {
			raw = line[:i]
		}
		out = append(out, decodeField(raw))
		if i < 0 {
			return out
		}
		line = line[i+1:]
	}
}

func decodeField(raw []byte) field {
	if len(raw) == 2 && raw[0] == '\\' && raw[1] == 'N' {
		return field{null: true}
	}
	if bytes.IndexByte(raw, '\\') < 0 {
		return field{val: string(raw)}
	}
	return field{val: unescape(raw)}
}

func unescape(raw []byte) string {
	var b bytes.Buffer
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c != '\\' || i+1 == len(raw) {
			b.WriteByte(c)
			continue
		}
		i++
		switch e := raw[i]; e {
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte('\v')
		case 'x':
			// \xHH: one or two hex digits.
			n, j := 0, i+1
			for ; j < len(raw) && j < i+3 && isHex(raw[j]); j++ {
				n = n*16 + hexVal(raw[j])
			}
			if j == i+1 { // no digits: a literal x
				b.WriteByte('x')
				continue
			}
			b.WriteByte(byte(n))
			i = j - 1
		case '0', '1', '2', '3', '4', '5', '6', '7':
			// \OOO: one to three octal digits.
			n, j := 0, i
			for ; j < len(raw) && j < i+3 && raw[j] >= '0' && raw[j] <= '7'; j++ {
				n = n*8 + int(raw[j]-'0')
			}
			b.WriteByte(byte(n))
			i = j - 1
		default:
			// Any other escaped character stands for itself (\\ among them).
			b.WriteByte(e)
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	default:
		return int(c-'A') + 10
	}
}

// row wraps a row's fields with typed accessors. The first conversion error
// is kept in err, so a decoder can read every column and check once.
type row struct {
	fields []field
	err    error
}

func (r *row) fail(i int, kind string, err error) {
	if r.err == nil {
		r.err = fmt.Errorf("column %d (%s): %w", i, kind, err)
	}
}

func (r *row) get(i int) field {
	if i >= len(r.fields) {
		r.fail(i, "missing", fmt.Errorf("row has only %d columns", len(r.fields)))
		return field{null: true}
	}
	return r.fields[i]
}

func (r *row) str(i int) string {
	f := r.get(i)
	if f.null {
		r.fail(i, "string", fmt.Errorf("unexpected NULL"))
	}
	return f.val
}

func (r *row) strp(i int) *string {
	f := r.get(i)
	if f.null {
		return nil
	}
	s := f.val
	return &s
}

func (r *row) uuid(i int) uuid.UUID {
	f := r.get(i)
	u, err := uuid.Parse(f.val)
	if err != nil {
		r.fail(i, "uuid", err)
	}
	return u
}

func (r *row) uuidp(i int) *uuid.UUID {
	if r.get(i).null {
		return nil
	}
	u := r.uuid(i)
	return &u
}

// Postgres timestamptz output with DateStyle=ISO and TimeZone=UTC, e.g.
// "2025-05-23 16:54:02.330123+00". The fraction is omitted when zero.
const pgTimestampLayout = "2006-01-02 15:04:05.999999999-07"

func (r *row) ts(i int) Timestamp {
	f := r.get(i)
	t, err := time.Parse(pgTimestampLayout, f.val)
	if err != nil {
		// A zone with minutes (+05:30) can't happen with TimeZone=UTC, but
		// be lenient about it rather than fail a whole dump.
		t, err = time.Parse("2006-01-02 15:04:05.999999999-07:00", f.val)
	}
	if err != nil {
		r.fail(i, "timestamptz", err)
	}
	return Timestamp(t.UTC())
}

func (r *row) tsp(i int) *Timestamp {
	if r.get(i).null {
		return nil
	}
	t := r.ts(i)
	return &t
}

func (r *row) datep(i int) *Date {
	f := r.get(i)
	if f.null {
		return nil
	}
	t, err := time.Parse(dateLayout, f.val)
	if err != nil {
		r.fail(i, "date", err)
	}
	d := Date(t)
	return &d
}

func (r *row) int16(i int) int16 {
	n, err := strconv.ParseInt(r.get(i).val, 10, 16)
	if err != nil {
		r.fail(i, "smallint", err)
	}
	return int16(n)
}

func (r *row) int16p(i int) *int16 {
	if r.get(i).null {
		return nil
	}
	n := r.int16(i)
	return &n
}

func (r *row) int64(i int) int64 {
	n, err := strconv.ParseInt(r.get(i).val, 10, 64)
	if err != nil {
		r.fail(i, "bigint", err)
	}
	return n
}

func (r *row) int64p(i int) *int64 {
	if r.get(i).null {
		return nil
	}
	n := r.int64(i)
	return &n
}

// json returns a jsonb column as raw JSON, or nil (which marshals as null)
// for SQL NULL.
func (r *row) json(i int) json.RawMessage {
	f := r.get(i)
	if f.null {
		return nil
	}
	// Not validated here: the JSON encoder validates (and compacts) every
	// RawMessage it writes, so a bad value still fails loudly, with the
	// entity's id in the error.
	return json.RawMessage(f.val)
}
