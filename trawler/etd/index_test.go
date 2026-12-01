package etd

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"git.archive.org/webgroup/scholar/trawler/pdf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scriptedProcessor struct {
	errs  []error
	calls int
}

func (p *scriptedProcessor) Process(context.Context, []byte, string) (pdf.Content, error) {
	p.calls++
	if p.calls <= len(p.errs) {
		return pdf.Content{}, p.errs[p.calls-1]
	}
	return pdf.Content{GrobidXML: []byte("<TEI/>")}, nil
}

func busy() error { return &pdf.GrobidUnexpectedError{StatusCode: http.StatusServiceUnavailable} }

func TestProcessWhenFree(t *testing.T) {
	ms := []time.Duration{time.Millisecond, time.Millisecond}

	p := &scriptedProcessor{errs: []error{busy(), busy()}}
	c, err := esIndexer{processor: p, busyBackoff: ms}.processWhenFree(context.Background(), nil)
	require.NoError(t, err, "503s within the budget are waited out")
	assert.NotEmpty(t, c.GrobidXML)
	assert.Equal(t, 3, p.calls)

	p = &scriptedProcessor{errs: []error{busy(), busy(), busy()}}
	_, err = esIndexer{processor: p, busyBackoff: ms}.processWhenFree(context.Background(), nil)
	assert.Error(t, err, "past the budget the 503 is the job's failure")
	assert.Equal(t, 3, p.calls)

	p = &scriptedProcessor{errs: []error{&pdf.GrobidUnexpectedError{StatusCode: 500}}}
	_, err = esIndexer{processor: p, busyBackoff: ms}.processWhenFree(context.Background(), nil)
	assert.Error(t, err)
	assert.Equal(t, 1, p.calls, "only a 503 means busy")
}

func TestPdfBytes(t *testing.T) {
	ctx := context.Background()
	body := []byte("%PDF-1.4 from wayback")
	sum := sha1.Sum(body)
	bodySha := hex.EncodeToString(sum[:])

	blobs := newFakeBlobs()
	blobs.m["stored"] = []byte("%PDF-1.4 stored")
	fe := &bytesFetcher{body: body}
	x := esIndexer{blobs: blobs, fetch: fe}

	bs, from, err := x.pdfBytes(ctx, IndexJob{BestSha1: "stored", BestFetchURL: "u"})
	require.NoError(t, err)
	assert.Equal(t, "seaweed", from)
	assert.Equal(t, []byte("%PDF-1.4 stored"), bs)
	assert.Zero(t, fe.calls, "a stored PDF never touches wayback")

	// Missing from the store, or a job from before the store: wayback, then
	// stored under the sha1 of what actually came back.
	for _, sha := range []string{"missing", ""} {
		bs, from, err = x.pdfBytes(ctx, IndexJob{BestSha1: sha, BestFetchURL: "u"})
		require.NoError(t, err)
		assert.Equal(t, "wayback", from)
		assert.Equal(t, body, bs)
		assert.Equal(t, body, blobs.m[bodySha])
	}
	assert.Equal(t, 2, fe.calls)

	// A store that errors (rather than lacking the PDF) is the job's failure.
	blobs.err = errors.New("seaweed down")
	_, _, err = x.pdfBytes(ctx, IndexJob{BestSha1: "stored", BestFetchURL: "u"})
	assert.ErrorContains(t, err, "seaweed down")
}

type bytesFetcher struct {
	body  []byte
	calls int
}

func (f *bytesFetcher) Checksums(context.Context, string, io.Writer) (Checksums, error) {
	panic("not used")
}

func (f *bytesFetcher) Bytes(context.Context, string) ([]byte, error) {
	f.calls++
	return f.body, nil
}
