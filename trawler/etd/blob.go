package etd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/spf13/viper"
)

// BlobStore holds PDF bytes by sha1. The metadata stage downloads each PDF
// from wayback once and puts it here; the index stage reads it back, so a slow
// wayback transfer never holds one of GROBID's slots.
type BlobStore interface {
	Put(ctx context.Context, sha1hex string, r io.Reader, size int64) error
	// Has reports whether the store holds the PDF, without reading it.
	Has(ctx context.Context, sha1hex string) (bool, error)
	// Get returns errBlobMissing when the store has no such PDF.
	Get(ctx context.Context, sha1hex string) ([]byte, error)
}

var errBlobMissing = errors.New("pdf not in blob store")

// pdfBucket and pdfBlobKey are the PDF layout of scholar's seaweedfs, the same
// one periodic.seaweedKey writes: sandcrawler/pdf/ff/8a/ff8a....pdf.
const pdfBucket = "sandcrawler"

func pdfBlobKey(sha1hex string) string {
	return fmt.Sprintf("pdf/%s/%s/%s.pdf", sha1hex[0:2], sha1hex[2:4], sha1hex)
}

type seaweedBlobs struct {
	mc       *minio.Client
	maxBytes int64
}

// newSeaweedBlobs builds the store from the [s3] config section, as
// pdf.NewProcessor does for derivatives.
func newSeaweedBlobs(maxBytes int64) (*seaweedBlobs, error) {
	mc, err := minio.New(viper.GetString("s3.endpoint"), &minio.Options{
		Creds:  credentials.NewStaticV4(viper.GetString("s3.access_id"), viper.GetString("s3.secret_key"), ""),
		Secure: false,
	})
	if err != nil {
		return nil, fmt.Errorf("s3 client init failed: %w", err)
	}
	return &seaweedBlobs{mc: mc, maxBytes: maxBytes}, nil
}

func checkSha1(sha1hex string) error {
	if len(sha1hex) != 40 {
		return fmt.Errorf("refusing pdf blob key for bad sha1 %q", sha1hex)
	}
	return nil
}

func (s *seaweedBlobs) Put(ctx context.Context, sha1hex string, r io.Reader, size int64) error {
	if err := checkSha1(sha1hex); err != nil {
		return err
	}
	key := pdfBlobKey(sha1hex)
	info, err := s.mc.PutObject(ctx, pdfBucket, key, r, size, minio.PutObjectOptions{ContentType: "application/pdf"})
	if err != nil {
		return fmt.Errorf("could not store %s/%s: %w", pdfBucket, key, err)
	}
	if info.Size != size {
		return fmt.Errorf("stored %s/%s as %d bytes, expected %d", pdfBucket, key, info.Size, size)
	}
	return nil
}

func (s *seaweedBlobs) Has(ctx context.Context, sha1hex string) (bool, error) {
	if err := checkSha1(sha1hex); err != nil {
		return false, err
	}
	key := pdfBlobKey(sha1hex)
	_, err := s.mc.StatObject(ctx, pdfBucket, key, minio.StatObjectOptions{})
	if err == nil {
		return true, nil
	}
	if err := blobErr(key, err); !errors.Is(err, errBlobMissing) {
		return false, err
	}
	return false, nil
}

func (s *seaweedBlobs) Get(ctx context.Context, sha1hex string) ([]byte, error) {
	if err := checkSha1(sha1hex); err != nil {
		return nil, err
	}
	key := pdfBlobKey(sha1hex)
	obj, err := s.mc.GetObject(ctx, pdfBucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, blobErr(key, err)
	}
	defer obj.Close()
	// minio reports a missing object on the first read, not on GetObject.
	bs, err := io.ReadAll(io.LimitReader(obj, s.maxBytes+1))
	if err != nil {
		return nil, blobErr(key, err)
	}
	if int64(len(bs)) > s.maxBytes {
		return nil, fmt.Errorf("%s/%s is larger than %d bytes", pdfBucket, key, s.maxBytes)
	}
	return bs, nil
}

func blobErr(key string, err error) error {
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode == http.StatusNotFound || resp.Code == "NoSuchKey" {
		return errBlobMissing
	}
	return fmt.Errorf("could not read %s/%s: %w", pdfBucket, key, err)
}
