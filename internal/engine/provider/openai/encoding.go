package openai

import (
	"bytes"
	"compress/gzip"
	"errors"
	"sync"

	"github.com/klauspost/compress/zstd"
)

var zstdRequestEncoder = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
})

func encodeRequest(body []byte, encoding string) ([]byte, error) {
	switch encoding {
	case "zstd":
		encoder, err := zstdRequestEncoder()
		if err != nil {
			return nil, err
		}
		return encoder.EncodeAll(body, nil), nil
	case "gzip":
		var compressed bytes.Buffer
		writer := gzip.NewWriter(&compressed)
		_, err := writer.Write(body)
		if err := errors.Join(err, writer.Close()); err != nil {
			return nil, err
		}
		return compressed.Bytes(), nil
	default:
		return body, nil
	}
}
