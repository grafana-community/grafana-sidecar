package provision

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
)

// maxDecompressed keeps a small resource from using up the memory.
const maxDecompressed = 16 << 20

// decompress returns the content of gzipped data and leaves other data alone. A
// download may have been decompressed by the HTTP client already.
func decompress(data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		return data, nil
	}

	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}

	result, err := io.ReadAll(io.LimitReader(reader, maxDecompressed+1))
	if err != nil {
		return nil, fmt.Errorf("decompress: %w", err)
	}

	if len(result) > maxDecompressed {
		return nil, errors.New("decompress: larger than 16 MiB")
	}

	return result, nil
}
